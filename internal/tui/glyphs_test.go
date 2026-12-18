package tui

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

var (
	uni = glyphUnicode.set()
	asc = glyphASCII.set()
)

// layoutGlyphs 是欄寬計算假設為 1 格的符號
func layoutGlyphs(g *glyphSet) []string {
	return append([]string{g.hRule, g.vRule, g.topL, g.topR, g.bottomL, g.bottomR, g.sortDesc, g.sortAsc, g.up, g.down, g.loss}, g.bars[:]...)
}

func TestGlyphSets(t *testing.T) {
	for g := range glyphModes {
		for _, s := range layoutGlyphs(g.set()) {
			if w := lipgloss.Width(s); w != 1 {
				t.Errorf("%s: %q is %d cells, want 1", g.name(), s, w)
			}
		}
		set := g.set()
		if slices.Contains(set.bars[:], set.loss) || len(slices.Compact(slices.Clone(set.bars[:]))) != histLevels {
			t.Errorf("%s: bars %q must be distinct and differ from the loss glyph %q", g.name(), set.bars, set.loss)
		}
		if glyphModeNamed(g.name()) != g {
			t.Errorf("glyphModeNamed(%q) != %d", g.name(), g)
		}
	}
	// ascii 字元集全為 ASCII
	all := append(layoutGlyphs(asc), asc.plusMinus, asc.dash)
	for _, s := range all {
		for _, r := range s {
			if r >= utf8.RuneSelf {
				t.Errorf("ascii glyph %q contains %U", s, r)
			}
		}
	}
	// 具體名稱與 monitor.GlyphModes（除 auto 外）一致；未知值為 unicode
	if !slices.Equal(glyphModeNames[:], monitor.GlyphModes[1:]) || monitor.GlyphModes[0] != monitor.DefaultGlyphs {
		t.Errorf("glyph names %v vs monitor.GlyphModes %v", glyphModeNames, monitor.GlyphModes)
	}
	if glyphModeNamed("auto") != glyphUnicode || glyphModeNamed("") != glyphUnicode {
		t.Error("an unresolved mode must render as unicode")
	}
	if glyphMode(-1).set() != uni || glyphModes.set() != uni {
		t.Error("out-of-range glyphMode must fall back to unicode")
	}
}

// setDetection 替換偵測用的替換點，測試結束後還原
func setDetection(t *testing.T, goos string, env map[string]string, cp uint32) {
	t.Helper()
	oldOS, oldEnv, oldCP := hostOS, getenv, consoleOutputCP
	t.Cleanup(func() { hostOS, getenv, consoleOutputCP = oldOS, oldEnv, oldCP })
	hostOS = goos
	getenv = func(k string) string { return env[k] }
	consoleOutputCP = func() uint32 { return cp }
}

func TestLegacyCJKConsole(t *testing.T) {
	cases := []struct {
		goos string
		env  map[string]string
		cp   uint32
		want bool
	}{
		{"windows", nil, 950, true},
		{"windows", nil, 932, true},
		{"windows", nil, 936, true},
		{"windows", nil, 949, true},
		{"windows", nil, 437, false},
		{"windows", nil, 65001, false}, // chcp 65001：UTF-8
		{"windows", nil, 0, false},     // 沒有主控台
		{"windows", map[string]string{"WT_SESSION": "abc"}, 950, false},
		{"windows", map[string]string{"TERM_PROGRAM": "vscode"}, 950, false},
		{"linux", nil, 950, false},
		{"darwin", nil, 950, false},
	}
	for _, c := range cases {
		setDetection(t, c.goos, c.env, c.cp)
		if got := legacyCJKConsole(); got != c.want {
			t.Errorf("%s env %v cp %d: got %v, want %v", c.goos, c.env, c.cp, got, c.want)
		}
		wantName := "unicode"
		if c.want {
			wantName = "ascii"
		}
		for _, mode := range []string{"", "auto"} {
			if got := ResolveGlyphs(mode); got != wantName {
				t.Errorf("%s env %v cp %d: ResolveGlyphs(%q) = %q, want %q", c.goos, c.env, c.cp, mode, got, wantName)
			}
		}
		// 明確指定時不偵測
		for _, mode := range []string{"unicode", "ascii"} {
			if got := ResolveGlyphs(mode); got != mode {
				t.Errorf("ResolveGlyphs(%q) = %q", mode, got)
			}
		}
	}
}

func TestConsoleCP(t *testing.T) {
	cp := consoleCP()
	if runtime.GOOS != "windows" && cp != 0 {
		t.Errorf("consoleCP on %s = %d, want 0", runtime.GOOS, cp)
	}
}

func TestNewUsesGlyphsAndCarriesThem(t *testing.T) {
	m := testModel(t, 120)
	for _, name := range []string{"ascii", "unicode"} {
		m.cfg.Glyphs = name
		nm := New(m.cfg, "h", "v")
		if got := Glyphs(nm); got != name {
			t.Errorf("Glyphs(New(glyphs: %s)) = %q", name, got)
		}
	}
	if Glyphs(nil) != "" {
		t.Error("Glyphs of a foreign model should be empty")
	}
}

// ascii 字元集的畫面：表頭線、排序標記、HISTORY、群組標題、選單方框、說明與頁尾都改用 ASCII
func TestASCIIGlyphsRendered(t *testing.T) {
	m := testModel(t, 200)
	m.glyphs = glyphASCII
	m.sort = sortRTT
	v := ansi.Strip(m.View())
	if !strings.Contains(v, strings.Repeat("-", 200)) || !strings.Contains(v, "RTTv") {
		t.Errorf("ascii header rule or sort mark missing:\n%s", v)
	}
	if v := ansi.Strip(press(m, "S").View()); !strings.Contains(v, "AVG^") && !strings.Contains(v, "RTT^") && !strings.Contains(v, "LOSS50^") {
		t.Errorf("ascii ascending mark missing:\n%s", v)
	}
	// 每一階柱高與丟包（最新在左），每種配色下丟包都是紅色
	rtts := []float64{1, 3, 6, 14, 34, 80, 300, -1}
	ds := snapshotOf(rtts...)
	withANSI(t)
	for p := range palettes {
		h := renderHistory(ds, 20, p.paintFor(ds), asc)
		if got := ansi.Strip(h); got != "X*+=-:._" {
			t.Errorf("%s ascii history = %q", p.name(), got)
		}
		if got := styleAt(t, h, asc.loss); !hasParams(got, sgrBrightRed) {
			t.Errorf("%s: ascii loss glyph should be red, got %q", p.name(), got)
		}
	}
	if got := ansi.Strip(separatorLine("Cloud edge", 30, asc)); got != "  -- Cloud edge "+strings.Repeat("-", 14) {
		t.Errorf("ascii group header = %q", got)
	}
	help := ansi.Strip(strings.Join(helpLines(200, 100, asc), "\n"))
	if !strings.Contains(help, "LOSS v^") || !strings.Contains(help, "^ v / k j") {
		t.Errorf("ascii help:\n%s", help)
	}
	mm := menuModel(t, 120, 30, 25, "p03")
	mm.glyphs = glyphASCII
	mv := ansi.Strip(press(mm, "o").View())
	if !strings.Contains(mv, "+- Presets ---") || !strings.Contains(mv, "^v: select") {
		t.Errorf("ascii menu:\n%s", mv)
	}
	// fallback 時頁尾的 jitter
	fb := statusModel(t, 200)
	fb.glyphs = glyphASCII
	fb.cfg.Devices[1].UpdateStats(5, true, false)
	if f := footerOf(fb.View()); !strings.Contains(f, "+/-10%") {
		t.Errorf("ascii footer jitter: %q", f)
	}
}

// conhostWidth 以傳統 CJK 主控台的算法量出畫面最寬的一行：寬度不明確的字元佔 2 格。
// 畫面照常以 1 格排版（程式不知道主控台會畫成 2 格，這正是 issue #12），量的時候才改成 2 格。
// 直接用 uniseg 量：lipgloss.Width（x/ansi >= 0.10.4 改用 displaywidth）不看 EastAsianAmbiguousWidth
func conhostWidth(view string) int {
	old := uniseg.EastAsianAmbiguousWidth
	uniseg.EastAsianAmbiguousWidth = 2
	defer func() { uniseg.EastAsianAmbiguousWidth = old }()
	w := 0
	for line := range strings.SplitSeq(view, "\n") {
		w = max(w, uniseg.StringWidth(ansi.Strip(line)))
	}
	return w
}

// ascii 字元集的每種畫面在每個寬度，於傳統 CJK 主控台都不可超出（issue #12）。
// conhostWidth 暫時修改全域設定，不可 t.Parallel
func TestASCIIViewFitsAmbiguousWide(t *testing.T) {
	// 確認模擬有效：unicode 字元集在寬畫面（有 HISTORY）會超出，這正是要修正的問題
	if m := testModel(t, 160); conhostWidth(m.View()) <= m.width {
		t.Fatal("ambiguous = 2 should make the unicode view overflow; the simulation is not in effect")
	}
	forEachModeView(t, glyphASCII, func(m model, what string) {
		t.Helper()
		if w := conhostWidth(m.View()); w > m.width {
			t.Fatalf("ascii %s width %d: a line is %d cells with ambiguous = 2", what, m.width, w)
		}
	})
}

// ascii 字元集的輸出不含任何寬度不明確的字元，除了設定提供的名稱與位址外也不含任何非 ASCII 字元
func TestASCIIViewIsASCII(t *testing.T) {
	ambiguous := func(r rune) bool {
		old := uniseg.EastAsianAmbiguousWidth
		defer func() { uniseg.EastAsianAmbiguousWidth = old }()
		uniseg.EastAsianAmbiguousWidth = 1
		narrow := uniseg.StringWidth(string(r))
		uniseg.EastAsianAmbiguousWidth = 2
		return uniseg.StringWidth(string(r)) != narrow
	}
	if !ambiguous('▇') || !ambiguous('─') || ambiguous('中') || ambiguous('a') {
		t.Fatal("ambiguous() helper is wrong")
	}
	seen := map[string]bool{}
	forEachModeView(t, glyphASCII, func(m model, what string) {
		t.Helper()
		v := ansi.Strip(m.View())
		if seen[v] {
			return
		}
		seen[v] = true
		for _, r := range v {
			if r >= utf8.RuneSelf && ambiguous(r) {
				t.Fatalf("ascii %s width %d: ambiguous-width rune %q (%U)", what, m.width, r, r)
			}
		}
		// 允許設定提供的名稱與位址、preset 選單的說明（可能被截斷，所以逐字元比對）
		var names strings.Builder
		for _, d := range m.cfg.Devices {
			names.WriteString(d.Name + d.IP + d.Host + d.SeparatorLabel())
		}
		if m.menu.list != nil {
			items, _ := m.menu.list()
			for _, it := range items {
				names.WriteString(it.Name + it.Description)
			}
		}
		for _, r := range v {
			if r >= utf8.RuneSelf && !strings.ContainsRune(names.String(), r) {
				t.Fatalf("ascii %s width %d: non-ASCII rune %q (%U) not from the config", what, m.width, r, r)
			}
		}
	})
	// 分頁標題
	m := testModel(t, 120)
	m.glyphs = glyphASCII
	m.trackStates(m.clock())
	if m.title != appTitle+" - 2 down" {
		t.Errorf("ascii window title = %q", m.title)
	}
}

func maxLineWidth(view string) int {
	w := 0
	for line := range strings.SplitSeq(view, "\n") {
		w = max(w, lipgloss.Width(line))
	}
	return w
}
