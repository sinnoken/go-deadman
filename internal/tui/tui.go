// Package tui 以 Bubble Tea 繪製監控儀表板。
package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

const renderFPS = 20 // 重繪頻率上限

var (
	titleStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	headerStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Bold(true)
	upStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	warnStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	downStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	dimStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	labelStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("250")) // 分隔列的群組名稱
	arrowStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Bold(true)
	failRowStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Bold(true)
)

type model struct {
	cfg     monitor.Config
	width   int
	height  int
	offset  int // 第一個可見資料列的索引
	cols    colMode
	loss    lossMode
	sort    sortMode   // s 切換的排序欄；非設定順序時隱藏分隔列
	sortAsc bool       // 排序方向：false 由差到好（▼／v），true 由好到差（▲／^）
	help    bool       // ? 切換的說明畫面，取代資料列
	helpOff int        // 說明畫面第一個可見行的索引；繪製時依行數再修正
	pal     palette    // c 切換的延遲配色；不影響統計
	glyphs  glyphMode  // 畫面字元集（unicode／ascii，見 glyphs.go）；啟動時決定
	menu    presetMenu // o 開啟的 preset 選單（見 menu.go）
	mouseOn bool       // m 開啟滑鼠捕捉以支援滾輪捲動；預設關閉，讓終端機可直接拖曳選取文字
	// z 凍結畫面：保存按下當下每個目標的 Snapshot，畫面只用它們渲染；探測與統計照常進行。
	// nil 表示即時畫面
	frozen   map[*monitor.Device]monitor.Snapshot
	hostname string
	version  string
	notice   string // WithNotice 設定的一行提示，整個執行期間釘在狀態列右側

	// 狀態變化提示（見 alert.go）；只在 Update 中修改
	state   map[*monitor.Device]bool // 每個已有結果的目標是否失敗
	flashes map[*monitor.Device]flash
	title   string           // 最近一次設定的分頁標題
	now     func() time.Time // 測試用時鐘；nil 時用 time.Now

	// r、p／P、d 等待第二次按下的確認（見 confirm.go）
	confirm    confirmState
	confirmSeq int

	// 等待第一筆結果的轉圈動畫（見 spinner.go）
	spinning  bool // 已排程 spinMsg；避免重複排出多條 tick 鏈
	spinFrame int
}

// Option 調整 New 建立的 model
type Option func(*model)

// WithNotice 在狀態列右側釘上一行提示（純 ASCII），整個執行期間都顯示，不因按鍵消失；
// 空字串表示沒有提示。用於讓畫面啟動前就發現的設定問題在畫面上也看得到
func WithNotice(s string) Option {
	return func(m *model) { m.notice = s }
}

// New 建立儀表板 model；worker 由呼叫端以 cfg.Start 啟動
func New(cfg monitor.Config, hostname, version string, opts ...Option) tea.Model {
	// Init 已設定分頁標題，這裡同步記下，避免第一個 dataMsg 重送相同標題
	// spinning 與 Init 是否排程 spinMsg 一致，之後由 Update 維護
	m := model{cfg: cfg, hostname: hostname, version: version, pal: paletteNamed(cfg.Palette), glyphs: glyphModeNamed(cfg.Glyphs), title: appTitle, spinning: anyPending(cfg.Devices)}
	for _, o := range opts {
		o(&m)
	}
	return m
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

// redrawNow 立即送出 dataMsg：程式啟動時不必等第一則更新通知就以目前資料重繪。
// 切換 preset 後，前一個程式的 waitForUpdate goroutine 可能仍卡在共用的 monitor.Updates()
// 上而吃掉一則通知，新程式若只靠通知，第一次重繪要等到下一筆探測結果。
// dataMsg 之後經 frameMsg 進入 waitForUpdate，所以同一個程式仍只有一個等待者。
func redrawNow() tea.Msg { return dataMsg{} }

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{redrawNow, tea.SetWindowTitle(appTitle)}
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
		if m.menu.open {
			break
		}
		step := 0
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			step = -wheelRows
		case tea.MouseButtonWheelDown:
			step = wheelRows
		}
		if m.help {
			m.helpOff = m.clampHelp(m.helpOff + step)
		} else {
			m.offset = m.clampOffset(m.offset + step)
		}
	case confirmEndMsg:
		m.endConfirm(msg)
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

// handleKey 處理按鍵。說明畫面開啟時只接受 ?／Esc（關閉）、捲動鍵與 q／Ctrl+C（結束），
// 其他按鍵一律忽略，避免在閱讀說明時誤觸 r 重設統計；preset 選單開啟時按鍵由 menuKey 處理。
// 會清空統計的按鍵（destructiveKeys）要在 confirmWindow 內按兩次（見 confirm.go），
// 其他任何按鍵都會取消等待中的確認。
func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := normalizeKey(msg.String())
	if key == "q" || key == "ctrl+c" {
		return m, tea.Quit
	}
	armed := m.confirm
	m.confirm = confirmState{}
	if m.menu.open {
		return m.menuKey(key)
	}
	if key == "?" {
		m.help = !m.help
		m.helpOff = 0
		return m, nil
	}
	if m.help {
		if key == "esc" {
			m.help = false
		} else if off, ok := scrollTo(key, m.helpOff, m.visibleRows(), m.helpLineCount()); ok {
			m.helpOff = m.clampHelp(off)
		}
		return m, nil
	}
	if off, ok := scrollTo(key, m.offset, m.visibleRows(), len(m.cfg.Devices)); ok {
		m.offset = m.clampOffset(off)
		return m, nil
	}
	if slices.Contains(destructiveKeys, key) {
		return m.guard(key, armed)
	}
	switch key {
	case "tab":
		m.cols = (m.cols + 1) % colModes
	case "l":
		m.loss = (m.loss + 1) % lossModes
	case "s":
		// 排序改變後整份清單換了順序，回到頂端才看得到最差的目標
		m.sort, m.sortAsc = nextSort(m.sort, m.sortAsc, 1)
		m.offset = 0
	case "S":
		m.sort, m.sortAsc = nextSort(m.sort, m.sortAsc, -1)
		m.offset = 0
	case "m":
		// 預設不捕捉滑鼠：能直接選取複製比滾輪重要。開啟後滾輪可捲動，但拖曳選取需按修飾鍵
		m.mouseOn = !m.mouseOn
		if m.mouseOn {
			return m, tea.EnableMouseCellMotion
		}
		return m, tea.DisableMouse
	case "z":
		// 凍結時轉圈的 tick 鏈在下一個 spinMsg 停止；解除凍結時若仍有等待中的目標再重新開始
		if m.frozen == nil {
			m.frozen = freeze(m.cfg.Devices)
		} else {
			m.frozen = nil
			cmd := m.startSpinner()
			return m, cmd
		}
	case "c":
		// 只改變上色方式，不重設統計
		m.pal = (m.pal + 1) % palettes
	case "i", "I":
		// i 往長、I 往短，到兩端時停住；不重設統計
		dir := 1
		if key == "I" {
			dir = -1
		}
		m.setInterval(nextInterval(m.cfg.CurrentInterval(), dir))
	case "o":
		m.openMenu()
	}
	return m, nil
}

// scrollTo 回傳捲動鍵移動後、尚未修正範圍的位置（page 是一頁的行數，last 是 End 的目標）；
// 不是捲動鍵時 ok 為 false。資料列、說明畫面與 preset 選單的游標共用同一組按鍵
func scrollTo(key string, off, page, last int) (int, bool) {
	switch key {
	case "up", "k":
		return off - 1, true
	case "down", "j":
		return off + 1, true
	case "pgup", "b":
		return off - page, true
	case "pgdown", "f", " ":
		return off + page, true
	case "home", "g":
		return 0, true
	case "end", "G":
		return last, true
	}
	return off, false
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

// 資料列以外的固定行數：狀態列、表頭、橫線（上方 3 行）＋ 空行、footer（下方 2 行）
const chromeRows = 5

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
	if m.menu.open {
		if w, h, ok := m.menuBox(); ok {
			return m.menuOverlay(w, h)
		}
		// 畫面太小放不下方框：清單改為全螢幕，取代資料列
		return m.dashboard(true)
	}
	return m.dashboard(false)
}

// dashboard 畫出狀態列、表頭、資料列與頁尾；menuList 為 true 時以 preset 清單取代資料列
func (m model) dashboard(menuList bool) string {
	l := computeLayout(m.width, m.cols, m.loss.width())
	g := m.glyphs.set()
	var s strings.Builder

	rows := m.rows()
	probe := probeMode(m.cfg.Devices)
	s.WriteString(m.statusLine(rows, probe) + "\n")

	lossLabel, rttLabel, avgLabel, jitLabel := m.loss.label(), "RTT", "AVG", "JIT"
	switch mark := m.sortMarkFor(); m.sort {
	case sortLoss:
		lossLabel += mark
	case sortRTT:
		rttLabel += mark
	case sortAvg:
		avgLabel += mark
	case sortJit:
		jitLabel += mark
	}
	header := strings.Repeat(" ", indW) + l.render(rowCells{
		name: m.cols.label(), addr: "ADDRESS", loss: lossLabel,
		rtt: rttLabel, avg: avgLabel, jit: jitLabel,
	})
	if l.hist > 0 {
		header += strings.Repeat(" ", histGapW) + "HISTORY"
	}
	switch {
	case menuList:
		header = strings.Repeat(" ", indW) + "PRESETS"
	case m.help:
		header = strings.Repeat(" ", indW) + "KEYS"
	}
	s.WriteString(headerStyle.Render(truncWidth(header, m.width)) + "\n")
	s.WriteString(dimStyle.Render(strings.Repeat(g.hRule, m.width)) + "\n")

	now := m.clock()
	off := m.clampOffset(m.offset)
	end := min(off+m.visibleRows(), len(rows))
	rowsInfo := ""
	switch {
	case menuList:
		lines, info := m.menuLines(m.width, m.visibleRows())
		for _, line := range lines {
			s.WriteString(line + "\n")
		}
		rowsInfo = info
	case m.help:
		lines := helpLines(m.width, g)
		hOff := m.clampHelp(m.helpOff)
		hEnd := min(hOff+m.visibleRows(), len(lines))
		for _, line := range lines[hOff:hEnd] {
			s.WriteString(line + "\n")
		}
		if hOff > 0 || hEnd < len(lines) {
			rowsInfo = fmt.Sprintf("Lines %d-%d/%d", hOff+1, hEnd, len(lines))
		}
	default:
		for _, r := range rows[off:end] {
			if r.d.IsSeparator() {
				s.WriteString(separatorLine(r.d.SeparatorLabel(), m.width, g) + "\n")
				continue
			}
			fl := m.flashFor(r.d, now)
			if m.frozen != nil {
				fl = flashNone // 凍結的畫面不閃爍：閃爍代表的是即時的狀態變化
			}
			s.WriteString(renderRow(l, r.ds, m.cols, m.loss, m.pal, fl, m.spinFrame, g) + "\n")
		}
	}

	if !m.help && !m.menu.open && (off > 0 || end < len(rows)) {
		rowsInfo = fmt.Sprintf("Rows %d-%d/%d", off+1, end, len(rows))
	}
	s.WriteString("\n" + m.footer(probe, rowsInfo))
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

func renderRow(l layout, ds monitor.Snapshot, cols colMode, lm lossMode, pal palette, fl flashKind, frame int, g *glyphSet) string {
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
	// 基準（中位數）每列只算一次，RTT 欄與每根 HISTORY 柱共用
	paint := pal.paintFor(ds)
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
			st := paint.style(ds.LastRTT)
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
			hist.WriteString(renderHistory(ds, l.hist, paint, g))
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
