// Package crawler 實現 PTT 爬蟲的核心邏輯，
// 採用 Producer-Consumer 架構處理文章爬取、圖片下載和 Markdown 生成，
// 並內建 HTTP 429 指數退避重試機制。
package crawler

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twtrubiks/ptt-spider-go/config"
	"github.com/twtrubiks/ptt-spider-go/constants"
	"github.com/twtrubiks/ptt-spider-go/interfaces"
	"github.com/twtrubiks/ptt-spider-go/internal/fileutil"
	"github.com/twtrubiks/ptt-spider-go/internal/ioutil"
	"github.com/twtrubiks/ptt-spider-go/logger"
	"github.com/twtrubiks/ptt-spider-go/markdown"
	"github.com/twtrubiks/ptt-spider-go/performance"
	"github.com/twtrubiks/ptt-spider-go/ptt"
	"github.com/twtrubiks/ptt-spider-go/types"
)

const defaultMonitorInterval = 30 * time.Second

var (
	// 用於清理檔名中的非法字元（含反斜線，防止 Windows 上的路徑穿越）
	invalidChars = regexp.MustCompile(`[\\/:*?"<>|]`)

	// 合法的看板名稱白名單，防止 board 參數進入 filepath.Join 造成路徑穿越
	validBoardPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// validateBoard 驗證看板名稱。
// 看板模式（fileURL 為空）必須指定看板名稱；
// 名稱只允許英數字、底線與連字號，防止路徑穿越。
func validateBoard(board, fileURL string) error {
	if board == "" {
		if fileURL == "" {
			return fmt.Errorf("看板模式必須指定看板名稱")
		}
		return nil
	}
	if !validBoardPattern.MatchString(board) {
		return fmt.Errorf("看板名稱 %q 不合法，只允許英數字、底線與連字號", board)
	}
	return nil
}

// randomDelay 根據設定的延遲範圍回傳隨機延遲時間，當 min >= max 時直接回傳 min
func randomDelay(minDelay, maxDelay time.Duration) time.Duration {
	if maxDelay <= minDelay {
		return minDelay
	}
	rangeMs := int((maxDelay - minDelay) / time.Millisecond)
	return minDelay + time.Duration(rand.IntN(rangeMs))*time.Millisecond
}

// WorkerChannels 包含所有工人使用的 channels
type WorkerChannels struct {
	ArticleInfo  chan types.ArticleInfo
	DownloadTask chan types.DownloadTask
	MarkdownTask chan types.MarkdownInfo
}

// Workers 包含所有工人的 WaitGroup
type Workers struct {
	Parsers     *sync.WaitGroup
	Downloaders *sync.WaitGroup
	Markdown    *sync.WaitGroup
}

// Option 定義 Crawler 的可選配置函式
type Option func(*Crawler)

// WithProgress 設定進度事件 channel，讓外部（如 TUI）可以訂閱爬蟲的即時進度。
// 當 channel 為 nil 時不發送任何事件。
func WithProgress(ch chan<- types.ProgressEvent) Option {
	return func(c *Crawler) { c.progress = ch }
}

// WithLogger 設定自訂的 Logger 實作，未設定時使用 PlainLogger。
func WithLogger(l logger.Logger) Option {
	return func(c *Crawler) { c.logger = l }
}

// Crawler 結構體包含爬蟲的所有狀態和配置.
// 支援看板模式和檔案模式兩種爬取方式.
type Crawler struct {
	client            interfaces.HTTPClient        // HTTP 客戶端，用於發送請求
	parser            interfaces.Parser            // HTML 解析器
	markdownGenerator interfaces.MarkdownGenerator // Markdown 生成器
	optimizer         *performance.Optimizer       // 效能優化器
	logger            logger.Logger                // 日誌輸出器
	progress          chan<- types.ProgressEvent   // 進度事件 channel（nil 時不發送）
	board             string                       // 看板名稱（看板模式時使用）
	pages             int                          // 要爬取的頁數
	pushRate          int                          // 推文數門檻
	fileURL           string                       // 檔案路徑（檔案模式時使用）
	config            *config.Config               // 配置物件

	// 目錄名註冊表：不同文章的標題與推文數可能相同（如 Re: 系列），
	// 撞名時加序號後綴避免互相覆蓋。contentParser 並行呼叫，需以 mutex 保護。
	dirMu    sync.Mutex
	usedDirs map[string]string // 目錄名 → 文章 URL

	// 文章爬取結果計數，供 Run 判斷是否完全沒有爬到內容
	articlesOK     atomic.Int64
	articlesFailed atomic.Int64
}

// emit 發送進度事件到 progress channel，channel 為 nil 時不執行任何操作。
// 使用 non-blocking send 避免阻塞 crawler 的工作流程。
func (c *Crawler) emit(evt types.ProgressEvent) {
	if c.progress == nil {
		return
	}
	select {
	case c.progress <- evt:
	default:
	}
}

// reportError 記錄錯誤並發送 EventError。
// TUI 模式使用 NoopLogger，錯誤只能透過進度事件讓使用者看到。
// 圖片下載失敗請改用 emitDownloadFail，以維持下載進度的計數。
func (c *Crawler) reportError(format string, args ...any) {
	c.logger.Error(format, args...)
	c.emit(types.ProgressEvent{
		Type:    types.EventError,
		Message: fmt.Sprintf(format, args...),
	})
}

// NewCrawler 建立一個新的 Crawler 實例.
// 參數:
//   - board: 看板名稱
//   - pages: 要爬取的頁數
//   - pushRate: 推文數門檻
//   - fileURL: 包含文章 URL 的檔案路徑（為空時使用看板模式）
//   - cfg: 配置物件
//   - opts: 可選配置（WithProgress、WithLogger 等）
func NewCrawler(board string, pages, pushRate int, fileURL string, cfg *config.Config, opts ...Option) (*Crawler, error) {
	if err := validateBoard(board, fileURL); err != nil {
		return nil, err
	}

	client, err := ptt.NewClientWithConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("建立 client 失敗: %w", err)
	}

	c := &Crawler{
		client:            client,
		parser:            ptt.NewParser(),
		markdownGenerator: markdown.NewGenerator(),
		logger:            logger.NewPlainLogger(),
		board:             board,
		pages:             pages,
		pushRate:          pushRate,
		fileURL:           fileURL,
		config:            cfg,
	}

	for _, opt := range opts {
		opt(c)
	}

	// 在 opts 套用之後建立，確保使用最終的 logger（TUI 模式會注入 NoopLogger）
	c.optimizer = performance.NewOptimizer(defaultMonitorInterval, c.logger)

	return c, nil
}

// NewCrawlerWithDependencies 建立一個新的 Crawler 實例，支援依賴注入
func NewCrawlerWithDependencies(
	client interfaces.HTTPClient,
	parser interfaces.Parser,
	markdownGen interfaces.MarkdownGenerator,
	board string,
	pages, pushRate int,
	fileURL string,
	cfg *config.Config,
) *Crawler {
	log := logger.NewPlainLogger()

	return &Crawler{
		client:            client,
		parser:            parser,
		markdownGenerator: markdownGen,
		optimizer:         performance.NewOptimizer(defaultMonitorInterval, log),
		logger:            log,
		board:             board,
		pages:             pages,
		pushRate:          pushRate,
		fileURL:           fileURL,
		config:            cfg,
	}
}

// initializeChannels 初始化所有工人使用的 channels
func (c *Crawler) initializeChannels() *WorkerChannels {
	return &WorkerChannels{
		ArticleInfo:  make(chan types.ArticleInfo, c.config.Crawler.Channels.ArticleInfo),
		DownloadTask: make(chan types.DownloadTask, c.config.Crawler.Channels.DownloadTask),
		MarkdownTask: make(chan types.MarkdownInfo, c.config.Crawler.Channels.MarkdownTask),
	}
}

// startWorkers 啟動所有工人並返回 WaitGroup
func (c *Crawler) startWorkers(ctx context.Context, channels *WorkerChannels) *Workers {
	var parsersWg, downloadersWg, markdownWg sync.WaitGroup

	// 啟動下載工人池
	numWorkers := c.config.Crawler.Workers
	downloadersWg.Add(numWorkers)
	for i := 1; i <= numWorkers; i++ {
		go c.downloadWorker(ctx, i, channels.DownloadTask, &downloadersWg)
	}

	// 啟動 Markdown 文件產生工人
	markdownWg.Add(1)
	go c.markdownWorker(ctx, channels.MarkdownTask, &markdownWg)

	// 啟動內容解析器
	parserCount := c.config.Crawler.ParserCount
	parsersWg.Add(parserCount)
	for i := 0; i < parserCount; i++ {
		go c.contentParser(ctx, &parsersWg, channels.ArticleInfo, channels.DownloadTask, channels.MarkdownTask)
	}

	return &Workers{
		Parsers:     &parsersWg,
		Downloaders: &downloadersWg,
		Markdown:    &markdownWg,
	}
}

// startProducer 根據模式啟動相應的生產者
func (c *Crawler) startProducer(ctx context.Context, articleChan chan<- types.ArticleInfo) error {
	if c.fileURL != "" {
		return c.articleProducerFromFile(ctx, articleChan)
	}
	return c.articleProducer(ctx, articleChan)
}

// waitAndCleanup 等待所有工人完成並進行清理
func (c *Crawler) waitAndCleanup(workers *Workers, channels *WorkerChannels) {
	// 等待所有文章解析完成後，關閉下載和 Markdown 任務 channel。
	// 必須在主流程同步等待（而非 detached goroutine）：
	// ctx 取消時 downloaders/markdown 會先退出，若不等 parsers，
	// Run 會在 parser 仍在 processArticle 中時返回，
	// TUI 模式隨後關閉 progress channel，parser 的 emit 就會 panic。
	// 同步等待不會 deadlock：parsers 產出時 downloaders/markdown 已在並行消費，
	// 且 dispatch 的 select 均有 ctx.Done() 分支。
	workers.Parsers.Wait()
	close(channels.DownloadTask)
	close(channels.MarkdownTask)

	// 等待所有下載和 Markdown 任務完成
	workers.Downloaders.Wait()
	workers.Markdown.Wait()
}

// logCompletion 記錄完成信息，runErr 為 Run 即將回傳的錯誤
func (c *Crawler) logCompletion(ctx context.Context, startTime time.Time, runErr error) {
	duration := time.Since(startTime)

	switch {
	case runErr != nil:
		c.logger.Error("爬蟲失敗: %v，總耗時: %s", runErr, duration)
	case ctx.Err() != nil:
		c.logger.Warn("爬蟲因中斷信號而結束，總耗時: %s", duration)
	default:
		c.logger.Success("爬蟲結束，總耗時: %s", duration)
	}

	// 記錄最終記憶體狀態
	if c.optimizer != nil {
		finalStats := c.optimizer.GetMemoryStats()
		c.logger.Info("最終記憶體狀態: %s", finalStats.String())
	}

	c.emit(types.ProgressEvent{
		Type:    types.EventCrawlerDone,
		Message: fmt.Sprintf("總耗時: %s", duration),
	})
}

// Run 啟動爬蟲主程序，採用 Producer-Consumer 架構.
//
// 架構說明:
// 1. articleProducer: 產生文章 URL 列表
// 2. contentParser: 解析文章內容並提取圖片 URL（多個並行）
// 3. downloadWorker: 下載圖片檔案（多個並行）
// 4. markdownWorker: 生成 Markdown 檔案（單個）
//
// 支援優雅關閉，當 context 被取消時會停止所有 worker.
//
// 完全沒有爬到內容時回傳錯誤（無法取得文章列表，或所有文章皆失敗）；
// 個別文章或圖片失敗只會記錄，不影響回傳值。
// 被 ctx 中斷不視為失敗，需要區分時請檢查 ctx.Err().
func (c *Crawler) Run(ctx context.Context) error {
	startTime := time.Now()
	c.logger.Info("爬蟲啟動...")

	// 啟動效能監控
	if c.optimizer != nil {
		c.optimizer.Start(ctx)
		defer c.optimizer.Stop()

		// 記錄初始記憶體狀態
		initialStats := c.optimizer.GetMemoryStats()
		c.logger.Info("初始記憶體狀態: %s", initialStats.String())
	}

	// 初始化 channels 和 workers
	channels := c.initializeChannels()
	workers := c.startWorkers(ctx, channels)

	// 非同步啟動生產者，避免 context 取消時阻塞在 channel 寫入造成 deadlock
	producerErr := make(chan error, 1)
	go func() {
		producerErr <- c.startProducer(ctx, channels.ArticleInfo)
	}()

	// 等待完成和清理
	c.waitAndCleanup(workers, channels)

	// ctx 取消時 workers 會提前退出，此時 producer 可能仍在執行。
	// 必須等它結束才能返回，否則 TUI 模式在 Run 返回後關閉 progress channel，
	// producer 的 emit 會對已關閉的 channel 做 send 而 panic。
	err := <-producerErr
	if err == nil && ctx.Err() == nil {
		err = c.checkArticleResults()
	}

	// 記錄完成信息和最終記憶體狀態
	c.logCompletion(ctx, startTime, err)
	return err
}

// checkArticleResults 在所有文章皆爬取失敗時回傳錯誤
func (c *Crawler) checkArticleResults() error {
	if failed := c.articlesFailed.Load(); failed > 0 && c.articlesOK.Load() == 0 {
		return fmt.Errorf("全部 %d 篇文章皆爬取失敗", failed)
	}
	return nil
}

// fetchMaxPage 從看板首頁取得最大頁數
func (c *Crawler) fetchMaxPage(ctx context.Context) (int, error) {
	pageURL := fmt.Sprintf("%s/bbs/%s/index.html", constants.PttBaseURL, c.board)

	req, err := http.NewRequestWithContext(ctx, "GET", pageURL, nil)
	if err != nil {
		return 0, fmt.Errorf("建立請求失敗: %w", err)
	}

	resp, err := doWithRetry(ctx, c.client, req, c.logger)
	if err != nil {
		return 0, fmt.Errorf("發送請求失敗: %w", err)
	}
	defer ioutil.CloseWithLog(resp.Body, "GetMaxPage 回應 Body")

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP 狀態錯誤: %d", resp.StatusCode)
	}

	return c.parser.ParseMaxPage(resp.Body)
}

// fetchArticleList 取得並解析單一列表頁的文章
func (c *Crawler) fetchArticleList(ctx context.Context, pageURL string) ([]types.ArticleInfo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", pageURL, nil)
	if err != nil {
		return nil, fmt.Errorf("建立請求失敗: %w", err)
	}

	resp, err := doWithRetry(ctx, c.client, req, c.logger)
	if err != nil {
		return nil, fmt.Errorf("發送請求失敗: %w", err)
	}
	defer ioutil.CloseWithLog(resp.Body, "列表頁回應 Body")

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP 狀態錯誤: %d", resp.StatusCode)
	}

	return c.parser.ParseArticles(resp.Body)
}

// articleProducer 產生文章資訊到 channel。
// 無法取得最大頁數或所有列表頁皆失敗時回傳錯誤，被中斷時回傳 nil。
func (c *Crawler) articleProducer(ctx context.Context, articleInfoChan chan<- types.ArticleInfo) error {
	defer close(articleInfoChan)

	maxPage, err := c.fetchMaxPage(ctx)
	if err != nil {
		if ctx.Err() != nil {
			c.logger.Warn("獲取最大頁數時被中斷: %v", ctx.Err())
			return nil
		}
		err = fmt.Errorf("獲取最大頁數失敗: %w", err)
		c.reportError("%v", err)
		return err
	}

	c.logger.Info("看板 %s 最大頁數為: %d", c.board, maxPage)

	parsedPages := 0
	var lastErr error
	for i := 0; i < c.pages; i++ {
		// 檢查 context 是否已取消
		select {
		case <-ctx.Done():
			c.logger.Warn("文章列表爬取被中斷")
			return nil
		default:
		}

		currentPage := maxPage - i
		if currentPage < 1 {
			// 已越過看板第一頁，index0.html 等頁面不存在
			c.logger.Warn("要求頁數 %d 超過看板實際頁數 %d，提前結束", c.pages, maxPage)
			break
		}
		pageURL := fmt.Sprintf("%s/bbs/%s/index%d.html", constants.PttBaseURL, c.board, currentPage)
		c.logger.Info("正在爬取看板列表: %s", pageURL)

		articles, err := c.fetchArticleList(ctx, pageURL)
		if err != nil {
			if ctx.Err() != nil {
				c.logger.Warn("列表頁爬取被中斷")
				return nil
			}
			c.reportError("爬取列表頁失敗: %s, 錯誤: %v", pageURL, err)
			lastErr = err
			continue
		}
		parsedPages++

		c.emit(types.ProgressEvent{
			Type:        types.EventPageParsed,
			CurrentPage: i + 1,
			TotalPages:  c.pages,
			Message:     fmt.Sprintf("解析第 %d/%d 頁完成，共 %d 篇文章", i+1, c.pages, len(articles)),
		})

		for _, article := range articles {
			if article.PushRate >= c.pushRate {
				select {
				case <-ctx.Done():
					c.logger.Warn("文章列表發送被中斷")
					return nil
				case articleInfoChan <- article:
				}
			}
		}
	}

	// 部分列表頁失敗時仍有結果；全部失敗則等同沒有爬到任何內容
	if parsedPages == 0 && lastErr != nil {
		return fmt.Errorf("所有列表頁皆爬取失敗: %w", lastErr)
	}
	return nil
}

// contentParser 從文章資訊解析內容，並分派下載和 Markdown 任務
func (c *Crawler) contentParser(ctx context.Context, wg *sync.WaitGroup, articleInfoChan <-chan types.ArticleInfo, downloadTaskChan chan<- types.DownloadTask, markdownTaskChan chan<- types.MarkdownInfo) {
	defer wg.Done()

	for {
		select {
		case <-ctx.Done():
			c.logger.Warn("內容解析器收到中斷信號")
			return
		case article, ok := <-articleInfoChan:
			if !ok {
				return
			}
			c.processArticle(ctx, article, downloadTaskChan, markdownTaskChan)
		}
	}
}

// processArticle 處理單一文章的解析和任務分派
func (c *Crawler) processArticle(ctx context.Context, article types.ArticleInfo, downloadTaskChan chan<- types.DownloadTask, markdownTaskChan chan<- types.MarkdownInfo) {
	logMsg := c.getLogMessage(article)
	c.logger.Info("正在解析文章: %s", logMsg)

	if c.shouldStop(ctx, "內容解析器在延遲時被中斷") {
		return
	}

	parsedTitle, imgURLs, err := c.fetchAndParseArticle(ctx, article)
	if err != nil {
		c.articlesFailed.Add(1)
		return // 錯誤已在函數內記錄
	}
	c.articlesOK.Add(1)

	// 同一張圖可能在原文與推文中重複出現，派發前先去重，
	// 避免多個 worker 同時寫入同一檔案造成毀損
	imgURLs = uniqueStrings(imgURLs)

	finalTitle := c.determineFinalTitle(article, parsedTitle)

	c.emit(types.ProgressEvent{
		Type:         types.EventArticleParsed,
		ArticleTitle: finalTitle,
		ImageCount:   len(imgURLs),
		Message:      fmt.Sprintf("文章「%s」解析完成，發現 %d 張圖片", finalTitle, len(imgURLs)),
	})

	if len(imgURLs) > 0 {
		c.dispatchTasks(ctx, finalTitle, article, imgURLs, downloadTaskChan, markdownTaskChan)
	}
}

// getLogMessage 獲取用於記錄的消息
func (c *Crawler) getLogMessage(article types.ArticleInfo) string {
	if article.Title != "" {
		return article.Title
	}
	return article.URL
}

// shouldStop 檢查是否應該停止，並處理延遲
func (c *Crawler) shouldStop(ctx context.Context, msg string) bool {
	minDelay, maxDelay := c.config.GetDelayRange()
	delay := randomDelay(minDelay, maxDelay)

	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		c.logger.Warn("%s", msg)
		return true
	case <-timer.C:
		return false
	}
}

// fetchAndParseArticle 獲取並解析文章內容
func (c *Crawler) fetchAndParseArticle(ctx context.Context, article types.ArticleInfo) (string, []string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", article.URL, nil)
	if err != nil {
		c.reportError("建立文章請求失敗: %s, 錯誤: %v", article.URL, err)
		return "", nil, err
	}

	resp, err := doWithRetry(ctx, c.client, req, c.logger)
	if err != nil {
		if ctx.Err() != nil {
			c.logger.Warn("文章爬取被中斷")
			return "", nil, err
		}
		c.reportError("爬取文章頁失敗: %s, 錯誤: %v", article.URL, err)
		return "", nil, err
	}
	defer ioutil.CloseWithLog(resp.Body, "回應 Body")

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("HTTP 狀態錯誤: %d", resp.StatusCode)
		c.reportError("爬取文章頁失敗: %s, 錯誤: %v", article.URL, err)
		return "", nil, err
	}

	parsedTitle, imgURLs, err := c.parser.ParseArticleContent(resp.Body)
	if err != nil {
		if ctx.Err() != nil {
			// 中斷時 body 讀到一半會解析失敗，不是真正的錯誤
			c.logger.Warn("文章解析被中斷")
			return "", nil, err
		}
		c.reportError("解析文章頁失敗: %s, 錯誤: %v", article.URL, err)
		return "", nil, err
	}

	return parsedTitle, imgURLs, nil
}

// determineFinalTitle 決定最終使用的標題
func (c *Crawler) determineFinalTitle(article types.ArticleInfo, parsedTitle string) string {
	finalTitle := article.Title
	if (c.fileURL != "" && parsedTitle != "") || (finalTitle == "" && parsedTitle != "") {
		finalTitle = parsedTitle
	}
	return finalTitle
}

// dispatchTasks 分派下載和 Markdown 任務
func (c *Crawler) dispatchTasks(ctx context.Context, finalTitle string, article types.ArticleInfo, imgURLs []string, downloadTaskChan chan<- types.DownloadTask, markdownTaskChan chan<- types.MarkdownInfo) {
	dirName := fmt.Sprintf("%s_%d", cleanFileName(finalTitle), article.PushRate)
	saveDir := filepath.Join(c.board, c.uniqueDirName(dirName, article.URL))

	// 檔名一次算好（含碰撞序號後綴），與 markdown 端共用同一推導邏輯
	fileNames := fileutil.ImageFileNames(imgURLs)

	// 分派下載任務
	for i, imgURL := range imgURLs {
		if c.dispatchDownloadTask(ctx, imgURL, filepath.Join(saveDir, fileNames[i]), downloadTaskChan) {
			return // 被中斷
		}
	}

	// 分派 Markdown 產生任務
	c.dispatchMarkdownTask(ctx, finalTitle, article, imgURLs, saveDir, markdownTaskChan)
}

// uniqueDirName 回傳未被其他文章佔用的目錄名。
// 目錄名已被不同文章佔用時，加上 _2、_3… 序號後綴；
// 同一篇文章（相同 URL）重複處理時回傳相同目錄名。
func (c *Crawler) uniqueDirName(dirName, articleURL string) string {
	c.dirMu.Lock()
	defer c.dirMu.Unlock()

	if c.usedDirs == nil {
		c.usedDirs = make(map[string]string)
	}

	name := dirName
	for i := 2; ; i++ {
		owner, taken := c.usedDirs[name]
		if !taken {
			c.usedDirs[name] = articleURL
			return name
		}
		if owner == articleURL {
			return name
		}
		name = fmt.Sprintf("%s_%d", dirName, i)
	}
}

// dispatchDownloadTask 分派單個下載任務
func (c *Crawler) dispatchDownloadTask(ctx context.Context, imgURL, savePath string, downloadTaskChan chan<- types.DownloadTask) bool {
	select {
	case <-ctx.Done():
		c.logger.Warn("分派下載任務時被中斷")
		return true
	case downloadTaskChan <- types.DownloadTask{
		ImageURL: imgURL,
		SavePath: savePath,
	}:
		return false
	}
}

// dispatchMarkdownTask 分派 Markdown 任務
func (c *Crawler) dispatchMarkdownTask(ctx context.Context, finalTitle string, article types.ArticleInfo, imgURLs []string, saveDir string, markdownTaskChan chan<- types.MarkdownInfo) {
	select {
	case <-ctx.Done():
		c.logger.Warn("分派 Markdown 任務時被中斷")
	case markdownTaskChan <- types.MarkdownInfo{
		Title:      finalTitle,
		ArticleURL: article.URL,
		PushCount:  article.PushRate,
		ImageURLs:  imgURLs,
		SaveDir:    saveDir,
	}:
	}
}

// markdownWorker 處理 Markdown 檔案的產生
func (c *Crawler) markdownWorker(ctx context.Context, tasks <-chan types.MarkdownInfo, wg *sync.WaitGroup) {
	defer wg.Done()
	c.logger.Info("Markdown 工人啟動")

	for {
		select {
		case <-ctx.Done():
			c.logger.Warn("Markdown 工人收到中斷信號")
			return
		case task, ok := <-tasks:
			if !ok {
				c.logger.Success("Markdown 工人結束")
				return
			}
			c.logger.Info("正在為文章「%s」產生 Markdown 檔案", task.Title)
			if err := c.markdownGenerator.Generate(task); err != nil {
				c.reportError("產生 Markdown 失敗: %v", err)
			}
		}
	}
}

// cleanFileName 清理檔名中的非法字元
func cleanFileName(name string) string {
	return invalidChars.ReplaceAllString(name, "")
}

// uniqueStrings 去除重複項目，保留首次出現的順序，回傳新的 slice
func uniqueStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	result := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	return result
}

// emitDownloadFail 發送下載失敗事件。
// 每個已發送 EventDownloadStart 的任務，除非被中斷，失敗時都必須呼叫，
// 否則 TUI 的下載進度到不了 100%。
func (c *Crawler) emitDownloadFail(id int, format string, args ...any) {
	c.emit(types.ProgressEvent{
		Type:     types.EventDownloadFail,
		WorkerID: id,
		Message:  fmt.Sprintf(format, args...),
	})
}

// fetchImage 下載圖片並檢查 HTTP 狀態碼，回傳回應或 nil（表示應跳過）
func (c *Crawler) fetchImage(ctx context.Context, id int, imageURL string) *http.Response {
	req, err := http.NewRequestWithContext(ctx, "GET", imageURL, nil)
	if err != nil {
		c.logger.Error("工人 #%d 建立請求失敗: %s, 錯誤: %v", id, imageURL, err)
		c.emitDownloadFail(id, "建立請求失敗: %s", imageURL)
		return nil
	}

	resp, err := doWithRetry(ctx, c.client, req, c.logger)
	if err != nil {
		if ctx.Err() != nil {
			c.logger.Warn("下載工人 #%d 下載被中斷", id)
		} else {
			c.logger.Error("工人 #%d 下載失敗 (GET): %s, 錯誤: %v", id, imageURL, err)
			c.emitDownloadFail(id, "下載失敗: %s", imageURL)
		}
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		c.logger.Error("工人 #%d 下載失敗 (狀態碼 %d): %s", id, resp.StatusCode, imageURL)
		ioutil.CloseWithLog(resp.Body, fmt.Sprintf("工人 #%d 回應 Body", id))
		c.emitDownloadFail(id, "狀態碼 %d: %s", resp.StatusCode, imageURL)
		return nil
	}
	return resp
}

// saveToFile 將回應 Body 儲存至指定路徑。
// 下載大小受 constants.MaxImageSizeBytes 限制，超限或中途失敗的半截檔會被刪除。
func (c *Crawler) saveToFile(resp *http.Response, savePath string, id int) {
	defer ioutil.CloseWithLog(resp.Body, fmt.Sprintf("工人 #%d 回應 Body", id))

	dir := filepath.Dir(savePath)
	if err := os.MkdirAll(dir, constants.DirPermission); err != nil {
		c.logger.Error("工人 #%d 建立目錄失敗: %s, 錯誤: %v", id, dir, err)
		c.emitDownloadFail(id, "建立目錄失敗: %s", dir)
		return
	}

	file, err := os.Create(savePath)
	if err != nil {
		c.logger.Error("工人 #%d 建立檔案失敗: %s, 錯誤: %v", id, savePath, err)
		c.emitDownloadFail(id, "建立檔案失敗: %s", savePath)
		return
	}

	// 多讀 1 byte 用於偵測回應是否超過大小上限
	written, err := io.Copy(file, io.LimitReader(resp.Body, constants.MaxImageSizeBytes+1))
	ioutil.CloseWithLog(file, fmt.Sprintf("工人 #%d 檔案", id))

	if err != nil {
		c.logger.Error("工人 #%d 寫入檔案失敗: %s, 錯誤: %v", id, savePath, err)
		c.removeIncompleteFile(savePath, id)
		c.emitDownloadFail(id, "寫入失敗: %s", savePath)
		return
	}

	if written > constants.MaxImageSizeBytes {
		c.logger.Error("工人 #%d 圖片超過大小上限 %d bytes，已捨棄: %s", id, constants.MaxImageSizeBytes, savePath)
		c.removeIncompleteFile(savePath, id)
		c.emitDownloadFail(id, "超過大小上限: %s", savePath)
		return
	}

	c.logger.Success("工人 #%d 下載完成: %s", id, savePath)
	c.emit(types.ProgressEvent{
		Type:     types.EventDownloadDone,
		WorkerID: id,
		Message:  savePath,
	})
}

// removeIncompleteFile 刪除下載失敗或超限留下的半截檔
func (c *Crawler) removeIncompleteFile(savePath string, id int) {
	if err := os.Remove(savePath); err != nil {
		c.logger.Error("工人 #%d 清除半截檔失敗: %s, 錯誤: %v", id, savePath, err)
	}
}

// downloadWorker 是 Worker Pool 中的一個工人 Goroutine
func (c *Crawler) downloadWorker(ctx context.Context, id int, tasks <-chan types.DownloadTask, wg *sync.WaitGroup) {
	defer wg.Done()
	c.logger.Info("下載工人 #%d 啟動", id)

	for {
		select {
		case <-ctx.Done():
			c.logger.Warn("下載工人 #%d 收到中斷信號", id)
			return
		case task, ok := <-tasks:
			if !ok {
				c.logger.Success("下載工人 #%d 結束", id)
				return
			}

			minDelay, maxDelay := c.config.GetDelayRange()
			delay := randomDelay(minDelay, maxDelay)
			c.logger.Info("工人 #%d 延遲 %v 後下載: %s", id, delay, task.ImageURL)

			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				c.logger.Warn("下載工人 #%d 在延遲時被中斷", id)
				return
			case <-timer.C:
			}

			c.emit(types.ProgressEvent{
				Type:     types.EventDownloadStart,
				WorkerID: id,
				Message:  task.ImageURL,
			})

			if resp := c.fetchImage(ctx, id, task.ImageURL); resp != nil {
				c.saveToFile(resp, task.SavePath, id)
			}
		}
	}
}

// articleProducerFromFile 從檔案讀取 URL 並產生文章資訊。
// 檔案無法開啟或讀取時回傳錯誤，被中斷時回傳 nil。
func (c *Crawler) articleProducerFromFile(ctx context.Context, articleInfoChan chan<- types.ArticleInfo) error {
	defer close(articleInfoChan)
	c.logger.Info("啟動檔案模式...")

	file, err := os.Open(c.fileURL)
	if err != nil {
		err = fmt.Errorf("開啟檔案失敗: %w", err)
		c.reportError("%v", err)
		return err
	}
	defer ioutil.CloseWithLog(file, "檔案")

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		// 檢查 context 是否已取消
		select {
		case <-ctx.Done():
			c.logger.Warn("檔案讀取被中斷")
			return nil
		default:
		}

		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, constants.PttBaseURL+"/bbs/") {
			// 檔案模式下，推文數為 0，因為我們需要下載所有指定的文章
			select {
			case <-ctx.Done():
				c.logger.Warn("檔案模式文章發送被中斷")
				return nil
			case articleInfoChan <- types.ArticleInfo{
				URL:      line,
				PushRate: 0, // 預設值，因為我們不知道推文數
			}:
			}
		}
	}

	if err := scanner.Err(); err != nil {
		err = fmt.Errorf("讀取檔案時發生錯誤: %w", err)
		c.reportError("%v", err)
		return err
	}
	return nil
}
