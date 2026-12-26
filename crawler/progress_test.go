package crawler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twtrubiks/ptt-spider-go/config"
	"github.com/twtrubiks/ptt-spider-go/logger"
	"github.com/twtrubiks/ptt-spider-go/mocks"
	"github.com/twtrubiks/ptt-spider-go/types"
)

func TestWithProgress_Option(t *testing.T) {
	ch := make(chan types.ProgressEvent, 10)
	cfg := config.DefaultConfig()

	c, err := NewCrawler("test", 1, 0, "", cfg, WithProgress(ch))
	if err != nil {
		t.Fatalf("NewCrawler() error = %v", err)
	}

	if c.progress == nil {
		t.Error("WithProgress should set progress channel")
	}
}

func TestWithLogger_Option(t *testing.T) {
	cfg := config.DefaultConfig()
	noop := logger.NewNoopLogger()

	c, err := NewCrawler("test", 1, 0, "", cfg, WithLogger(noop))
	if err != nil {
		t.Fatalf("NewCrawler() error = %v", err)
	}

	if c.logger != noop {
		t.Error("WithLogger should set custom logger")
	}
}

func TestEmit_NilChannel(t *testing.T) {
	c := &Crawler{} // progress is nil

	// 不應 panic
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("emit panicked with nil channel: %v", r)
		}
	}()

	c.emit(types.ProgressEvent{Type: types.EventCrawlerDone})
}

func TestEmit_SendsEvent(t *testing.T) {
	ch := make(chan types.ProgressEvent, 1)
	c := &Crawler{progress: ch}

	c.emit(types.ProgressEvent{
		Type:    types.EventCrawlerDone,
		Message: "test",
	})

	select {
	case evt := <-ch:
		if evt.Type != types.EventCrawlerDone {
			t.Errorf("got event type %d, want EventCrawlerDone", evt.Type)
		}
		if evt.Message != "test" {
			t.Errorf("got message %q, want %q", evt.Message, "test")
		}
	default:
		t.Error("expected event on channel, got none")
	}
}

func TestEmit_NonBlocking(t *testing.T) {
	ch := make(chan types.ProgressEvent) // unbuffered, no receiver
	c := &Crawler{progress: ch}

	done := make(chan struct{})
	go func() {
		c.emit(types.ProgressEvent{Type: types.EventCrawlerDone})
		close(done)
	}()

	select {
	case <-done:
		// emit returned without blocking
	case <-time.After(1 * time.Second):
		t.Error("emit blocked on full channel")
	}
}

func TestProgress_ArticleProducerEmitsPageEvents(t *testing.T) {
	progressCh := make(chan types.ProgressEvent, 50)

	mockClient := &mocks.MockHTTPClient{
		DoFunc: func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader("<html>test</html>")),
			}, nil
		},
	}

	mockParser := &mocks.MockParser{
		ParseMaxPageFunc: func(_ io.Reader) (int, error) {
			return 10, nil
		},
		ParseArticlesFunc: func(_ io.Reader) ([]types.ArticleInfo, error) {
			return []types.ArticleInfo{
				{Title: "Test", URL: "http://example.com/1", PushRate: 20},
			}, nil
		},
	}

	cfg := &config.Config{
		Crawler: config.CrawlerConfig{
			Channels: config.ChannelConfig{ArticleInfo: 10},
		},
	}

	c := NewCrawlerWithDependencies(mockClient, mockParser, mocks.NewMockMarkdownGenerator(), "test", 3, 0, "", cfg)
	c.progress = progressCh

	articleChan := make(chan types.ArticleInfo, 10)
	ctx := context.Background()

	if err := c.articleProducer(ctx, articleChan); err != nil {
		t.Fatalf("articleProducer() error = %v", err)
	}

	// 收集 page events
	close(progressCh)
	var pageEvents []types.ProgressEvent
	for evt := range progressCh {
		if evt.Type == types.EventPageParsed {
			pageEvents = append(pageEvents, evt)
		}
	}

	if len(pageEvents) != 3 {
		t.Errorf("expected 3 page events, got %d", len(pageEvents))
	}

	for i, evt := range pageEvents {
		if evt.CurrentPage != i+1 {
			t.Errorf("page event %d: CurrentPage = %d, want %d", i, evt.CurrentPage, i+1)
		}
		if evt.TotalPages != 3 {
			t.Errorf("page event %d: TotalPages = %d, want 3", i, evt.TotalPages)
		}
	}
}

func TestProgress_ProcessArticleEmitsArticleEvent(t *testing.T) {
	progressCh := make(chan types.ProgressEvent, 50)

	mockClient := &mocks.MockHTTPClient{
		DoFunc: func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader("<html></html>")),
			}, nil
		},
	}

	mockParser := &mocks.MockParser{
		ParseArticleContentFunc: func(_ io.Reader) (string, []string, error) {
			return "Parsed Title", []string{"http://example.com/img1.jpg", "http://example.com/img2.jpg"}, nil
		},
	}

	cfg := &config.Config{
		Crawler: config.CrawlerConfig{
			Delays: config.DelayConfig{MinMs: 0, MaxMs: 0},
		},
	}

	c := NewCrawlerWithDependencies(mockClient, mockParser, mocks.NewMockMarkdownGenerator(), "test", 1, 0, "", cfg)
	c.progress = progressCh

	downloadChan := make(chan types.DownloadTask, 10)
	markdownChan := make(chan types.MarkdownInfo, 10)
	ctx := context.Background()

	article := types.ArticleInfo{Title: "Original Title", URL: "http://example.com/article", PushRate: 15}
	c.processArticle(ctx, article, downloadChan, markdownChan)

	close(progressCh)
	var articleEvents []types.ProgressEvent
	for evt := range progressCh {
		if evt.Type == types.EventArticleParsed {
			articleEvents = append(articleEvents, evt)
		}
	}

	if len(articleEvents) != 1 {
		t.Fatalf("expected 1 article event, got %d", len(articleEvents))
	}

	evt := articleEvents[0]
	if evt.ArticleTitle != "Original Title" {
		t.Errorf("ArticleTitle = %q, want %q", evt.ArticleTitle, "Original Title")
	}
	if evt.ImageCount != 2 {
		t.Errorf("ImageCount = %d, want 2", evt.ImageCount)
	}
}

func TestProgress_DownloadWorkerEmitsEvents(t *testing.T) {
	progressCh := make(chan types.ProgressEvent, 50)

	mockClient := &mocks.MockHTTPClient{
		DoFunc: func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 404,
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		},
	}

	cfg := &config.Config{
		Crawler: config.CrawlerConfig{
			Delays: config.DelayConfig{MinMs: 0, MaxMs: 0},
		},
	}

	c := NewCrawlerWithDependencies(mockClient, mocks.NewMockParser(), mocks.NewMockMarkdownGenerator(), "test", 1, 0, "", cfg)
	c.progress = progressCh

	taskChan := make(chan types.DownloadTask, 1)
	taskChan <- types.DownloadTask{ImageURL: "http://example.com/img.jpg", SavePath: "/tmp/test.jpg"}
	close(taskChan)

	var wg sync.WaitGroup
	wg.Add(1)
	ctx := context.Background()

	go c.downloadWorker(ctx, 1, taskChan, &wg)
	wg.Wait()

	close(progressCh)
	var startEvents, failEvents []types.ProgressEvent
	for evt := range progressCh {
		switch evt.Type {
		case types.EventDownloadStart:
			startEvents = append(startEvents, evt)
		case types.EventDownloadFail:
			failEvents = append(failEvents, evt)
		}
	}

	if len(startEvents) != 1 {
		t.Errorf("expected 1 download start event, got %d", len(startEvents))
	}
	if len(failEvents) != 1 {
		t.Errorf("expected 1 download fail event, got %d", len(failEvents))
	}
	if len(startEvents) > 0 && startEvents[0].WorkerID != 1 {
		t.Errorf("start event WorkerID = %d, want 1", startEvents[0].WorkerID)
	}
}

// newProgressTestCrawler 建立無延遲、注入進度 channel 與 MockLogger 的測試用 Crawler，
// 回傳的 slice 指標會收集 Error 等級的日誌
func newProgressTestCrawler(client *mocks.MockHTTPClient, parser *mocks.MockParser, fileURL string) (*Crawler, chan types.ProgressEvent, *[]string) {
	cfg := &config.Config{
		Crawler: config.CrawlerConfig{
			Channels: config.ChannelConfig{ArticleInfo: 10},
		},
	}
	errorLogs := &[]string{}
	progressCh := make(chan types.ProgressEvent, 50)

	c := NewCrawlerWithDependencies(client, parser, mocks.NewMockMarkdownGenerator(), "test", 1, 0, fileURL, cfg)
	c.progress = progressCh
	c.logger = &mocks.MockLogger{
		ErrorFunc: func(format string, args ...any) {
			*errorLogs = append(*errorLogs, fmt.Sprintf(format, args...))
		},
	}
	return c, progressCh, errorLogs
}

// drainEvents 取出 channel 中指定類型的事件
func drainEvents(ch chan types.ProgressEvent, eventType types.EventType) []types.ProgressEvent {
	close(ch)
	var events []types.ProgressEvent
	for evt := range ch {
		if evt.Type == eventType {
			events = append(events, evt)
		}
	}
	return events
}

// 列表頁回傳非 200 時應記錄錯誤，而非當成 0 篇文章的正常頁面
func TestArticleProducer_ListPageHTTPError(t *testing.T) {
	client := &mocks.MockHTTPClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			status := http.StatusOK
			if !strings.HasSuffix(req.URL.Path, "/index.html") {
				status = http.StatusServiceUnavailable
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
		},
	}

	c, progressCh, errorLogs := newProgressTestCrawler(client, mocks.NewMockParser(), "")
	if err := c.articleProducer(context.Background(), make(chan types.ArticleInfo, 10)); err == nil {
		t.Error("articleProducer() error = nil, want error when every list page fails")
	}

	if len(*errorLogs) != 1 || !strings.Contains((*errorLogs)[0], "503") {
		t.Errorf("error logs = %q, want exactly one mentioning 503", *errorLogs)
	}
	if events := drainEvents(progressCh, types.EventPageParsed); len(events) != 0 {
		t.Errorf("got %d EventPageParsed, want 0", len(events))
	}
}

// 下載失敗的所有路徑都要發送 EventDownloadFail，
// 否則 TUI 的下載進度到不了 100%，且 worker 狀態停在下載中
func TestDownload_FailurePathsEmitFailEvent(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	existingDir := t.TempDir()
	okResponse := func() *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data"))}
	}

	tests := []struct {
		name string
		run  func(c *Crawler)
	}{
		{"建立請求失敗", func(c *Crawler) { c.fetchImage(context.Background(), 1, "://bad") }},
		{"網路錯誤", func(c *Crawler) { c.fetchImage(context.Background(), 1, "https://example.com/a.jpg") }},
		{"建立目錄失敗", func(c *Crawler) { c.saveToFile(okResponse(), filepath.Join(blocker, "sub", "a.jpg"), 1) }},
		{"建立檔案失敗", func(c *Crawler) { c.saveToFile(okResponse(), existingDir, 1) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &mocks.MockHTTPClient{
				DoFunc: func(_ *http.Request) (*http.Response, error) {
					return nil, errors.New("connection reset")
				},
			}
			c, progressCh, _ := newProgressTestCrawler(client, mocks.NewMockParser(), "")
			tt.run(c)

			if events := drainEvents(progressCh, types.EventDownloadFail); len(events) != 1 {
				t.Errorf("got %d EventDownloadFail, want 1", len(events))
			}
		})
	}
}

// TUI 模式使用 NoopLogger，錯誤必須透過 EventError 才能讓使用者看到
func TestCrawler_ErrorsEmitErrorEvent(t *testing.T) {
	statusClient := func(status int) *mocks.MockHTTPClient {
		return &mocks.MockHTTPClient{
			DoFunc: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
			},
		}
	}
	articles := func() chan types.ArticleInfo { return make(chan types.ArticleInfo, 10) }

	tests := []struct {
		name    string
		status  int
		fileURL string
		run     func(c *Crawler)
	}{
		{"看板不存在", http.StatusNotFound, "", func(c *Crawler) {
			_ = c.articleProducer(context.Background(), articles())
		}},
		{"文章爬取失敗", http.StatusNotFound, "", func(c *Crawler) {
			_, _, _ = c.fetchAndParseArticle(context.Background(), types.ArticleInfo{URL: "https://example.com/a"})
		}},
		{"檔案不存在", http.StatusOK, filepath.Join(t.TempDir(), "missing.txt"), func(c *Crawler) {
			_ = c.articleProducerFromFile(context.Background(), articles())
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, progressCh, errorLogs := newProgressTestCrawler(statusClient(tt.status), mocks.NewMockParser(), tt.fileURL)
			tt.run(c)

			events := drainEvents(progressCh, types.EventError)
			if len(events) != 1 || len(*errorLogs) != 1 {
				t.Fatalf("got %d EventError and %d error logs, want 1 each", len(events), len(*errorLogs))
			}
			if events[0].Message != (*errorLogs)[0] {
				t.Errorf("event message %q != log %q", events[0].Message, (*errorLogs)[0])
			}
		})
	}
}

// TestProgress_ParseInterruptedDoesNotEmitError 驗證 ctx 取消後的解析失敗不會回報為錯誤。
// 中斷時 body 讀到一半會解析失敗，若發出 EventError，使用者按 Ctrl+C 會看到多餘的錯誤訊息。
func TestProgress_ParseInterruptedDoesNotEmitError(t *testing.T) {
	progressCh := make(chan types.ProgressEvent, 50)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mockClient := &mocks.MockHTTPClient{
		DoFunc: func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader("<html></html>")),
			}, nil
		},
	}

	mockParser := &mocks.MockParser{
		ParseArticleContentFunc: func(_ io.Reader) (string, []string, error) {
			cancel() // 模擬解析途中被中斷
			return "", nil, context.Canceled
		},
	}

	cfg := &config.Config{
		Crawler: config.CrawlerConfig{
			Delays: config.DelayConfig{MinMs: 0, MaxMs: 0},
		},
	}

	c := NewCrawlerWithDependencies(mockClient, mockParser, mocks.NewMockMarkdownGenerator(), "test", 1, 0, "", cfg)
	c.progress = progressCh

	article := types.ArticleInfo{Title: "Title", URL: "http://example.com/article", PushRate: 15}
	if _, _, err := c.fetchAndParseArticle(ctx, article); err == nil {
		t.Fatal("expected error when parsing is interrupted")
	}

	close(progressCh)
	for evt := range progressCh {
		if evt.Type == types.EventError {
			t.Errorf("unexpected EventError after interruption: %s", evt.Message)
		}
	}
}
