package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/progress"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/twtrubiks/ptt-spider-go/types"
)

const (
	maxLogEntries    = 12
	workerStatusIdle = "idle"
)

// package-level 樣式變數，避免在 View() 中每次渲染都重建
var (
	liveDimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	liveTitleStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	liveActiveStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("14"))
	liveIdleStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("242"))
	liveLogHeaderStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("252"))
	liveDoneStyle      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("10"))
	liveErrorStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("9"))
)

// LiveConfig 設定即時進度 TUI 的參數
type LiveConfig struct {
	Board    string
	Pages    int
	PushRate int
}

// progressMsg 包裝 ProgressEvent 為 Bubble Tea 訊息
type progressMsg types.ProgressEvent

// progressDoneMsg 表示進度 channel 已關閉
type progressDoneMsg struct{}

// liveModel 是 Bubble Tea 的即時進度 Model
type liveModel struct {
	cfg        LiveConfig
	progressCh <-chan types.ProgressEvent
	cancel     context.CancelFunc
	width      int
	height     int

	// 進度狀態
	pagesCurrent int
	pagesTotal   int
	articlesOK   int
	imagesTotal  int
	downloadOK   int
	downloadFail int
	errorCount   int // 下載以外的錯誤數

	// Worker 狀態：workerID → 目前訊息
	workers     map[int]string
	maxWorkerID int

	// 最近事件 log
	logs []string

	// 完成狀態
	done     bool
	doneMsg  string
	quitting bool

	// 進度條
	pageBar     progress.Model
	downloadBar progress.Model
}

func newLiveModel(cfg LiveConfig, progressCh <-chan types.ProgressEvent, cancel context.CancelFunc) liveModel {
	pageBar := progress.New(progress.WithColors(lipgloss.Color("#5A56E0"), lipgloss.Color("#04B575")), progress.WithWidth(40))
	downloadBar := progress.New(progress.WithColors(lipgloss.Color("#FF6B6B"), lipgloss.Color("#4ECDC4")), progress.WithWidth(40))

	return liveModel{
		cfg:         cfg,
		progressCh:  progressCh,
		cancel:      cancel,
		width:       80,
		pagesTotal:  cfg.Pages,
		workers:     make(map[int]string),
		pageBar:     pageBar,
		downloadBar: downloadBar,
	}
}

func (m liveModel) Init() tea.Cmd {
	return waitForProgress(m.progressCh)
}

func (m liveModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c":
			m.quitting = true
			m.cancel()
			return m, tea.Quit
		case "q":
			if m.done {
				return m, tea.Quit
			}
			m.quitting = true
			m.cancel()
			return m, tea.Quit
		case "enter":
			if m.done {
				return m, tea.Quit
			}
		}

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		barWidth := msg.Width - 30
		if barWidth < 20 {
			barWidth = 20
		}
		if barWidth > 60 {
			barWidth = 60
		}
		m.pageBar.SetWidth(barWidth)
		m.downloadBar.SetWidth(barWidth)

	case progressMsg:
		evt := types.ProgressEvent(msg)
		m.handleEvent(evt)

		if m.done {
			return m, nil
		}
		return m, waitForProgress(m.progressCh)

	case progressDoneMsg:
		m.done = true
		return m, nil
	}

	return m, nil
}

func (m *liveModel) handleEvent(evt types.ProgressEvent) {
	ts := time.Now().Format("15:04:05")

	switch evt.Type {
	case types.EventPageParsed:
		m.pagesCurrent = evt.CurrentPage
		m.pagesTotal = evt.TotalPages
		m.addLog(ts, "INFO", evt.Message)

	case types.EventArticleParsed:
		m.articlesOK++
		m.imagesTotal += evt.ImageCount
		m.addLog(ts, " OK ", fmt.Sprintf("文章「%s」: %d 張圖片", evt.ArticleTitle, evt.ImageCount))

	case types.EventDownloadStart:
		m.workers[evt.WorkerID] = evt.Message
		if evt.WorkerID > m.maxWorkerID {
			m.maxWorkerID = evt.WorkerID
		}

	case types.EventDownloadDone:
		m.downloadOK++
		m.workers[evt.WorkerID] = workerStatusIdle

	case types.EventDownloadFail:
		m.downloadFail++
		m.workers[evt.WorkerID] = workerStatusIdle
		m.addLog(ts, " ERR", fmt.Sprintf("Worker#%d %s", evt.WorkerID, evt.Message))

	case types.EventError:
		m.errorCount++
		m.addLog(ts, " ERR", evt.Message)

	case types.EventCrawlerDone:
		m.done = true
		m.doneMsg = evt.Message
		m.addLog(ts, "DONE", evt.Message)
	}
}

func (m *liveModel) addLog(ts, level, msg string) {
	entry := fmt.Sprintf("%s [%s] %s", ts, level, msg)
	m.logs = append(m.logs, entry)
	if len(m.logs) > maxLogEntries {
		m.logs = m.logs[len(m.logs)-maxLogEntries:]
	}
}

func (m liveModel) View() tea.View {
	if m.quitting {
		return m.newAltScreenView("正在停止爬蟲...\n")
	}

	var b strings.Builder

	// 標題
	b.WriteString(liveTitleStyle.Render("PTT Spider"))
	b.WriteString("\n")

	// 設定資訊
	b.WriteString(liveDimStyle.Render(fmt.Sprintf("看板: %s    頁數: %d    推文門檻: ≥%d",
		m.cfg.Board, m.cfg.Pages, m.cfg.PushRate)))
	b.WriteString("\n\n")

	// 頁面進度
	pagePercent := 0.0
	if m.pagesTotal > 0 {
		pagePercent = float64(m.pagesCurrent) / float64(m.pagesTotal)
	}
	fmt.Fprintf(&b, "  頁面  %s %d/%d",
		m.pageBar.ViewAs(pagePercent), m.pagesCurrent, m.pagesTotal)
	b.WriteString("\n")

	// 下載進度
	downloadTotal := m.imagesTotal
	downloadDone := m.downloadOK + m.downloadFail
	downloadPercent := 0.0
	if downloadTotal > 0 {
		downloadPercent = float64(downloadDone) / float64(downloadTotal)
	}
	downloadInfo := fmt.Sprintf("%d/%d", downloadDone, downloadTotal)
	if m.downloadFail > 0 {
		downloadInfo += fmt.Sprintf(" (%d 失敗)", m.downloadFail)
	}
	fmt.Fprintf(&b, "  下載  %s %s",
		m.downloadBar.ViewAs(downloadPercent), downloadInfo)
	b.WriteString("\n")

	// 文章統計
	b.WriteString(liveDimStyle.Render(fmt.Sprintf("  文章: %d 篇已解析，共發現 %d 張圖片",
		m.articlesOK, m.imagesTotal)))
	b.WriteString("\n\n")

	// Worker 狀態
	if m.maxWorkerID > 0 {
		for id := 1; id <= m.maxWorkerID; id++ {
			status, ok := m.workers[id]
			if !ok {
				continue
			}
			if status == workerStatusIdle || status == "" {
				b.WriteString(liveDimStyle.Render(fmt.Sprintf("  Worker#%d ", id)))
				b.WriteString(liveIdleStyle.Render(workerStatusIdle))
			} else {
				b.WriteString(liveDimStyle.Render(fmt.Sprintf("  Worker#%d ", id)))
				b.WriteString(liveActiveStyle.Render(truncate(status, 50)))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	// 最近事件 log（根據終端高度動態調整顯示行數）
	if len(m.logs) > 0 {
		// 計算固定區域佔用的行數：
		// 標題(1) + 設定(1) + 空行(1) + 頁面進度(1) + 下載進度(1) + 統計(1) + 空行(1)
		// + workers + 空行(1) + 日誌標題(1) + 日誌空行(1) + 底部(1) = 11 + workerCount
		fixedLines := 12 + len(m.workers)

		maxVisible := len(m.logs)
		if m.height > 0 {
			available := max(m.height-fixedLines, 3)
			maxVisible = min(maxVisible, available)
		}

		visibleLogs := m.logs[len(m.logs)-maxVisible:]

		b.WriteString(liveLogHeaderStyle.Render("最近事件"))
		b.WriteString("\n")
		for _, entry := range visibleLogs {
			b.WriteString(liveDimStyle.Render("  " + entry))
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	// 底部
	if m.done {
		b.WriteString(m.doneSummary())
		b.WriteString("\n")
		b.WriteString(liveDimStyle.Render("按 Enter 或 q 離開"))
		b.WriteString("\n")
	} else {
		b.WriteString(liveDimStyle.Render("Ctrl+C 優雅停止"))
		b.WriteString("\n")
	}

	return m.newAltScreenView(b.String())
}

// doneSummary 產生結束訊息，過程中有錯誤時不顯示為成功
func (m liveModel) doneSummary() string {
	if m.errorCount > 0 {
		return liveErrorStyle.Render(fmt.Sprintf("已結束，過程中發生 %d 個錯誤。%s", m.errorCount, m.doneMsg))
	}
	return liveDoneStyle.Render(fmt.Sprintf("完成！%s", m.doneMsg))
}

// newAltScreenView 建立啟用 AltScreen 的 tea.View
// （v2 改為在 View 上宣告式設定，取代 v1 的 tea.WithAltScreen program option）
func (m liveModel) newAltScreenView(content string) tea.View {
	v := tea.NewView(content)
	v.AltScreen = true
	return v
}

// waitForProgress 建立一個 tea.Cmd 等待下一個進度事件
func waitForProgress(ch <-chan types.ProgressEvent) tea.Cmd {
	return func() tea.Msg {
		evt, ok := <-ch
		if !ok {
			return progressDoneMsg{}
		}
		return progressMsg(evt)
	}
}

// truncate 截斷字串到指定的 rune 數，以 rune 為單位避免切壞 UTF-8 多位元組字元
func truncate(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen-3]) + "..."
}

// RunLiveTUI 啟動即時進度 TUI，阻塞直到爬蟲完成或使用者中斷。
// progressCh 由 Crawler 的 WithProgress option 注入的同一個 channel。
// cancel 用於取消 crawler 的 context，不論 TUI 因何種原因結束都會呼叫。
func RunLiveTUI(cfg LiveConfig, progressCh <-chan types.ProgressEvent, cancel context.CancelFunc) error {
	return runProgram(tea.NewProgram(newLiveModel(cfg, progressCh, cancel)), cancel)
}

// runProgram 執行 Bubble Tea 程式，返回前必定取消 crawler 的 context
// （SIGTERM/SIGINT 由 Bubble Tea 攔截並直接結束，不會經過 Update 的 cancel；
// 正常完成時爬蟲已結束，多呼叫一次 cancel 沒有影響）。
func runProgram(p *tea.Program, cancel context.CancelFunc) error {
	defer cancel()
	_, err := p.Run()
	return err
}
