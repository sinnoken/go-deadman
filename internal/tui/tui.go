// Package tui renders the monitoring dashboard with Bubble Tea.
package tui

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

const renderFPS = 20 // redraw rate cap

// spareLastColumn lays the screen out one column narrower than the window, so nothing is written to the last column.
// On by default on Windows, where legacy conhost wraps right after the last cell is written: one wide glyph that
// slipped past the width tests would then scroll the whole screen (issue #83). A variable so tests cover both widths.
var spareLastColumn = runtime.GOOS == "windows"

// layoutWidth is the width the screen is laid out with for a window of w columns.
func layoutWidth(w int) int {
	if spareLastColumn && w > 1 {
		return w - 1
	}
	return w
}

var (
	titleStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	headerStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Bold(true)
	upStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	warnStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	downStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	dimStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	labelStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("250")) // group name on a separator row
	arrowStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Bold(true)
	failRowStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Bold(true)
)

type model struct {
	cfg     monitor.Config
	width   int
	height  int
	offset  int // index of the first visible data row
	cols    colMode
	loss    lossMode
	sort    sortMode   // column set by s; separator rows are hidden unless in config order
	sortAsc bool       // sort direction: false worst first (▼), true best first (▲)
	help    bool       // help screen toggled by ?, replacing the data rows
	helpOff int        // index of the first visible help line; corrected at draw time for the line count
	pal     palette    // latency palette set by c; does not affect stats
	menu    presetMenu // preset menu opened by o (see menu.go)
	mouseOn bool       // m enables mouse capture for wheel scrolling; off by default so the terminal can select text by dragging
	// z freezes the view: it saves each target's Snapshot at press time and renders only from them; probing and stats continue.
	// nil means the live view.
	frozen   map[*monitor.Device]monitor.Snapshot
	hostname string
	version  string
	notice   string // one-line notice from WithNotice (or a rejected size/DF/interval change), pinned to the right of the status line for the whole run

	// status-change alerts (see alert.go); modified only in Update
	state   map[*monitor.Device]bool // whether each target that has a result is down
	flashes map[*monitor.Device]flash
	title   string           // tab title last set
	now     func() time.Time // test clock; time.Now when nil

	// confirmation awaiting a second press of r, p/P or d (see confirm.go)
	confirm    confirmState
	confirmSeq int

	// spinner while waiting for the first result (see spinner.go)
	spinning  bool // spinMsg is scheduled; prevents multiple tick chains
	spinFrame int
}

// Option adjusts the model New builds.
type Option func(*model)

// WithNotice pins a one-line notice (pure ASCII) to the right of the status line for the whole run, not cleared by keys;
// "" means none. It lets configuration problems found before the UI starts stay visible on screen.
func WithNotice(s string) Option {
	return func(m *model) { m.notice = s }
}

// New builds the dashboard model; the caller starts workers with cfg.Start.
// cfg must come from monitor.LoadConfig: a zero Config panics.
func New(cfg monitor.Config, hostname, version string, opts ...Option) tea.Model {
	// Init already set the tab title; record it here so the first dataMsg does not resend it.
	// spinning matches whether Init scheduled a spinMsg; Update maintains it afterwards.
	m := model{cfg: cfg, hostname: hostname, version: version, pal: paletteNamed(cfg.Palette), title: appTitle, spinning: anyPending(cfg.Devices)}
	for _, o := range opts {
		o(&m)
	}
	return m
}

// ---------------------------------------------------------
// On-demand redraw: redraw only when data changes, capped at renderFPS.
// ---------------------------------------------------------

type dataMsg struct{}
type frameMsg struct{}

func waitForUpdate() tea.Cmd {
	return func() tea.Msg {
		<-monitor.Updates()
		return dataMsg{}
	}
}

// redrawNow sends a dataMsg right away so startup redraws with current data instead of waiting for the first update notice.
// After a preset switch the previous program's waitForUpdate goroutine may still be blocked on the shared monitor.Updates()
// and swallow one notice; relying on notices alone, the new program's first redraw would wait for the next probe result.
// dataMsg then enters waitForUpdate via frameMsg, so one program still has a single waiter.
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
		m.width, m.height = layoutWidth(msg.Width), msg.Height
		m.offset = m.clampOffset(m.offset)
	case tea.KeyMsg:
		return m.handleKey(msg)
	case tea.MouseMsg:
		step := 0
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			step = -wheelRows
		case tea.MouseButtonWheelDown:
			step = wheelRows
		}
		// the menu ignores the wheel
		switch m.screen() {
		case screenHelp:
			m.helpOff = m.clampHelp(m.helpOff + step)
		case screenRows:
			m.offset = m.clampOffset(m.offset + step)
		}
	case confirmEndMsg:
		m.endConfirm(msg)
	case dataMsg:
		// redrawn this time; wait one frame before taking the next batch of updates
		alert := m.trackStates(m.clock())
		// get cmd before returning m: startSpinner modifies m, so do not rely on return-expression evaluation order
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

// wheelRows is the number of rows each wheel notch scrolls.
const wheelRows = 3

// handleKey handles keys. Global bindings (q/Ctrl+C) work on every screen; then the active screen picks the key:
// the menu through menuKey, help through helpKey, the data rows through the bindings table (bindings.go).
// Destructive bindings need two presses within confirmWindow (see confirm.go); any other key cancels a pending confirmation.
func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := normalizeKey(msg.String())
	b, bound := lookupBinding(key)
	if bound && b.global {
		cmd := b.run(&m, key)
		return m, cmd
	}
	armed := m.confirm
	m.confirm = confirmState{}
	switch m.screen() {
	case screenMenu:
		return m.menuKey(key)
	case screenHelp:
		return m.helpKey(key)
	}
	switch {
	case !bound:
	case b.scroll != nil:
		m.offset = m.clampOffset(b.scroll(key, m.offset, m.visibleRows(), len(m.cfg.Devices)))
	case b.destructive():
		return m.guard(b, key, armed)
	case b.run != nil:
		cmd := b.run(&m, key)
		return m, cmd
	}
	return m, nil
}

// resetStats clears every target's stats and ends active flashes.
func (m *model) resetStats() {
	for _, d := range m.cfg.Devices {
		if !d.IsSeparator() {
			d.ResetStats()
		}
	}
	m.endFlashes()
}

// endFlashes ends active flashes after a stats reset (r, p/P, d).
// It keeps each target's previous up/down state (m.state): the first result after a reset flashes only on a real change,
// so a target that was already down does not flash again.
func (m *model) endFlashes() {
	clear(m.flashes)
}

// ---------------------------------------------------------
// Vertical scrolling
// ---------------------------------------------------------

// fixed lines besides data rows: status line, header, rule (3 above) + blank line, footer (2 below)
const chromeRows = 5

// visibleRows is the number of data rows per page (separators included), at least 1.
func (m model) visibleRows() int {
	return max(m.height-chromeRows, 1)
}

func (m model) clampOffset(off int) int {
	return max(min(off, m.rowCount()-m.visibleRows()), 0)
}

// ---------------------------------------------------------
// Rendering
// ---------------------------------------------------------

func (m model) View() string {
	if m.height == 0 || m.width == 0 {
		return " Loading..."
	}
	rows := m.rows()
	switch m.screen() {
	case screenHelp:
		return m.frame(rows, m.helpBody())
	case screenMenu:
		if w, h, ok := m.menuBox(); ok {
			return m.menuOverlay(rows, w, h)
		}
		// too small for a box: the list goes full screen, replacing the data rows
		return m.frame(rows, m.menuBody())
	}
	return m.frame(rows, m.rowsBody(rows))
}

// probeMode summarizes the probe path of all targets: native, fallback, or the native count when mixed.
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

// Flash highlights the whole row: red background for down, green for recovered.
var (
	flashDownStyle = failRowStyle.Reverse(true)
	flashUpStyle   = upStyle.Bold(true).Reverse(true)
)

func renderRow(l layout, ds monitor.Snapshot, cols colMode, lm lossMode, pal palette, fl flashKind, frame int) string {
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
	// the baseline (median) is computed once per row, shared by the RTT column and every HISTORY bar
	paint := pal.paintFor(ds)
	// When the whole row is styled (down or flashing), individual columns are not colored, so an inner ANSI reset does not cut the outer style.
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
			// DF set and the packet exceeds the path MTU: shown apart from ordinary failure to say it is a size problem, not an outage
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
		switch {
		case ds.DNSFail:
			hist.WriteString(downStyle.Render(truncWidth("DNS RESOLVE FAILED, retrying", l.hist)))
		case ds.Snt > 0 && !ds.LastOK && ds.PathErr != monitor.PathOK:
			// the probe cannot run at all: say why instead of showing a plain loss history
			hist.WriteString(downStyle.Render(truncWidth(ds.PathErr.String(), l.hist)))
		default:
			hist.WriteString(renderHistory(ds, l.hist, paint))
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
