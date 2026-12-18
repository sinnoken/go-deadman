package tui

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

func TestPaletteOrderMatchesMonitor(t *testing.T) {
	// c 依 monitor.Palettes 的順序循環，零值是預設配色
	if !slices.Equal(paletteNames[:], monitor.Palettes) {
		t.Errorf("paletteNames %v, monitor.Palettes %v", paletteNames, monitor.Palettes)
	}
	if paletteNamed(monitor.DefaultPalette) != 0 || palette(0).name() != monitor.DefaultPalette {
		t.Error("the zero palette must be monitor.DefaultPalette")
	}
	for i, n := range monitor.Palettes {
		if paletteNamed(n) != palette(i) {
			t.Errorf("paletteNamed(%q) = %d", n, paletteNamed(n))
		}
	}
	if paletteNamed("") != 0 || paletteNamed("no-such") != 0 {
		t.Error("empty or unknown names fall back to the default")
	}
}

func TestBaseline(t *testing.T) {
	cases := []struct {
		results []float64 // 負值代表丟包
		want    float64
		ok      bool
	}{
		{nil, 0, false},
		{[]float64{-1, -1}, 0, false},
		{[]float64{30, 10, 20}, 20, true},
		{[]float64{40, 10, -1, 30, 20}, 25, true}, // 偶數筆取中間兩筆平均，丟包不計
		{[]float64{5, 5, 5, 500}, 5, true},        // 偶發的尖峰不影響中位數
	}
	for _, c := range cases {
		got, ok := baseline(snapshotOf(c.results...))
		if got != c.want || ok != c.ok {
			t.Errorf("baseline(%v) = %v, %v; want %v, %v", c.results, got, ok, c.want, c.ok)
		}
	}
	// 只看 History（最多 HistSize 筆）：早已滑出的值不影響
	results := make([]float64, monitor.HistSize+10)
	for i := range results {
		results[i] = 7
	}
	results[0] = 1000
	if got, _ := baseline(snapshotOf(results...)); got != 7 {
		t.Errorf("baseline over a full history = %v", got)
	}
}

func TestIsSlow(t *testing.T) {
	cases := []struct {
		rtt, base, jitter float64
		want              bool
	}{
		{15, 10, 0, false},  // 剛好 1.5 倍不算
		{16, 10, 0, false},  // 超過 1.5 倍但只多 6ms（< 10ms）
		{20, 10, 0, false},  // 多 10ms 不算，要大於
		{20.1, 10, 0, true}, // 1.5 倍以上且多出 > 10ms
		{151, 100, 0, true},
		{140, 100, 0, false},    // 多 40ms 但未達 1.5 倍
		{155, 100, 20, false},   // jitter 20 → 門檻 60ms
		{161, 100, 20, true},    // 多 61ms
		{40, 10, 2, true},       // 3×jitter = 6 < 10，以 10ms 為準
		{0.5, 0.1, 0.01, false}, // 低延遲目標的小波動：倍數大但絕對量小
	}
	for _, c := range cases {
		if got := isSlow(c.rtt, c.base, c.jitter); got != c.want {
			t.Errorf("isSlow(%v, %v, %v) = %v, want %v", c.rtt, c.base, c.jitter, got, c.want)
		}
	}
}

// steady 回傳 n 筆 rtt 之後接著 last 的結果（最新一筆是 last）
func steady(rtt float64, n int, last float64) []float64 {
	r := make([]float64, n, n+1)
	for i := range r {
		r[i] = rtt
	}
	return append(r, last)
}

const (
	sgrTeal   = "73"
	sgrViolet = "177"
)

// colourCheck 檢查 SGR 參數是否為某個配色的顏色
type colourCheck func([]string) bool

func basic(code string) colourCheck {
	return func(p []string) bool { return hasParams(p, code) && len(p) == 1 }
}
func c256(n string) colourCheck { return func(p []string) bool { return has256(p, n) } }

func TestPaletteColoursRTTCell(t *testing.T) {
	withANSI(t)
	cases := []struct {
		name    string
		results []float64
		cell    string
		want    [palettes]colourCheck // relative、classic、colorblind
	}{
		// 穩定的 10ms：大家都是「正常」
		{"steady low", steady(10, 20, 10), "10.0", [palettes]colourCheck{basic(sgrBrightGrn), basic(sgrBrightGrn), c256(sgrTeal)}},
		// 穩定的 300ms：classic 依絕對值為紅，relative 視為該目標的正常值
		{"steady high", steady(300, 20, 300), "300", [palettes]colourCheck{basic(sgrBrightGrn), basic(sgrBrightRed), c256(sgrTeal)}},
		// 平常 10ms 突然 200ms：relative 黃、colorblind 紫，都不用紅色
		{"spike", steady(10, 20, 200), "200", [palettes]colourCheck{basic(sgrBrightYel), basic(sgrBrightRed), c256(sgrViolet)}},
		// 平常 10ms 變 40ms：classic 仍是綠
		{"mild spike", steady(10, 20, 40), "40.0", [palettes]colourCheck{basic(sgrBrightYel), basic(sgrBrightGrn), c256(sgrViolet)}},
	}
	for _, c := range cases {
		ds := snapshotOf(c.results...)
		for p := range palettes {
			row := renderRow(wideLayout, ds, colsBoth, lossWindow, p, flashNone, 0, uni)
			if got := styleAt(t, row, c.cell); !c.want[p](got) {
				t.Errorf("%s / %s: RTT style %v", c.name, p.name(), got)
			}
		}
	}
}

func TestPaletteJitterRaisesThreshold(t *testing.T) {
	withANSI(t)
	// 在 10 與 70 之間交替：中位數 40、jitter 60 → 門檻 180ms，100ms 不算慢
	var results []float64
	for i := range 41 {
		results = append(results, 10+60*float64(i%2))
	}
	results = append(results, 100)
	ds := snapshotOf(results...)
	if base, _ := baseline(ds); base != 40 || ds.Jitter < 55 {
		t.Fatalf("precondition: base %v jitter %v", base, ds.Jitter)
	}
	row := renderRow(wideLayout, ds, colsBoth, lossWindow, palRelative, flashNone, 0, uni)
	if p := styleAt(t, row, "100"); !hasParams(p, sgrBrightGrn) {
		t.Errorf("jittery target at 100ms: style %v, want normal", p)
	}
	// 同樣的 100ms 在穩定的目標上就是慢
	row = renderRow(wideLayout, snapshotOf(steady(40, 40, 100)...), colsBoth, lossWindow, palRelative, flashNone, 0, uni)
	if p := styleAt(t, row, "100"); !hasParams(p, sgrBrightYel) {
		t.Errorf("steady target at 100ms: style %v, want slow", p)
	}
}

func TestPaletteHistoryBars(t *testing.T) {
	withANSI(t)
	// 最新在左：200（尖峰）、丟包、10…
	ds := snapshotOf(append(steady(10, 20, -1), 200)...)
	spike, normal := uni.bars[barLevel(200)], uni.bars[barLevel(10)]
	want := map[palette][2]colourCheck{ // 尖峰、平常
		palRelative:   {basic(sgrBrightYel), basic(sgrBrightGrn)},
		palClassic:    {basic(sgrBrightRed), basic(sgrBrightGrn)},
		palColorblind: {c256(sgrViolet), c256(sgrTeal)},
	}
	for p, w := range want {
		h := renderHistory(ds, 30, p.paintFor(ds), uni)
		if got := styleAt(t, h, spike); !w[0](got) {
			t.Errorf("%s: spike bar style %v", p.name(), got)
		}
		if got := styleAt(t, h, normal); !w[1](got) {
			t.Errorf("%s: normal bar style %v", p.name(), got)
		}
		// 丟包在任何配色下都是紅色 █
		if got := styleAt(t, h, uni.loss); !hasParams(got, sgrBrightRed) {
			t.Errorf("%s: loss bar style %v", p.name(), got)
		}
	}
}

func TestPaletteKeepsFailRed(t *testing.T) {
	withANSI(t)
	for p := range palettes {
		row := renderRow(wideLayout, snapshotOf(10, 10, -1), colsBoth, lossWindow, p, flashNone, 0, uni)
		assertWholeRow(t, row, sgrBrightRed, "1")
		if !strings.Contains(row, "FAIL") {
			t.Errorf("%s: FAIL missing: %q", p.name(), row)
		}
	}
}

func TestPaletteKeyCyclesWithoutReset(t *testing.T) {
	m := testModel(t, 120)
	before := m.cfg.Devices[0].Snapshot()
	for i := range 2 * len(monitor.Palettes) {
		want := monitor.Palettes[i%len(monitor.Palettes)]
		if m.pal.name() != want {
			t.Fatalf("press %d: palette %s, want %s", i, m.pal.name(), want)
		}
		if f := footerOf(m.View()); !strings.HasSuffix(f, sepDot+want+" ") {
			t.Errorf("footer should end with %q: %q", want, f)
		}
		m = press(m, "c")
	}
	if after := m.cfg.Devices[0].Snapshot(); after.Snt != before.Snt || after.History != before.History {
		t.Error("changing the palette must not reset statistics")
	}
	// 說明畫面開啟時 c 被忽略
	m.help = true
	if press(m, "c").pal != m.pal {
		t.Error("c should be ignored while help is open")
	}
}

func TestNewStartsFromConfigPalette(t *testing.T) {
	for _, name := range monitor.Palettes {
		cfg, err := monitor.LoadConfig([]byte("palette: " + name + "\ndevices:\n  - name: a\n    ip: \"192.0.2.1\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		m := New(cfg, "h", "v").(model)
		if m.pal.name() != name {
			t.Errorf("palette: %s → %s", name, m.pal.name())
		}
		next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 20})
		if f := footerOf(next.(model).View()); !strings.HasSuffix(f, " "+name+" ") {
			t.Errorf("footer = %q", f)
		}
	}
}

// colouredRunes 把含 SGR 的字串拆成可見字元與各自生效中的 SGR 參數（以分號串接；未上色為空字串）
func colouredRunes(s string) (text []rune, colour []string) {
	var cur []string
	seqs := sgrsOf(s)
	locs := sgrRe.FindAllStringIndex(s, -1)
	for i := 0; i < len(s); {
		if len(locs) > 0 && locs[0][0] == i {
			if q := seqs[0]; q.reset() {
				cur = nil
			} else {
				cur = append(cur, q.params...)
			}
			i = locs[0][1]
			locs, seqs = locs[1:], seqs[1:]
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		text = append(text, r)
		colour = append(colour, strings.Join(cur, ";"))
		i += size
	}
	return text, colour
}

// openings 計算非 reset 的 SGR 數，即輸出中上色的段數
func openings(s string) int {
	n := 0
	for _, q := range sgrsOf(s) {
		if !q.reset() {
			n++
		}
	}
	return n
}

func TestHistorySingleRunForSameColour(t *testing.T) {
	withANSI(t)
	ds := snapshotOf(steady(10, 39, 10)...)
	for p := range palettes {
		h := renderHistory(ds, 30, p.paintFor(ds), uni)
		if got := openings(h); got != 1 {
			t.Errorf("%s: %d SGR runs for 30 same-colour bars, want 1: %q", p.name(), got, h)
		}
		text, colour := colouredRunes(h)
		if want := strings.Repeat(uni.bars[barLevel(10)], 30); string(text) != want {
			t.Errorf("%s: text %q, want %q", p.name(), string(text), want)
		}
		if colour[0] == "" || slices.ContainsFunc(colour, func(c string) bool { return c != colour[0] }) {
			t.Errorf("%s: colours %v, want one colour throughout", p.name(), colour)
		}
	}
}

// TestHistoryRunsMatchPerBar：合併成段後，每個字元的顏色仍與逐柱上色完全相同，
// 顏色交界處開新的一段，丟包柱永遠是紅色
func TestHistoryRunsMatchPerBar(t *testing.T) {
	withANSI(t)
	// 最新在左：平常、尖峰、連續丟包、中等延遲、再回到平常
	var res []float64
	res = append(res, steady(10, 12, 10)...)
	res = append(res, 80, 80, 90, 10, 10, -1, -1, -1, 300, 300, 10, 200, -1, 10)
	ds := snapshotOf(res...)
	for p := range palettes {
		lp := p.paintFor(ds)
		var ref strings.Builder
		runs, prev := 0, ""
		for j := 1; j <= min(ds.HistCount, 40); j++ {
			h := ds.Recent(j)
			st, ch := downStyle, uni.loss
			if h.Success {
				st, ch = lp.style(h.RTT), uni.bars[barLevel(h.RTT)]
			}
			if key := st.Render(" "); key != prev {
				runs, prev = runs+1, key
			}
			ref.WriteString(st.Render(ch))
		}
		got := renderHistory(ds, 40, lp, uni)
		gotText, gotColour := colouredRunes(got)
		refText, refColour := colouredRunes(ref.String())
		if string(gotText) != string(refText) || !slices.Equal(gotColour, refColour) {
			t.Errorf("%s: runs differ from per-bar rendering\n got %q %v\nwant %q %v",
				p.name(), string(gotText), gotColour, string(refText), refColour)
		}
		if n := openings(got); n != runs || runs < 4 {
			t.Errorf("%s: %d SGR runs, want %d (>= 4 colour boundaries in the data)", p.name(), n, runs)
		}
		if lw := lipgloss.Width(got); lw != len(refText) {
			t.Errorf("%s: width %d, want %d", p.name(), lw, len(refText))
		}
		for i, r := range gotText {
			if string(r) == uni.loss && !strings.Contains(";"+gotColour[i]+";", ";"+sgrBrightRed+";") {
				t.Errorf("%s: loss bar %d colour %q, want red", p.name(), i, gotColour[i])
			}
		}
	}
}
