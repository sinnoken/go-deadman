package tui

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// withANSI makes lipgloss emit real ANSI color codes in tests (there is no TTY, so the default is Ascii with no color).
// It changes the global renderer, so tests using it must not call t.Parallel.
func withANSI(t *testing.T) {
	t.Helper()
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })
}

var sgrRe = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// sgr is one SGR sequence: pos is its position in the string, params the semicolon-separated parameters.
type sgr struct {
	pos    int
	params []string
}

func (s sgr) reset() bool {
	return len(s.params) == 0 || (len(s.params) == 1 && (s.params[0] == "0" || s.params[0] == ""))
}

func sgrsOf(s string) []sgr {
	var out []sgr
	for _, m := range sgrRe.FindAllStringSubmatchIndex(s, -1) {
		out = append(out, sgr{pos: m[0], params: strings.Split(s[m[2]:m[3]], ";")})
	}
	return out
}

// styleAt returns the SGR parameters in effect at the first occurrence of substr (nil if uncolored).
func styleAt(t *testing.T, s, substr string) []string {
	t.Helper()
	at := strings.Index(s, substr)
	if at < 0 {
		t.Fatalf("%q not found in %q", substr, s)
	}
	var cur []string
	for _, q := range sgrsOf(s) {
		if q.pos > at {
			break
		}
		if q.reset() {
			cur = nil
		} else {
			cur = append(cur, q.params...)
		}
	}
	return cur
}

// hasParams checks the SGR parameters include every item of want (any order).
func hasParams(params []string, want ...string) bool {
	for _, w := range want {
		if !slices.Contains(params, w) {
			return false
		}
	}
	return true
}

// has256 checks for a 256-color foreground set with 38;5;n.
func has256(params []string, n string) bool {
	for i := 0; i+2 < len(params); i++ {
		if params[i] == "38" && params[i+1] == "5" && params[i+2] == n {
			return true
		}
	}
	return false
}

const (
	sgrReverse   = "7"
	sgrBrightRed = "91" // lipgloss.Color("9")
	sgrBrightGrn = "92" // lipgloss.Color("10")
	sgrBrightYel = "93" // lipgloss.Color("11")
)

// snapshotOf writes probe results in order and returns the snapshot; name and address are fixed to make locating them in the row easy.
func snapshotOf(results ...float64) monitor.Snapshot {
	d := &monitor.Device{Name: "target", IP: "192.0.2.1"}
	for _, r := range results {
		d.UpdateStats(max(r, 0), r >= 0, true) // negative means loss
	}
	return d.Snapshot()
}

var wideLayout = computeLayout(120, colsBoth, lossW)

// assertWholeRow checks the whole row has one outer style: the leading SGR contains want, no inner SGR before the reset,
// and the reset comes before HISTORY (HISTORY's bars color themselves after the reset).
func assertWholeRow(t *testing.T, row string, want ...string) {
	t.Helper()
	seqs := sgrsOf(row)
	if len(seqs) < 2 {
		t.Fatalf("row is not styled: %q", row)
	}
	open, closing := seqs[0], seqs[1]
	if !hasParams(open.params, want...) {
		t.Errorf("row opens with SGR %v, want %v", open.params, want)
	}
	if !closing.reset() {
		t.Errorf("inner SGR %v inside a whole-row style: %q", closing.params, row)
	}
	body := row[open.pos:closing.pos]
	if !strings.Contains(body, "target") || !strings.Contains(body, "192.0.2.1") {
		t.Errorf("whole-row style does not cover the cells: %q", body)
	}
	if strings.ContainsAny(body, strings.Join(glyphs.bars[:], "")+glyphs.loss) {
		t.Errorf("whole-row style leaks into HISTORY: %q", body)
	}
}

func TestFlashRowStyles(t *testing.T) {
	withANSI(t)
	ds := snapshotOf(5, -1) // the latest probe failed
	down := renderRow(wideLayout, ds, colsBoth, lossWindow, palClassic, flashDown, 0)
	assertWholeRow(t, down, sgrReverse, sgrBrightRed)
	if !strings.Contains(down, "FAIL") {
		t.Errorf("flashDown row should still show FAIL: %q", down)
	}

	up := renderRow(wideLayout, snapshotOf(-1, 5), colsBoth, lossWindow, palClassic, flashUp, 0)
	assertWholeRow(t, up, sgrReverse, sgrBrightGrn)
}

func TestFailedRowSuppressesCellColours(t *testing.T) {
	withANSI(t)
	row := renderRow(wideLayout, snapshotOf(300, -1), colsBoth, lossWindow, palClassic, flashNone, 0)
	assertWholeRow(t, row, sgrBrightRed, "1")
	if hasParams(sgrsOf(row)[0].params, sgrReverse) {
		t.Error("a failed row that is not flashing must not be reversed")
	}
	// HISTORY after the reset is still colored per bar: loss is a red █
	if p := styleAt(t, row, glyphs.loss); !hasParams(p, sgrBrightRed) {
		t.Errorf("history loss bar style = %v", p)
	}
}

func TestLatencyColourBoundaries(t *testing.T) {
	withANSI(t)
	cases := []struct {
		rtt  float64
		cell string
		want string
	}{
		{10, "10.0", sgrBrightGrn},
		{49.9, "49.9", sgrBrightGrn},
		{50, "50.0", sgrBrightYel},
		{149, "149", sgrBrightYel},
		{150, "150", sgrBrightRed},
	}
	for _, c := range cases {
		row := renderRow(wideLayout, snapshotOf(c.rtt), colsBoth, lossWindow, palClassic, flashNone, 0)
		// the RTT column precedes AVG, so the first number is the RTT
		p := styleAt(t, row, c.cell)
		if !hasParams(p, c.want) || len(p) != 1 {
			t.Errorf("RTT %v: style %v, want only %s", c.rtt, p, c.want)
		}
		if seqs := sgrsOf(row); seqs[0].reset() || hasParams(seqs[0].params, sgrReverse) {
			t.Errorf("RTT %v: healthy row must not be wrapped: %q", c.rtt, row)
		}
	}
}

func TestLossCellColours(t *testing.T) {
	withANSI(t)
	// LOSS50 has fewer than WindowSize samples: gray even at 50% loss
	row := renderRow(wideLayout, snapshotOf(-1, 5), colsBoth, lossWindow, palClassic, flashNone, 0)
	if p := styleAt(t, row, "50%"); !has256(p, "245") {
		t.Errorf("LOSS50 with few samples: style %v, want 38;5;245", p)
	}

	// cumulative loss rate: 1% yellow, 5% red, 0 uncolored
	results := func(lost int) []float64 {
		r := make([]float64, 100)
		for i := range r {
			r[i] = 5
		}
		for i := range lost {
			r[i] = -1 // loss goes first, so the latest probe still succeeded
		}
		return r
	}
	for _, c := range []struct {
		lost int
		cell string
		want string
	}{
		{1, "1.0%", sgrBrightYel},
		{5, "5.0%", sgrBrightRed},
		{0, "0%", ""},
	} {
		row := renderRow(wideLayout, snapshotOf(results(c.lost)...), colsBoth, lossTotal, palClassic, flashNone, 0)
		p := styleAt(t, row, " "+c.cell)
		switch {
		case c.want == "" && p != nil:
			t.Errorf("loss %s: style %v, want none", c.cell, p)
		case c.want != "" && !hasParams(p, c.want):
			t.Errorf("loss %s: style %v, want %s", c.cell, p, c.want)
		}
	}

	// once LOSS50 has WindowSize entries it colors by loss rate: 1/50 = 2% yellow
	full := make([]float64, monitor.WindowSize)
	for i := range full {
		full[i] = 5
	}
	full[0] = -1
	row = renderRow(wideLayout, snapshotOf(full...), colsBoth, lossWindow, palClassic, flashNone, 0)
	if p := styleAt(t, row, "2.0%"); !hasParams(p, sgrBrightYel) || has256(p, "245") {
		t.Errorf("full LOSS50 at 2%%: style %v, want yellow", p)
	}
}

func TestViewFlashReachesScreen(t *testing.T) {
	withANSI(t)
	m := testModel(t, 120)
	now := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return now }
	m.trackStates(now) // d[1] latest failed, d[3] DNS failed: flashDown
	if m.flashFor(m.cfg.Devices[1], now) != flashDown {
		t.Fatal("d[1] should be flashing down")
	}
	var line string
	for l := range strings.SplitSeq(m.View(), "\n") {
		if strings.Contains(l, "168.95.1.1") {
			line = l
		}
	}
	if p := styleAt(t, line, "168.95.1.1"); !hasParams(p, sgrReverse, sgrBrightRed) {
		t.Errorf("flashing row in View: style %v, want reverse red", p)
	}

	// after the flash ends it is an ordinary down row: red text, not highlighted
	now = now.Add(2 * flashDur)
	for l := range strings.SplitSeq(m.View(), "\n") {
		if strings.Contains(l, "168.95.1.1") {
			line = l
		}
	}
	if p := styleAt(t, line, "168.95.1.1"); !hasParams(p, sgrBrightRed) || hasParams(p, sgrReverse) {
		t.Errorf("failed row after flash: style %v, want red without reverse", p)
	}
}
