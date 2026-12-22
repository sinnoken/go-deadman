package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Preset menu
// ---------------------------------------------------------

// fakePresets returns n presets (p00, p01, ...) and a list function that counts calls.
func fakePresets(n int) (func() ([]PresetInfo, error), *int) {
	calls := 0
	return func() ([]PresetInfo, error) {
		calls++
		out := make([]PresetInfo, n)
		for i := range out {
			out[i] = PresetInfo{Name: fmt.Sprintf("p%02d", i), Targets: i + 1, Description: fmt.Sprintf("Preset number %d 的說明", i)}
		}
		return out, nil
	}, &calls
}

// menuModel is an internet dashboard with n presets and current as the running one.
func menuModel(t *testing.T, width, height, n int, current string) model {
	t.Helper()
	m := presetModel(t, width, height)
	list, _ := fakePresets(n)
	WithPresets(list, current)(&m)
	return m
}

// key sends a special key (press only handles scroll keys and characters).
func key(m model, k tea.KeyType) (model, tea.Cmd) {
	next, cmd := m.Update(tea.KeyMsg{Type: k})
	return next.(model), cmd
}

func TestMenuNeedsPresets(t *testing.T) {
	m := presetModel(t, 120, 30)
	if press(m, "o").menu.open {
		t.Error("o without WithPresets should do nothing")
	}
	if f := footerOf(m.View()); strings.Contains(f, "o: presets") {
		t.Errorf("footer should not offer the menu: %q", f)
	}
	// New applies the option
	list, _ := fakePresets(3)
	nm := New(m.cfg, "h", "v", WithPresets(list, "p01")).(model)
	if nm.menu.current != "p01" || nm.menu.list == nil {
		t.Errorf("New did not apply WithPresets: %+v", nm.menu)
	}
}

func TestMenuOpenClose(t *testing.T) {
	m := presetModel(t, 120, 30)
	list, calls := fakePresets(5)
	WithPresets(list, "p02")(&m)

	m = press(m, "o")
	if !m.menu.open || m.menu.cursor != 2 || *calls != 1 {
		t.Fatalf("o should open the menu on the current preset: %+v calls %d", m.menu, *calls)
	}
	v := m.View()
	for _, want := range []string{"┌─ Presets ", "* p02", "Preset number 4", "Up/Dn: select  Enter: switch  Esc: close"} {
		if !strings.Contains(v, want) {
			t.Errorf("menu view lacks %q:\n%s", want, v)
		}
	}
	// the dashboard underneath is still there
	if !strings.Contains(v, "go-deadman") || !strings.Contains(v, "HOSTNAME") {
		t.Errorf("dashboard should stay under the menu:\n%s", v)
	}

	// other keys are ignored while the menu is open
	before := m.cfg.Devices[1].Snapshot().Snt
	for _, k := range []string{"tab", "l", "s", "r", "p", "d", "i", "c", "?"} {
		m = press(m, k)
	}
	next, _ := m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress})
	m = next.(model)
	if !m.menu.open || m.help || m.cols != colsBoth || m.loss != lossWindow || m.sort != sortConfig || m.pal != palRelative || m.offset != 0 {
		t.Errorf("keys should be ignored while the menu is open: %+v", m)
	}
	if m.cfg.Probe() != (monitor.ProbeOptions{Size: monitor.DefaultSize}) || m.cfg.CurrentInterval().String() != "1s" {
		t.Errorf("probe settings changed while the menu was open: %+v %v", m.cfg.Probe(), m.cfg.CurrentInterval())
	}
	if m.cfg.Devices[1].Snapshot().Snt != before {
		t.Error("r must not reset while the menu is open")
	}
	if _, cmd := m.Update(runes("q")); count[tea.QuitMsg](collect(cmd)) != 1 {
		t.Error("q should still quit from the menu")
	}
	if _, cmd := key(m, tea.KeyCtrlC); count[tea.QuitMsg](collect(cmd)) != 1 {
		t.Error("ctrl+c should still quit from the menu")
	}

	// Esc and o both close it; reopening does not reload the list, and the cursor returns to the current preset
	closed, _ := key(m, tea.KeyEsc)
	if closed.menu.open {
		t.Error("Esc should close the menu")
	}
	m = press(m, "j")
	if m = press(m, "o"); m.menu.open {
		t.Error("o should close the menu")
	}
	if m = press(m, "o"); !m.menu.open || m.menu.cursor != 2 || *calls != 1 {
		t.Errorf("reopen: %+v calls %d", m.menu, *calls)
	}

	// o is ignored while help is open
	h := presetModel(t, 120, 30)
	WithPresets(list, "")(&h)
	if h = press(press(h, "?"), "o"); h.menu.open || !h.help {
		t.Error("o should be ignored while help is open")
	}
}

func TestMenuNavigation(t *testing.T) {
	m := menuModel(t, 120, 20, 30, "") // the box fits 20-4-2 = 14 items
	m = press(m, "o")
	if m.menu.cursor != 0 {
		t.Fatalf("without a current preset the cursor starts at the top: %d", m.menu.cursor)
	}
	page := m.menuRows()
	if page != 14 {
		t.Fatalf("menuRows = %d, want 14", page)
	}
	steps := []struct {
		key  any
		want int
	}{
		{"up", 0}, // does not pass the top
		{"down", 1},
		{"j", 2},
		{"k", 1},
		{tea.KeyPgDown, 1 + page},
		{"f", 1 + 2*page},
		{tea.KeyPgDown, 29}, // does not pass the end
		{"down", 29},
		{tea.KeyPgUp, 29 - page},
		{"b", 29 - 2*page},
		{"home", 0},
		{"end", 29},
		{"g", 0},
		{"G", 29},
		{" ", 29},
		{"x", 29}, // undefined key
	}
	for _, s := range steps {
		switch k := s.key.(type) {
		case string:
			m = press(m, k)
		case tea.KeyType:
			m, _ = key(m, k)
		}
		if m.menu.cursor != s.want {
			t.Fatalf("after %v: cursor %d, want %d", s.key, m.menu.cursor, s.want)
		}
		// the cursor's item is always visible, with the position hint on the bottom border
		v := m.View()
		name := fmt.Sprintf(">   p%02d", s.want)
		if !strings.Contains(v, name) {
			t.Fatalf("after %v: %q not visible:\n%s", s.key, name, v)
		}
		off := keepVisible(m.menu.offset, m.menu.cursor, page, 30)
		if want := fmt.Sprintf(" Rows %d-%d/30 ─┘", off+1, off+page); !strings.Contains(v, want) {
			t.Fatalf("after %v: bottom border lacks %q:\n%s", s.key, want, v)
		}
	}
	// after the window shrinks the cursor is still visible (scroll is corrected at draw time)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 14})
	if v := next.(model).View(); !strings.Contains(v, ">   p29") {
		t.Errorf("cursor should stay visible after a resize:\n%s", v)
	}
}

func TestKeepVisible(t *testing.T) {
	cases := []struct{ off, cur, rows, n, want int }{
		{0, 0, 5, 10, 0},
		{0, 7, 5, 10, 3},
		{5, 2, 5, 10, 2},
		{8, 9, 5, 10, 5}, // does not scroll past the end
		{0, 0, 5, 3, 0},  // fewer items than visible rows
		{3, 0, 5, 0, 0},  // no items
	}
	for _, c := range cases {
		if got := keepVisible(c.off, c.cur, c.rows, c.n); got != c.want {
			t.Errorf("keepVisible(%d, %d, %d, %d) = %d, want %d", c.off, c.cur, c.rows, c.n, got, c.want)
		}
	}
}

func TestMenuCurrentMarker(t *testing.T) {
	m := press(menuModel(t, 120, 30, 4, "p03"), "o")
	v := m.View()
	if strings.Count(v, "* ") != 1 || !strings.Contains(v, "> * p03") {
		t.Errorf("only p03 should be marked and hold the cursor:\n%s", v)
	}
	// -config: no current preset
	m = press(menuModel(t, 120, 30, 4, ""), "o")
	if v := m.View(); strings.Contains(v, "* p") || !strings.Contains(v, ">   p00") {
		t.Errorf("no preset should be marked:\n%s", v)
	}
}

func TestMenuEnterSwitches(t *testing.T) {
	m := press(menuModel(t, 120, 30, 4, "p01"), "o")
	if _, ok := NextPreset(m); ok {
		t.Fatal("no preset chosen yet")
	}
	// Enter on the current preset only closes the menu
	same, cmd := key(m, tea.KeyEnter)
	if same.menu.open || cmd != nil {
		t.Errorf("Enter on the current preset should only close the menu: open %v cmd %v", same.menu.open, cmd)
	}
	if _, ok := NextPreset(same); ok {
		t.Error("Enter on the current preset must not request a switch")
	}

	m = press(m, "down")
	next, cmd := key(m, tea.KeyEnter)
	if count[tea.QuitMsg](collect(cmd)) != 1 {
		t.Fatal("Enter should quit the program so main can switch")
	}
	if name, ok := NextPreset(next); !ok || name != "p02" || next.menu.open {
		t.Errorf("NextPreset = %q, %v; open %v", name, ok, next.menu.open)
	}
	// a normal exit does not switch
	if _, ok := NextPreset(press(menuModel(t, 120, 30, 4, ""), "q")); ok {
		t.Error("q must not request a switch")
	}
	if name, ok := NextPreset(nil); ok || name != "" {
		t.Error("NextPreset of a foreign model should be false")
	}
}

func TestPaletteAccessor(t *testing.T) {
	m := press(testModel(t, 120), "c")
	if got := Palette(m); got != monitor.Palettes[1] {
		t.Errorf("Palette = %q, want %q", got, monitor.Palettes[1])
	}
	if got := Palette(nil); got != "" {
		t.Errorf("Palette(nil) = %q", got)
	}
}

func TestMenuListError(t *testing.T) {
	m := presetModel(t, 120, 30)
	WithPresets(func() ([]PresetInfo, error) { return nil, errors.New("preset 載入失敗") }, "x")(&m)
	m = press(m, "o")
	if v := m.View(); !strings.Contains(v, "preset 載入失敗") {
		t.Errorf("menu should show the error:\n%s", v)
	}
	m = press(m, "down")
	if next, cmd := key(m, tea.KeyEnter); cmd != nil || !next.menu.open {
		t.Error("Enter with no presets should do nothing")
	}
	// empty list
	m = presetModel(t, 30, 30)
	WithPresets(func() ([]PresetInfo, error) { return nil, nil }, "")(&m)
	if v := press(m, "o").View(); !strings.Contains(v, "no presets") {
		t.Errorf("empty menu:\n%s", v)
	}
}

func TestMenuFitsScreen(t *testing.T) {
	base := menuModel(t, 120, 30, 25, "p03")
	// add a long name and a CJK description so truncation is covered too
	base.menu.list = func() ([]PresetInfo, error) {
		items, _ := fakePresets(25)
		list, _ := items()
		list[5] = PresetInfo{Name: "a-really-long-preset-name", Targets: 120, Description: strings.Repeat("中華電信骨幹", 20)}
		return list, nil
	}
	for _, cursorKey := range []string{"", "end"} {
		m := press(base, "o")
		if cursorKey != "" {
			m = press(m, cursorKey)
		}
		// pair each width with heights near the box threshold and extremes, and each height with widths near it and extremes
		var sizes [][2]int
		for width := 20; width <= 200; width++ {
			for _, height := range []int{8, menuMinH - 1, menuMinH, menuMinH + 1, 20, 60} {
				sizes = append(sizes, [2]int{width, height})
			}
		}
		for height := 8; height <= 60; height++ {
			for _, width := range []int{20, menuMinW - 1, menuMinW, menuMinW + 1, 80, 120, 200} {
				sizes = append(sizes, [2]int{width, height})
			}
		}
		for _, sz := range sizes {
			width, height := sz[0], sz[1]
			m.width, m.height = width, height
			v := m.View()
			lines := strings.Split(v, "\n")
			if len(lines) > height {
				t.Fatalf("%dx%d: %d lines", width, height, len(lines))
			}
			for i, l := range lines {
				if w := lipgloss.Width(l); w > width {
					t.Fatalf("%dx%d: line %d is %d cells: %q", width, height, i, w, l)
				}
			}
			box := width >= menuMinW && height >= menuMinH
			if got := strings.Contains(v, "┌─ Presets "); got != box {
				t.Fatalf("%dx%d: box drawn %v, want %v:\n%s", width, height, got, box, v)
			}
			if !box && !strings.Contains(v, "PRESETS") {
				t.Fatalf("%dx%d: full-screen list missing:\n%s", width, height, v)
			}
			// in box mode the footer stays on the last line and the status line on the first
			if box && (len(lines) != height || !strings.Contains(lines[0], "go-deadman") || !strings.Contains(lines[height-1], "Esc: close")) {
				t.Fatalf("%dx%d: overlay should fill the screen with status and footer visible:\n%s", width, height, v)
			}
			cur := fmt.Sprintf("p%02d", m.menu.cursor)
			if width >= 30 && !strings.Contains(v, cur) {
				t.Fatalf("%dx%d: cursor item %s not visible:\n%s", width, height, cur, v)
			}
		}
	}
}

func TestMenuFullScreenScrolls(t *testing.T) {
	m := press(menuModel(t, 100, menuMinH-1, 30, ""), "o") // too short: full-screen list
	m = press(m, "end")
	v := m.View()
	rows := m.visibleRows()
	if !strings.Contains(v, ">   p29") || !strings.Contains(footerOf(v), fmt.Sprintf("Rows %d-30/30", 31-rows)) || strings.Contains(v, "┌") {
		t.Errorf("full-screen list should scroll to the cursor:\n%s", v)
	}
	if strings.Contains(v, "Lumen") {
		t.Errorf("the list replaces the rows:\n%s", v)
	}
}

func TestMenuOverlayDimsDashboard(t *testing.T) {
	withANSI(t)
	m := press(menuModel(t, 120, 30, 4, "p00"), "o")
	v := m.View()
	// dashboard text outside the box is recolored with fadedStyle; the original title style no longer appears
	if p := styleAt(t, v, "Lumen-Level3"); !has256(p, "240") {
		t.Errorf("dashboard under the menu should be faded: %v", p)
	}
	if p := styleAt(t, v, "Presets"); !hasParams(p, "1") {
		t.Errorf("menu title should be bold: %v", p)
	}
	if p := styleAt(t, v, "p00"); !hasParams(p, "7") {
		t.Errorf("cursor line should be reversed: %v", p)
	}
}

func TestOverlayPreservesBase(t *testing.T) {
	withANSI(t)
	red := lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	green := lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	base := []string{
		red.Render("left-side text ") + green.Render("middle part of line ") + red.Render("right tail"),
		"中文寬字元中文寬字元中文寬字元中文寬字元中文",
		"short",
		green.Render("0123456789abcdefghijklmnopqrstuvwxyz"),
	}
	box := []string{"[BOX-1]", "[BOX2]", "[BOX-3]", "[BOX-4]"}
	const x = 5
	out := overlay(base, box, x, 0)
	if !strings.Contains(out[0], "\x1b") {
		t.Fatal("test needs ANSI output")
	}
	// both sides of the box match the original; a wide character cut by the box edge becomes a space and other characters do not shift
	want := []string{
		"left-[BOX-1]xt middle part of line right tail",
		"中文 [BOX2] 文寬字元中文寬字元中文寬字元中文",
		"short[BOX-3]",
		"01234[BOX-4]cdefghijklmnopqrstuvwxyz",
	}
	for i, l := range out {
		if got := ansi.Strip(l); got != want[i] {
			t.Errorf("line %d = %q, want %q", i, got, want[i])
		}
		if w := lipgloss.Width(l); w != max(lipgloss.Width(base[i]), x+lipgloss.Width(box[i])) {
			t.Errorf("line %d: width %d, base %d", i, w, lipgloss.Width(base[i]))
		}
	}
	// the right side's style is kept: middle was green, right tail was red
	if p := styleAt(t, out[0], "right tail"); !hasParams(p, "91") {
		t.Errorf("right side lost its colour: %v", p)
	}
	if p := styleAt(t, out[0], "part of line"); !hasParams(p, "92") {
		t.Errorf("middle part lost its colour: %v", p)
	}
	if p := styleAt(t, out[0], "left"); !hasParams(p, "91") {
		t.Errorf("left side lost its colour: %v", p)
	}
	// the box itself does not pick up the left side's style
	if p := styleAt(t, out[3], "[BOX-4]"); len(p) != 0 && !slices.ContainsFunc(p, func(s string) bool { return s == "0" || s == "" }) {
		t.Errorf("box inherited the base style: %v", p)
	}
	// box lines beyond base are skipped
	if got := overlay([]string{"abc"}, []string{"X", "Y"}, 0, -1); len(got) != 1 || got[0] != "Ybc" {
		t.Errorf("negative y: %q", got)
	}
}

func TestFooterMenuHint(t *testing.T) {
	const keys = " ?: help  q: quit  s: sort  p: size  d: DF  c: colors"
	m := menuModel(t, 160, 20, 3, "")
	n := m.rowCount()
	if f := footerOf(m.View()); !strings.HasPrefix(f, keys+menuHint+"  ") || !strings.Contains(f, "relative ") {
		t.Errorf("wide footer should offer o: presets: %q", f)
	}
	// at 80 columns: drop the hint first, keep scroll position and packet size
	m.width = 80
	if f := footerOf(m.View()); strings.Contains(f, "o: presets") || !strings.HasSuffix(f, fmt.Sprintf("Rows 1-%d/%d | 56B ", m.visibleRows(), n)) {
		t.Errorf("80-column footer = %q", f)
	}
	// the hint outranks sort and palette
	m.sort = sortLoss
	for width := 200; width >= 20; width-- {
		m.width = width
		f := footerOf(m.View())
		if strings.Contains(f, "Sort:") && !strings.Contains(f, "o: presets") {
			t.Fatalf("width %d: hint dropped before Sort: %q", width, f)
		}
		if lipgloss.Width(f) > width {
			t.Fatalf("width %d: footer %q", width, f)
		}
	}
}

func TestHelpListsNewKeys(t *testing.T) {
	v := press(testModel(t, 120), "?").View()
	for _, want := range []string{"i / I", "probe interval", "Switch preset"} {
		if !strings.Contains(v, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

// Every menu line must keep the width of the dashboard line it replaces, so the renderer's
// per-line diff stays aligned (issue #63); corners are square (┌┐└┘).
func TestMenuLineWidths(t *testing.T) {
	if glyphs.topL+glyphs.topR+glyphs.bottomL+glyphs.bottomR != "┌┐└┘" {
		t.Errorf("corners = %q%q%q%q, want ┌┐└┘", glyphs.topL, glyphs.topR, glyphs.bottomL, glyphs.bottomR)
	}
	for _, width := range []int{menuMinW, 60, 80, 100, 120, 200} {
		for _, height := range []int{menuMinH, 20, 40} {
			m := menuModel(t, width, height, 30, "p05")
			m = press(m, "o")
			w, h, ok := m.menuBox()
			if !ok {
				t.Fatalf("%dx%d: no box", width, height)
			}
			for _, l := range m.boxLines(w, h) {
				if lw := lipgloss.Width(l); lw != w {
					t.Fatalf("%dx%d: box line is %d cells, want %d: %q", width, height, lw, w, l)
				}
			}
			base := strings.Split(m.underMenu(m.rows()), "\n")
			if pad := height - len(base); pad > 0 {
				base = slices.Insert(base, len(base)-1, make([]string, pad)...)
			}
			x, y := (width-w)/2, (height-h)/2
			lines := strings.Split(m.View(), "\n")
			if len(lines) != height {
				t.Fatalf("%dx%d: %d lines", width, height, len(lines))
			}
			for i, l := range lines {
				want := lipgloss.Width(base[i])
				if i >= y && i < y+h {
					want = max(want, x+w)
				}
				if got := lipgloss.Width(l); got != want || got > width {
					t.Fatalf("%dx%d: line %d is %d cells, want %d: %q", width, height, i, got, want, l)
				}
			}
		}
	}
}
