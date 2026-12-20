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
	// c cycles in monitor.Palettes order; the zero value is the default palette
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
		results []float64 // negative means loss
		want    float64
		ok      bool
	}{
		{nil, 0, false},
		{[]float64{-1, -1}, 0, false},
		{[]float64{30, 10, 20}, 20, true},
		{[]float64{40, 10, -1, 30, 20}, 25, true}, // an even count averages the middle two; loss is not counted
		{[]float64{5, 5, 5, 500}, 5, true},        // an occasional spike does not affect the median
	}
	for _, c := range cases {
		got, ok := baseline(snapshotOf(c.results...))
		if got != c.want || ok != c.ok {
			t.Errorf("baseline(%v) = %v, %v; want %v, %v", c.results, got, ok, c.want, c.ok)
		}
	}
	// only History counts (at most HistSize entries): values long gone do not matter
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
		{15, 10, 0, false},  // exactly 1.5x does not count
		{16, 10, 0, false},  // over 1.5x but only 6ms more (< 10ms)
		{20, 10, 0, false},  // 10ms more does not count; it must be greater
		{20.1, 10, 0, true}, // 1.5x or more and more than 10ms over
		{151, 100, 0, true},
		{140, 100, 0, false},    // 40ms more but under 1.5x
		{155, 100, 20, false},   // jitter 20 gives a 60ms threshold
		{161, 100, 20, true},    // 61ms more
		{40, 10, 2, true},       // 3 x jitter = 6 < 10, so 10ms applies
		{0.5, 0.1, 0.01, false}, // small wobble on a low-latency target: big ratio, small absolute amount
	}
	for _, c := range cases {
		if got := isSlow(c.rtt, c.base, c.jitter); got != c.want {
			t.Errorf("isSlow(%v, %v, %v) = %v, want %v", c.rtt, c.base, c.jitter, got, c.want)
		}
	}
}

// steady returns n results of rtt followed by last (the newest is last).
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

// colourCheck checks whether an SGR parameter is a palette's color.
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
		want    [palettes]colourCheck // relative, classic, colorblind
	}{
		// steady 10ms: everything is "normal"
		{"steady low", steady(10, 20, 10), "10.0", [palettes]colourCheck{basic(sgrBrightGrn), basic(sgrBrightGrn), c256(sgrTeal)}},
		// steady 300ms: classic is red by absolute value, relative treats it as this target's normal
		{"steady high", steady(300, 20, 300), "300", [palettes]colourCheck{basic(sgrBrightGrn), basic(sgrBrightRed), c256(sgrTeal)}},
		// usually 10ms, suddenly 200ms: relative yellow, colorblind violet, none red
		{"spike", steady(10, 20, 200), "200", [palettes]colourCheck{basic(sgrBrightYel), basic(sgrBrightRed), c256(sgrViolet)}},
		// usually 10ms, now 40ms: classic is still green
		{"mild spike", steady(10, 20, 40), "40.0", [palettes]colourCheck{basic(sgrBrightYel), basic(sgrBrightGrn), c256(sgrViolet)}},
	}
	for _, c := range cases {
		ds := snapshotOf(c.results...)
		for p := range palettes {
			row := renderRow(wideLayout, ds, colsBoth, lossWindow, p, flashNone, 0)
			if got := styleAt(t, row, c.cell); !c.want[p](got) {
				t.Errorf("%s / %s: RTT style %v", c.name, p.name(), got)
			}
		}
	}
}

func TestPaletteJitterRaisesThreshold(t *testing.T) {
	withANSI(t)
	// alternating 10 and 70: median 40, jitter 60 gives a 180ms threshold, so 100ms is not slow
	var results []float64
	for i := range 41 {
		results = append(results, 10+60*float64(i%2))
	}
	results = append(results, 100)
	ds := snapshotOf(results...)
	if base, _ := baseline(ds); base != 40 || ds.Jitter < 55 {
		t.Fatalf("precondition: base %v jitter %v", base, ds.Jitter)
	}
	row := renderRow(wideLayout, ds, colsBoth, lossWindow, palRelative, flashNone, 0)
	if p := styleAt(t, row, "100"); !hasParams(p, sgrBrightGrn) {
		t.Errorf("jittery target at 100ms: style %v, want normal", p)
	}
	// the same 100ms is slow on a steady target
	row = renderRow(wideLayout, snapshotOf(steady(40, 40, 100)...), colsBoth, lossWindow, palRelative, flashNone, 0)
	if p := styleAt(t, row, "100"); !hasParams(p, sgrBrightYel) {
		t.Errorf("steady target at 100ms: style %v, want slow", p)
	}
}

func TestPaletteHistoryBars(t *testing.T) {
	withANSI(t)
	// newest on the left: 200 (spike), loss, 10, ...
	ds := snapshotOf(append(steady(10, 20, -1), 200)...)
	spike, normal := glyphs.bars[barLevel(200)], glyphs.bars[barLevel(10)]
	want := map[palette][2]colourCheck{ // spike, usual
		palRelative:   {basic(sgrBrightYel), basic(sgrBrightGrn)},
		palClassic:    {basic(sgrBrightRed), basic(sgrBrightGrn)},
		palColorblind: {c256(sgrViolet), c256(sgrTeal)},
	}
	for p, w := range want {
		h := renderHistory(ds, 30, p.paintFor(ds))
		if got := styleAt(t, h, spike); !w[0](got) {
			t.Errorf("%s: spike bar style %v", p.name(), got)
		}
		if got := styleAt(t, h, normal); !w[1](got) {
			t.Errorf("%s: normal bar style %v", p.name(), got)
		}
		// loss is red █ in every palette
		if got := styleAt(t, h, glyphs.loss); !hasParams(got, sgrBrightRed) {
			t.Errorf("%s: loss bar style %v", p.name(), got)
		}
	}
}

func TestPaletteKeepsFailRed(t *testing.T) {
	withANSI(t)
	for p := range palettes {
		row := renderRow(wideLayout, snapshotOf(10, 10, -1), colsBoth, lossWindow, p, flashNone, 0)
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
	// c is ignored while help is open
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

// colouredRunes splits an SGR string into visible characters and the SGR parameters in effect for each (joined by semicolons; empty if uncolored).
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

// openings counts non-reset SGR sequences, i.e. colored runs in the output.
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
		h := renderHistory(ds, 30, p.paintFor(ds))
		if got := openings(h); got != 1 {
			t.Errorf("%s: %d SGR runs for 30 same-colour bars, want 1: %q", p.name(), got, h)
		}
		text, colour := colouredRunes(h)
		if want := strings.Repeat(glyphs.bars[barLevel(10)], 30); string(text) != want {
			t.Errorf("%s: text %q, want %q", p.name(), string(text), want)
		}
		if colour[0] == "" || slices.ContainsFunc(colour, func(c string) bool { return c != colour[0] }) {
			t.Errorf("%s: colours %v, want one colour throughout", p.name(), colour)
		}
	}
}

// TestHistoryRunsMatchPerBar: after merging into runs each character's color still equals per-bar coloring;
// a new run starts at color boundaries and loss bars are always red.
func TestHistoryRunsMatchPerBar(t *testing.T) {
	withANSI(t)
	// newest on the left: usual, spike, consecutive loss, medium latency, back to usual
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
			st, ch := downStyle, glyphs.loss
			if h.Success {
				st, ch = lp.style(h.RTT), glyphs.bars[barLevel(h.RTT)]
			}
			if key := st.Render(" "); key != prev {
				runs, prev = runs+1, key
			}
			ref.WriteString(st.Render(ch))
		}
		got := renderHistory(ds, 40, lp)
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
			if string(r) == glyphs.loss && !strings.Contains(";"+gotColour[i]+";", ";"+sgrBrightRed+";") {
				t.Errorf("%s: loss bar %d colour %q, want red", p.name(), i, gotColour[i])
			}
		}
	}
}
