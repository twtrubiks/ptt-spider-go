package crawler

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/twtrubiks/ptt-spider-go/config"
	"github.com/twtrubiks/ptt-spider-go/mocks"
	"github.com/twtrubiks/ptt-spider-go/types"
)

// TestRun_ReturnsErrorOnlyWhenNothingCrawled 驗證 Run 的回傳值：
// 完全沒有爬到內容才算失敗，部分失敗、沒有符合條件的文章與中斷都不算。
func TestRun_ReturnsErrorOnlyWhenNothingCrawled(t *testing.T) {
	tests := []struct {
		name    string
		failing []string // 路徑結尾符合者回傳 404
		push    int
		file    string
		cancel  bool
		wantErr string // 空字串表示不應回傳錯誤
	}{
		{name: "全部成功"},
		{name: "看板不存在", failing: []string{"/index.html"}, wantErr: "獲取最大頁數失敗"},
		{name: "所有列表頁失敗", failing: []string{"/index2.html", "/index1.html"}, wantErr: "所有列表頁皆爬取失敗"},
		{name: "部分列表頁失敗", failing: []string{"/index2.html"}},
		{name: "所有文章失敗", failing: []string{"/M.1.html", "/M.2.html"}, wantErr: "篇文章皆爬取失敗"},
		{name: "部分文章失敗", failing: []string{"/M.1.html"}},
		{name: "沒有文章達到推文門檻", push: 999},
		{name: "輸入檔不存在", file: filepath.Join(t.TempDir(), "missing.txt"), wantErr: "開啟檔案失敗"},
		{name: "使用者中斷", cancel: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &mocks.MockHTTPClient{
				DoFunc: func(req *http.Request) (*http.Response, error) {
					if err := req.Context().Err(); err != nil {
						return nil, err
					}
					status := http.StatusOK
					for _, suffix := range tt.failing {
						if strings.HasSuffix(req.URL.Path, suffix) {
							status = http.StatusNotFound
						}
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
				},
			}
			parser := &mocks.MockParser{
				ParseMaxPageFunc: func(io.Reader) (int, error) { return 2, nil },
				ParseArticlesFunc: func(io.Reader) ([]types.ArticleInfo, error) {
					return []types.ArticleInfo{
						{Title: "a", URL: "https://www.ptt.cc/bbs/test/M.1.html", PushRate: 10},
						{Title: "b", URL: "https://www.ptt.cc/bbs/test/M.2.html", PushRate: 10},
					}, nil
				},
				ParseArticleContentFunc: func(io.Reader) (string, []string, error) { return "t", nil, nil },
			}
			cfg := config.DefaultConfig()
			cfg.Crawler.Delays.MinMs, cfg.Crawler.Delays.MaxMs = 0, 0

			// pages=3 超過看板的 2 頁，一併涵蓋提前結束的路徑
			c := NewCrawlerWithDependencies(client, parser, mocks.NewMockMarkdownGenerator(), "test", 3, tt.push, tt.file, cfg)
			c.logger = &mocks.MockLogger{}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				cancel()
			}

			err := c.Run(ctx)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("Run() error = %v, want nil", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("Run() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}
