// Package tui 以 Bubble Tea 繪製監控儀表板。
package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"go-deadman/internal/monitor"
)

const renderFPS = 20 // 重繪頻率上限

var (
	titleStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	headerStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("208")).Bold(true)
	upStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	warnStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	downStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	dimStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	arrowStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Bold(true)
	failRowStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Bold(true)
)

type model struct {
	cfg      monitor.Config
	width    int
	height   int
	offset   int // 第一個可見資料列的索引
	cols     colMode
	loss     lossMode
	sort     sortMode // s 切換的排序；非設定順序時隱藏分隔列
	help     bool     // ? 切換的說明畫面，取代資料列
	hostname string
	version  string

	// 狀態變化提示（見 alert.go）；只在 Update 中修改
	state   map[*monitor.Device]bool // 每個已有結果的目標是否失敗
	flashes map[*monitor.Device]flash
	title   string           // 最近一次設定的分頁標題
	now     func() time.Time // 測試用時鐘；nil 時用 time.Now

	// 等待第一筆結果的轉圈動畫（見 spinner.go）
	spinning  bool // 已排程 spinMsg；避免重複排出多條 tick 鏈
	spinFrame int
}

// New 建立儀表板 model；worker 由呼叫端以 cfg.Start 啟動
func New(cfg monitor.Config, hostname, version string) tea.Model {
	// Init 已設定分頁標題，這裡同步記下，避免第一個 dataMsg 重送相同標題
	// spinning 與 Init 是否排程 spinMsg 一致，之後由 Update 維護
	return model{cfg: cfg, hostname: hostname, version: version, title: appTitle, spinning: anyPending(cfg.Devices)}
}

// ---------------------------------------------------------
// 按需重繪：資料有變才重繪，並以 renderFPS 為上限
// ---------------------------------------------------------

type dataMsg struct{}
type frameMsg struct{}

func waitForUpdate() tea.Cmd {
	return func() tea.Msg {
		<-monitor.Updates()
		return dataMsg{}
	}
}

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{waitForUpdate(), tea.SetWindowTitle(appTitle)}
	if m.spinning {
		cmds = append(cmds, spinTick())
	}
	return tea.Batch(cmds...)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.offset = m.clampOffset(m.offset)
	case tea.KeyMsg:
		return m.handleKey(msg)
	case tea.MouseMsg:
		if m.help {
			break
		}
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.offset = m.clampOffset(m.offset - wheelRows)
		case tea.MouseButtonWheelDown:
			m.offset = m.clampOffset(m.offset + wheelRows)
		}
	case dataMsg:
		// 本次已重繪；等一個 frame 再接收下一批更新
		alert := m.trackStates(m.clock())
		// 先取得 cmd 再回傳 m：startSpinner 會修改 m，不依賴 return 運算式的求值順序
		spin := m.startSpinner()
		return m, tea.Batch(tea.Tick(time.Second/renderFPS, func(time.Time) tea.Msg { return frameMsg{} }), alert, spin)
	case spinMsg:
		cmd := m.advanceSpinner()
		return m, cmd
	case flashEndMsg:
		cmd := m.expireFlashes(m.clock())
		return m, cmd
	case frameMsg:
		return m, waitForUpdate()
	}
	return m, nil
}

// wheelRows 是滑鼠滾輪每一格捲動的列數
const wheelRows = 3

// handleKey 處理按鍵。說明畫面開啟時只接受 ?／Esc（關閉）與 q／Ctrl+C（結束），
// 其他按鍵一律忽略，避免在閱讀說明時誤觸 r 重設統計。
func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch key {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "?":
		m.help = !m.help
		return m, nil
	}
	if m.help {
		if key == "esc" {
			m.help = false
		}
		return m, nil
	}
	page := m.visibleRows()
	switch key {
	case "tab":
		m.cols = (m.cols + 1) % colModes
	case "l":
		m.loss = (m.loss + 1) % lossModes
	case "s":
		// 排序改變後整份清單換了順序，回到頂端才看得到最差的目標
		m.sort = (m.sort + 1) % sortModes
		m.offset = 0
	case "r":
		m.resetStats()
	case "p", "P":
		// p 往大、P 往小；SetProbe 會重設統計
		o := m.cfg.Probe()
		dir := 1
		if key == "P" {
			dir = -1
		}
		o.Size = nextSize(o.Size, dir)
		m.setProbe(o)
	case "d":
		o := m.cfg.Probe()
		o.DF = !o.DF
		m.setProbe(o)
	case "up", "k":
		m.offset = m.clampOffset(m.offset - 1)
	case "down", "j":
		m.offset = m.clampOffset(m.offset + 1)
	case "pgup", "b":
		m.offset = m.clampOffset(m.offset - page)
	case "pgdown", "f", " ":
		m.offset = m.clampOffset(m.offset + page)
	case "home", "g":
		m.offset = 0
	case "end", "G":
		m.offset = m.clampOffset(len(m.cfg.Devices))
	}
	return m, nil
}

// resetStats 清除所有目標的統計並結束進行中的閃爍
func (m *model) resetStats() {
	for _, d := range m.cfg.Devices {
		if !d.IsSeparator() {
			d.ResetStats()
		}
	}
	m.endFlashes()
}

// endFlashes 在統計重設後（r、p／P、d）結束進行中的閃爍。
// 保留每個目標上一次的上下線狀態（m.state）：重設後第一筆結果只有在狀態真的改變時才閃爍，
// 原本就失敗的目標不會因為重設而再閃一次。
func (m *model) endFlashes() {
	clear(m.flashes)
}

// ---------------------------------------------------------
// 垂直捲動
// ---------------------------------------------------------

// 資料列以外的固定行數：標題、副標、空行、表頭、橫線（上方 5 行）＋ 空行、footer（下方 2 行）
const chromeRows = 7

// visibleRows 是一頁可顯示的資料列數（含分隔列），至少 1
func (m model) visibleRows() int {
	return max(m.height-chromeRows, 1)
}

func (m model) clampOffset(off int) int {
	return max(min(off, m.rowCount()-m.visibleRows()), 0)
}

// ---------------------------------------------------------
// 畫面渲染
// ---------------------------------------------------------

func (m model) View() string {
	if m.height == 0 || m.width == 0 {
		return " Loading..."
	}
	l := computeLayout(m.width, m.cols, m.loss.width())
	var s strings.Builder

	s.WriteString(lipgloss.PlaceHorizontal(m.width, lipgloss.Center, titleStyle.Render("go-deadman")) + "\n")
	probe := probeMode(m.cfg.Devices)
	subTitle := fmt.Sprintf("From: %s | Version: %s | Probe: %s", m.hostname, m.version, probe)
	s.WriteString(lipgloss.PlaceHorizontal(m.width, lipgloss.Center, dimStyle.Render(truncWidth(subTitle, m.width))) + "\n\n")

	lossLabel, rttLabel := m.loss.label(), "RTT"
	switch m.sort {
	case sortLoss:
		lossLabel += sortMark
	case sortRTT:
		rttLabel += sortMark
	}
	header := strings.Repeat(" ", indW) + l.render(rowCells{
		name: m.cols.label(), addr: "ADDRESS", loss: lossLabel,
		rtt: rttLabel, avg: "AVG", jit: "JIT",
	})
	if l.hist > 0 {
		header += strings.Repeat(" ", histGapW) + "HISTORY"
	}
	if m.help {
		header = strings.Repeat(" ", indW) + "KEYS"
	}
	s.WriteString(headerStyle.Render(truncWidth(header, m.width)) + "\n")
	s.WriteString(dimStyle.Render(strings.Repeat("─", m.width)) + "\n")

	rows := m.rows()
	now := m.clock()
	off := m.clampOffset(m.offset)
	end := min(off+m.visibleRows(), len(rows))
	if m.help {
		for _, line := range helpLines(m.width, m.visibleRows()) {
			s.WriteString(line + "\n")
		}
	} else {
		for _, r := range rows[off:end] {
			if r.d.IsSeparator() {
				s.WriteString(dimStyle.Render(strings.Repeat(" ", indW)+strings.Repeat("-", max(m.width-indW, 0))) + "\n")
				continue
			}
			s.WriteString(renderRow(l, r.ds, m.cols, m.loss, m.flashFor(r.d, now), m.spinFrame) + "\n")
		}
	}

	// 設定的 jitter 只套用在 fallback 的送出間隔，native 時不顯示，避免與 JIT 欄混淆
	interval := m.cfg.Interval
	if probe != "native" && probe != "-" {
		interval += fmt.Sprintf(" ±%.f%%", m.cfg.Jitter*100)
	}
	// 按鍵提示放最前面，窄畫面截斷時先犧牲後面的資訊；完整按鍵清單在說明畫面
	parts := []string{"?: help", "q: quit"}
	if m.help {
		parts[0] = "?/Esc: close help"
	}
	// 封包設定緊接在按鍵提示後：改變它會重設統計，窄畫面也要看得到目前用的是哪個大小
	parts = append(parts, probeLabel(m.cfg.Probe()))
	if !m.help && (off > 0 || end < len(rows)) {
		parts = append(parts, fmt.Sprintf("Rows %d-%d/%d", off+1, end, len(rows)))
	}
	if m.sort != sortConfig {
		parts = append(parts, "Sort: "+m.sort.label(m.loss))
	}
	parts = append(parts, "Interval: "+interval, fmt.Sprintf("Window: %d", monitor.WindowSize), "Unit: ms")
	footer := " " + strings.Join(parts, " | ")
	s.WriteString("\n" + dimStyle.Render(truncWidth(footer, m.width)))
	return s.String()
}

// probeMode 摘要所有目標走的探測路徑：native、fallback，或兩者混用時的 native 數量
func probeMode(devices []*monitor.Device) string {
	native, settled := 0, 0
	for _, d := range devices {
		if d.IsSeparator() {
			continue
		}
		ds := d.Snapshot()
		if ds.Snt == 0 {
			continue
		}
		settled++
		if ds.Native {
			native++
		}
	}
	switch {
	case settled == 0:
		return "-"
	case native == settled:
		return "native"
	case native == 0:
		return "fallback"
	default:
		return fmt.Sprintf("mixed (%d/%d native)", native, settled)
	}
}

// 閃爍時整列反白：轉為失敗用紅底、恢復用綠底
var (
	flashDownStyle = failRowStyle.Reverse(true)
	flashUpStyle   = upStyle.Bold(true).Reverse(true)
)

func renderRow(l layout, ds monitor.Snapshot, cols colMode, lm lossMode, fl flashKind, frame int) string {
	indicator := rowIndicator(ds, frame)

	name, ip := ds.Name, ds.IP
	if name == "" {
		name = "resolving..."
	}
	switch {
	case ds.DNSFail && ip == "":
		ip = "unresolved"
	case ip == "":
		ip = "resolving..."
	}
	if cols == colsAddr {
		name = ip
	}

	failed := isDown(ds)
	// 整列套用樣式時（失敗或閃爍），個別欄位不再上色，以免內層 ANSI reset 截斷外層樣式
	wholeRow := failed || fl != flashNone
	cells := rowCells{
		name: name,
		addr: ip,
		loss: lm.cell(ds),
		rtt:  fmtMs(ds.LastRTT, ds.HasRTT),
		avg:  fmtMs(ds.AvgRTT, ds.HasRTT),
		jit:  fmtMs(ds.Jitter, ds.HasJitter),
	}
	if ds.Snt > 0 && !ds.LastOK {
		cells.rtt = "FAIL"
		if ds.FragNeeded {
			// 設了 DF 且封包超過路徑 MTU：與一般失敗區分，提示是大小問題而非斷線
			cells.rtt = "FRAG"
		}
	}
	if !wholeRow {
		cells.lossStyle = lossCellStyle(lm, ds)
		if ds.HasRTT {
			st := latencyStyle(ds.LastRTT)
			cells.rttStyle = &st
		}
	}
	line := l.render(cells)

	var hist strings.Builder
	if l.hist > 0 {
		hist.WriteString(strings.Repeat(" ", histGapW))
		if ds.DNSFail {
			hist.WriteString(downStyle.Render(truncWidth("DNS RESOLVE FAILED, retrying", l.hist)))
		} else {
			hist.WriteString(renderHistory(ds, l.hist))
		}
	}

	switch {
	case fl == flashDown:
		line = flashDownStyle.Render(line)
	case fl == flashUp:
		line = flashUpStyle.Render(line)
	case failed:
		line = failRowStyle.Render(line)
	}
	return indicator + line + hist.String()
}
