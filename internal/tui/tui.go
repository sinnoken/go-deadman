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
	hostname string
	version  string

	// 狀態變化提示（見 alert.go）；只在 Update 中修改
	state   map[*monitor.Device]bool // 每個已有結果的目標是否失敗
	flashes map[*monitor.Device]flash
	title   string           // 最近一次設定的分頁標題
	now     func() time.Time // 測試用時鐘；nil 時用 time.Now
}

// New 建立儀表板 model；worker 由呼叫端以 cfg.Start 啟動
func New(cfg monitor.Config, hostname, version string) tea.Model {
	// Init 已設定分頁標題，這裡同步記下，避免第一個 dataMsg 重送相同標題
	return model{cfg: cfg, hostname: hostname, version: version, title: appTitle}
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
	return tea.Batch(waitForUpdate(), tea.SetWindowTitle(appTitle))
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.offset = m.clampOffset(m.offset)
	case tea.KeyMsg:
		page := m.visibleRows()
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "tab":
			m.cols = (m.cols + 1) % colModes
		case "l":
			m.loss = (m.loss + 1) % lossModes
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
	case dataMsg:
		// 本次已重繪；等一個 frame 再接收下一批更新
		alert := m.trackStates(m.clock())
		return m, tea.Batch(tea.Tick(time.Second/renderFPS, func(time.Time) tea.Msg { return frameMsg{} }), alert)
	case flashEndMsg:
		return m, m.expireFlashes(m.clock())
	case frameMsg:
		return m, waitForUpdate()
	}
	return m, nil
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
	return max(min(off, len(m.cfg.Devices)-m.visibleRows()), 0)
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

	header := strings.Repeat(" ", indW) + l.render(rowCells{
		name: m.cols.label(), addr: "ADDRESS", loss: m.loss.label(),
		rtt: "RTT", avg: "AVG", jit: "JIT",
	})
	if l.hist > 0 {
		header += strings.Repeat(" ", histGapW) + "HISTORY"
	}
	s.WriteString(headerStyle.Render(truncWidth(header, m.width)) + "\n")
	s.WriteString(dimStyle.Render(strings.Repeat("─", m.width)) + "\n")

	devices := m.cfg.Devices
	now := m.clock()
	off := m.clampOffset(m.offset)
	end := min(off+m.visibleRows(), len(devices))
	for _, d := range devices[off:end] {
		if d.IsSeparator() {
			s.WriteString(dimStyle.Render(strings.Repeat(" ", indW)+strings.Repeat("-", max(m.width-indW, 0))) + "\n")
			continue
		}
		s.WriteString(renderRow(l, d.Snapshot(), m.cols, m.loss, m.flashFor(d, now)) + "\n")
	}

	// 設定的 jitter 只套用在 fallback 的送出間隔，native 時不顯示，避免與 JIT 欄混淆
	interval := m.cfg.Interval
	if probe != "native" && probe != "-" {
		interval += fmt.Sprintf(" ±%.f%%", m.cfg.Jitter*100)
	}
	footer := fmt.Sprintf(" Interval: %s | Window: %d | Unit: ms | Tab: name/addr | l: loss | q: quit",
		interval, monitor.WindowSize)
	if off > 0 || end < len(devices) {
		footer = fmt.Sprintf(" Rows %d-%d/%d | ↑↓ PgUp PgDn: scroll |", off+1, end, len(devices)) + footer
	}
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

func renderRow(l layout, ds monitor.Snapshot, cols colMode, lm lossMode, fl flashKind) string {
	indicator := strings.Repeat(" ", indW)
	if ds.Loading {
		indicator = arrowStyle.Render("> ")
	}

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
