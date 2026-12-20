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
// preset 選單
// ---------------------------------------------------------

// fakePresets 回傳 n 個 preset（p00、p01…）與一個計算呼叫次數的 list 函式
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

// menuModel 是有 n 個 preset、目前為 current 的 internet 儀表板
func menuModel(t *testing.T, width, height, n int, current string) model {
	t.Helper()
	m := presetModel(t, width, height)
	list, _ := fakePresets(n)
	WithPresets(list, current)(&m)
	return m
}

// key 送出特殊按鍵（press 只處理捲動用的按鍵與字元）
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
	// New 套用選項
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
	for _, want := range []string{"┌─ Presets ", "* p02", "Preset number 4", "↑↓: select  Enter: switch  Esc: close"} {
		if !strings.Contains(v, want) {
			t.Errorf("menu view lacks %q:\n%s", want, v)
		}
	}
	// 底下的儀表板仍在
	if !strings.Contains(v, "go-deadman") || !strings.Contains(v, "HOSTNAME") {
		t.Errorf("dashboard should stay under the menu:\n%s", v)
	}

	// 選單開啟時其他按鍵一律忽略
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

	// Esc 與 o 都能關閉；再次開啟時不重新載入清單，游標回到目前的 preset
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

	// 說明畫面開啟時 o 被忽略
	h := presetModel(t, 120, 30)
	WithPresets(list, "")(&h)
	if h = press(press(h, "?"), "o"); h.menu.open || !h.help {
		t.Error("o should be ignored while help is open")
	}
}

func TestMenuNavigation(t *testing.T) {
	m := menuModel(t, 120, 20, 30, "") // 方框可容納 20-4-2 = 14 項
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
		{"up", 0}, // 不越過頂端
		{"down", 1},
		{"j", 2},
		{"k", 1},
		{tea.KeyPgDown, 1 + page},
		{"f", 1 + 2*page},
		{tea.KeyPgDown, 29}, // 不越過結尾
		{"down", 29},
		{tea.KeyPgUp, 29 - page},
		{"b", 29 - 2*page},
		{"home", 0},
		{"end", 29},
		{"g", 0},
		{"G", 29},
		{" ", 29},
		{"x", 29}, // 未定義的按鍵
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
		// 游標所在的項目永遠可見，位置提示在下框線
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
	// 視窗變小後游標仍可見（捲動位置在繪製時修正）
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
		{8, 9, 5, 10, 5}, // 不捲過結尾
		{0, 0, 5, 3, 0},  // 項目比可見列少
		{3, 0, 5, 0, 0},  // 沒有項目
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
	// -config：沒有目前的 preset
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
	// Enter 在目前的 preset 上只關閉選單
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
	// 一般的結束不切換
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
	// 空清單
	m = presetModel(t, 30, 30)
	WithPresets(func() ([]PresetInfo, error) { return nil, nil }, "")(&m)
	if v := press(m, "o").View(); !strings.Contains(v, "no presets") {
		t.Errorf("empty menu:\n%s", v)
	}
}

func TestMenuFitsScreen(t *testing.T) {
	base := menuModel(t, 120, 30, 25, "p03")
	// 加上長名稱與 CJK 說明，讓截斷也被涵蓋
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
		// 每個寬度配上方框門檻附近與極端的高度，每個高度配上門檻附近與極端的寬度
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
			// 方框模式下頁尾留在最後一行，狀態列在第一行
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
	m := press(menuModel(t, 100, menuMinH-1, 30, ""), "o") // 太矮：全螢幕清單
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
	// 方框外的儀表板文字以 fadedStyle 重新上色，原本的標題樣式不再出現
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
	// 方框左右兩側與原本相同；寬字元被方框邊緣切開時以空白取代，其餘字元不移位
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
	// 右側的樣式保留：middle 原為綠色、right tail 原為紅色
	if p := styleAt(t, out[0], "right tail"); !hasParams(p, "91") {
		t.Errorf("right side lost its colour: %v", p)
	}
	if p := styleAt(t, out[0], "part of line"); !hasParams(p, "92") {
		t.Errorf("middle part lost its colour: %v", p)
	}
	if p := styleAt(t, out[0], "left"); !hasParams(p, "91") {
		t.Errorf("left side lost its colour: %v", p)
	}
	// 方框本身不沾染左側的樣式
	if p := styleAt(t, out[3], "[BOX-4]"); len(p) != 0 && !slices.ContainsFunc(p, func(s string) bool { return s == "0" || s == "" }) {
		t.Errorf("box inherited the base style: %v", p)
	}
	// 超出 base 範圍的方框行被略過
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
	// 80 欄：先捨棄提示，捲動位置與封包大小保留
	m.width = 80
	if f := footerOf(m.View()); strings.Contains(f, "o: presets") || !strings.HasSuffix(f, fmt.Sprintf("Rows 1-%d/%d | 56B ", m.visibleRows(), n)) {
		t.Errorf("80-column footer = %q", f)
	}
	// 提示比排序與配色重要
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
	for g := range glyphModes {
		set := g.set()
		if g == glyphUnicode && set.topL+set.topR+set.bottomL+set.bottomR != "┌┐└┘" {
			t.Errorf("unicode corners = %q%q%q%q, want ┌┐└┘", set.topL, set.topR, set.bottomL, set.bottomR)
		}
		for _, width := range []int{menuMinW, 60, 80, 100, 120, 200} {
			for _, height := range []int{menuMinH, 20, 40} {
				m := menuModel(t, width, height, 30, "p05")
				m.glyphs = g
				m = press(m, "o")
				w, h, ok := m.menuBox()
				if !ok {
					t.Fatalf("%s %dx%d: no box", g.name(), width, height)
				}
				for _, l := range m.boxLines(w, h) {
					if lw := lipgloss.Width(l); lw != w {
						t.Fatalf("%s %dx%d: box line is %d cells, want %d: %q", g.name(), width, height, lw, w, l)
					}
				}
				base := strings.Split(m.dashboard(false), "\n")
				if pad := height - len(base); pad > 0 {
					base = slices.Insert(base, len(base)-1, make([]string, pad)...)
				}
				x, y := (width-w)/2, (height-h)/2
				lines := strings.Split(m.View(), "\n")
				if len(lines) != height {
					t.Fatalf("%s %dx%d: %d lines", g.name(), width, height, len(lines))
				}
				for i, l := range lines {
					want := lipgloss.Width(base[i])
					if i >= y && i < y+h {
						want = max(want, x+w)
					}
					if got := lipgloss.Width(l); got != want || got > width {
						t.Fatalf("%s %dx%d: line %d is %d cells, want %d: %q", g.name(), width, height, i, got, want, l)
					}
				}
			}
		}
	}
}
