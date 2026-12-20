package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// ---------------------------------------------------------
// Preset menu: o opens a box over the middle of the dashboard; Enter ends the UI and requests a preset switch.
// ---------------------------------------------------------

// PresetInfo is one preset in the menu, with the same data as -list-presets.
type PresetInfo struct {
	Name        string
	Targets     int
	Description string
}

// WithPresets enables the o preset menu. list is called when the menu is first opened; current is the running preset,
// or "" when loaded with -config (no item is marked). Without it, o does nothing.
func WithPresets(list func() ([]PresetInfo, error), current string) Option {
	return func(m *model) {
		m.menu.list, m.menu.current = list, current
	}
}

// NextPreset returns the preset the user chose in the menu to switch to; m is the model at exit.
// A normal exit (q, Ctrl+C) returns false.
func NextPreset(m tea.Model) (string, bool) {
	mm, ok := m.(model)
	if !ok || mm.menu.next == "" {
		return "", false
	}
	return mm.menu.next, true
}

// Palette returns the latency palette name at exit (c may have changed it) so the switched-to preset keeps it;
// it returns "" when m is not this package's model.
func Palette(m tea.Model) string {
	mm, ok := m.(model)
	if !ok {
		return ""
	}
	return mm.pal.name()
}

type presetMenu struct {
	list    func() ([]PresetInfo, error)
	current string

	loaded bool // list has been called; the result is stable while the UI runs
	items  []PresetInfo
	err    string // message shown when list fails

	open   bool
	cursor int
	offset int    // index of the first visible item; corrected at draw time for the visible row count
	next   string // preset chosen with Enter
}

const (
	menuTitle  = "Presets"
	menuMinW   = 50 // narrower than this or shorter than menuMinH: no box, use a full-screen list
	menuMinH   = 12
	menuMargin = 2 // minimum distance between the box and each screen edge, so the status line and footer show
	countW     = 3 // target count column width
)

var (
	borderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	cursorStyle = lipgloss.NewStyle().Reverse(true).Bold(true)
	fadedStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("240")) // dashboard dimmed beneath the menu
)

// openMenu opens the menu with the cursor on the current preset (or the first item if none).
func (m *model) openMenu() {
	if m.menu.list == nil {
		return
	}
	if !m.menu.loaded {
		items, err := m.menu.list()
		m.menu.loaded = true
		if err != nil {
			m.menu.err = err.Error()
		} else {
			m.menu.items = items
		}
	}
	m.menu.open = true
	m.menu.cursor = max(slices.IndexFunc(m.menu.items, func(p PresetInfo) bool { return p.Name == m.menu.current }), 0)
	m.menu.offset = 0
}

// menuKey handles keys while the menu is open; q/Ctrl+C are handled in handleKey, and any other unlisted key is ignored.
func (m model) menuKey(key string) (tea.Model, tea.Cmd) {
	n, page := len(m.menu.items), m.menuRows()
	cur := m.menu.cursor
	switch key {
	case "esc", "o":
		m.menu.open = false
		return m, nil
	case "enter":
		if n == 0 {
			return m, nil
		}
		m.menu.open = false
		if name := m.menu.items[cur].Name; name != m.menu.current {
			// main stops the current workers, loads the new preset and restarts the UI
			m.menu.next = name
			return m, tea.Quit
		}
		return m, nil
	default:
		cur, _ = scrollTo(key, cur, page, n-1)
	}
	m.menu.cursor = max(min(cur, n-1), 0)
	m.menu.offset = keepVisible(m.menu.offset, m.menu.cursor, page, n)
	return m, nil
}

// keepVisible adjusts the scroll so cur is within the rows visible and never scrolls past the list end.
func keepVisible(off, cur, rows, n int) int {
	off = max(min(off, cur), cur-rows+1)
	return max(min(off, n-rows), 0)
}

// menuBox returns the box width and height (including border); ok is false when the screen is too small, falling back to a full-screen list.
func (m model) menuBox() (w, h int, ok bool) {
	if m.width < menuMinW || m.height < menuMinH {
		return 0, 0, false
	}
	w = min(m.menuNaturalW()+2, m.width-2*menuMargin)
	h = min(max(len(m.menu.items), 1)+2, m.height-2*menuMargin)
	return w, h, true
}

// menuRows is the number of menu items per page.
func (m model) menuRows() int {
	if _, h, ok := m.menuBox(); ok {
		return h - 2
	}
	return m.visibleRows()
}

// nameW is the name column width: the longest preset name.
func (m model) nameW() int {
	w := 0
	for _, p := range m.menu.items {
		w = max(w, lipgloss.Width(p.Name))
	}
	return w
}

// menuNaturalW is the width of the widest item untruncated, at least wide enough for the title.
func (m model) menuNaturalW() int {
	w := lipgloss.Width(menuTitle) + 6
	if m.menu.err != "" {
		w = max(w, lipgloss.Width(m.menu.err)+2)
	}
	for _, p := range m.menu.items {
		w = max(w, joinedSegsW(m.itemSegs(p, false, m.nameW())))
	}
	return w
}

// itemSegs splits an item into separately colored segments: cursor, current marker, name, target count, description.
func (m model) itemSegs(p PresetInfo, cursor bool, nameW int) []styledText {
	ptr, mark := "  ", "  "
	if cursor {
		ptr = "> "
	}
	if p.Name == m.menu.current {
		mark = "* "
	}
	return []styledText{
		{" " + ptr, arrowStyle},
		{mark, arrowStyle},
		{fitWidth(p.Name, nameW), lipgloss.NewStyle()},
		{fmt.Sprintf("  %*d  ", countW, p.Targets), dimStyle},
		{p.Description + " ", dimStyle},
	}
}

func joinedSegsW(segs []styledText) int {
	w := 0
	for _, s := range segs {
		w += lipgloss.Width(s.text)
	}
	return w
}

// renderSegs emits the segments in order with total width exactly w: truncating on overflow, padding otherwise.
// When plain is non-nil the segment styles are ignored and the whole line uses plain (the highlighted cursor row).
func renderSegs(segs []styledText, w int, plain *lipgloss.Style) string {
	var b, raw strings.Builder
	avail := w
	for _, s := range segs {
		if avail <= 0 {
			break
		}
		t := s.text
		if lipgloss.Width(t) > avail {
			t = truncWidth(t, avail)
		}
		avail -= lipgloss.Width(t)
		raw.WriteString(t)
		b.WriteString(s.style.Render(t))
	}
	pad := strings.Repeat(" ", max(avail, 0))
	if plain != nil {
		return plain.Render(raw.String() + pad)
	}
	return b.String() + pad
}

// menuLines returns at most rows lines of menu items, each exactly width wide, plus a position hint while scrolling (e.g. "Rows 3-12/22").
func (m model) menuLines(width, rows int) ([]string, string) {
	if m.menu.err != "" || len(m.menu.items) == 0 {
		msg := m.menu.err
		if msg == "" {
			msg = "no presets"
		}
		return []string{renderSegs([]styledText{{" " + msg, downStyle}}, width, nil)}, ""
	}
	n := len(m.menu.items)
	rows = max(rows, 1)
	off := keepVisible(m.menu.offset, m.menu.cursor, rows, n)
	end := min(off+rows, n)
	nameW := m.nameW()
	out := make([]string, 0, end-off)
	for i := off; i < end; i++ {
		var plain *lipgloss.Style
		if i == m.menu.cursor {
			plain = &cursorStyle
		}
		out = append(out, renderSegs(m.itemSegs(m.menu.items[i], i == m.menu.cursor, nameW), width, plain))
	}
	info := ""
	if off > 0 || end < n {
		info = fmt.Sprintf("Rows %d-%d/%d", off+1, end, n)
	}
	return out, info
}

// boxLines draws a w x h box: title on the top border, the scroll position hint on the bottom border.
func (m model) boxLines(w, h int) []string {
	inner := w - 2
	items, info := m.menuLines(inner, h-2)
	rest := inner - lipgloss.Width(glyphs.hRule+" "+menuTitle+" ")
	top := borderStyle.Render(glyphs.topL+glyphs.hRule+" ") + titleStyle.Render(menuTitle) + borderStyle.Render(" "+strings.Repeat(glyphs.hRule, rest)+glyphs.topR)
	bottom := strings.Repeat(glyphs.hRule, inner)
	if info != "" && lipgloss.Width(info)+4 <= inner {
		bottom = strings.Repeat(glyphs.hRule, inner-lipgloss.Width(info)-3) + " " + info + " " + glyphs.hRule
	}
	out := make([]string, 0, h)
	out = append(out, top)
	side := borderStyle.Render(glyphs.vRule)
	for i := range h - 2 {
		line := strings.Repeat(" ", inner)
		if i < len(items) {
			line = items[i]
		}
		out = append(out, side+line+side)
	}
	return append(out, borderStyle.Render(glyphs.bottomL+bottom+glyphs.bottomR))
}

// menuOverlay pads the dimmed rows screen to the full screen height (footer stays on the last line), then overlays the box at the center.
func (m model) menuOverlay(rows []row, w, h int) string {
	lines := strings.Split(m.underMenu(rows), "\n")
	if pad := m.height - len(lines); pad > 0 {
		lines = slices.Insert(lines, len(lines)-1, make([]string, pad)...)
	}
	for i, l := range lines {
		if l != "" {
			lines[i] = fadedStyle.Render(ansi.Strip(l))
		}
	}
	return strings.Join(overlay(lines, m.boxLines(w, h), (m.width-w)/2, (m.height-h)/2), "\n")
}

const sgrReset = "\x1b[0m"

// overlay covers base with box's lines starting at row y, column x and returns the new lines; base is not modified.
// It slices ANSI-aware, keeping text and styles on both sides of the box; a cut through a wide (CJK) character
// replaces that character with spaces so the columns on both sides do not shift.
func overlay(base, box []string, x, y int) []string {
	out := slices.Clone(base)
	for i, b := range box {
		r := y + i
		if r < 0 || r >= len(out) {
			continue
		}
		line, bw := out[r], ansi.StringWidth(b)
		lw := ansi.StringWidth(line)

		left := ansi.Truncate(line, x, "")
		if strings.Contains(left, "\x1b") {
			left += sgrReset // do not let an unterminated style on the left leak into the box
		}
		left += strings.Repeat(" ", x-ansi.StringWidth(left))

		right := ""
		if cut := x + bw; lw > cut {
			right = ansi.TruncateLeft(line, cut, "")
			if ansi.StringWidth(right) > lw-cut {
				right = " " + ansi.TruncateLeft(line, cut+1, "")
			}
		}
		out[r] = left + b + right
	}
	return out
}
