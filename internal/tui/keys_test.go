package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

func TestNormalizeKey(t *testing.T) {
	for in, want := range map[string]string{
		"ｚ": "z", "ｑ": "q", "Ｐ": "P", "？": "?", "　": " ",
		"ㄈ": "z", "ㄩ": "m", "ㄤ": ";", "ㄅ": "1",
		// keys that would damage state stay unmapped (Eten and Hsu layouts differ): ㄆ q, ㄐ r, ㄣ p, ㄎ d
		"ㄆ": "ㄆ", "ㄐ": "ㄐ", "ㄣ": "ㄣ", "ㄎ": "ㄎ",
		"z": "z", "up": "up", "ctrl+c": "ctrl+c", "中": "中", "": "",
	} {
		if got := normalizeKey(in); got != want {
			t.Errorf("normalizeKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInputMethodKeysAct(t *testing.T) {
	m := testModel(t, 120)
	// full-width q quits
	for _, k := range []string{"ｑ"} {
		if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}); cmd == nil {
			t.Errorf("%q should quit", k)
		} else if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Errorf("%q should quit", k)
		}
	}
	// Zhuyin ㄈ (z's position) freezes the view
	if m2 := press(m, "ㄈ"); m2.frozen == nil {
		t.Error("ㄈ should act as z")
	}
	// Zhuyin ㄆ does not quit: on the Eten layout it sits on the p key
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("ㄆ")}); cmd != nil {
		if _, ok := cmd().(tea.QuitMsg); ok {
			t.Error("ㄆ must not quit")
		}
	}
}

func TestMouseToggle(t *testing.T) {
	m := testModel(t, 120)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")})
	m = next.(model)
	if !m.mouseOn || cmd == nil || cmd() != tea.EnableMouseCellMotion() {
		t.Fatalf("m should turn mouse capture on (off by default): on=%v", m.mouseOn)
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")})
	m = next.(model)
	if m.mouseOn || cmd == nil || cmd() != tea.DisableMouse() {
		t.Fatalf("m again should turn mouse capture off: on=%v", m.mouseOn)
	}
}

func TestFreezeKeepsDisplay(t *testing.T) {
	m := testModel(t, 120)
	m = press(m, "z")
	if m.frozen == nil || !strings.Contains(m.View(), "FROZEN (z)") {
		t.Fatalf("z should freeze and say so:\n%s", m.View())
	}
	before := m.View()

	// probing continues but the frozen view does not change
	d := m.cfg.Devices[0]
	for range 20 {
		d.UpdateStats(999, true, true)
	}
	if m.View() != before {
		t.Error("a frozen display must not change when new results arrive")
	}

	// r while frozen: stats clear and the view must reflect it
	m = pressTwice(m, "r")
	if s := m.frozen[d]; s.Snt != 0 {
		t.Errorf("r while frozen should show the reset: Snt=%d", s.Snt)
	}

	// changing packet size while frozen: like r, the view switches to the reset stats
	for range 5 {
		d.UpdateStats(999, true, true)
	}
	m = pressTwice(m, "p")
	if s := m.frozen[d]; s.Snt != 0 {
		t.Errorf("p while frozen should show the reset statistics: Snt=%d", s.Snt)
	}

	m = press(m, "z")
	if m.frozen != nil || strings.Contains(m.View(), "FROZEN") {
		t.Error("z again should resume the live display")
	}
}

func TestSortCycle(t *testing.T) {
	m := testModel(t, 160)
	seq := []string{"LOSS50▼", "LOSS50▲", "RTT▼", "RTT▲", "AVG▼", "AVG▲", "JIT▼", "JIT▲"}
	for _, want := range seq {
		m = press(m, "s")
		// the footer is ASCII only: it spells the header's mark as desc/asc
		footer := "Sort: " + strings.NewReplacer("▼", " desc", "▲", " asc").Replace(want)
		if v := m.View(); !strings.Contains(headerOf(v), want) || !strings.Contains(footerOf(v), footer) {
			t.Fatalf("after s: header/footer lack %q:\n%s", want, v)
		}
	}
	if m = press(m, "s"); m.sort != sortConfig || m.sortAsc {
		t.Fatalf("s after JIT▲ should return to config order: %v %v", m.sort, m.sortAsc)
	}
	// S walks the same cycle in reverse
	for i := len(seq) - 1; i >= 0; i-- {
		m = press(m, "S")
		if !strings.Contains(m.View(), seq[i]) {
			t.Fatalf("S should step back to %q", seq[i])
		}
	}
	if m = press(m, "S"); m.sort != sortConfig {
		t.Fatal("S before LOSS50▼ should return to config order")
	}
}

func TestSortAvgJitAndDirection(t *testing.T) {
	m := testModel(t, 160)
	d := m.cfg.Devices
	fast, slow, none := d[0], d[1], d[3] // d[3]: DNS failure, no RTT at all
	fast.ResetStats()
	slow.ResetStats()
	for _, rtt := range []float64{10, 12, 10, 12} {
		fast.UpdateStats(rtt, true, true)
	}
	for _, rtt := range []float64{100, 160, 100, 160} {
		slow.UpdateStats(rtt, true, true)
	}
	order := func(m model) []*monitor.Device {
		var out []*monitor.Device
		for _, r := range m.rows() {
			if r.d == fast || r.d == slow || r.d == none {
				out = append(out, r.d)
			}
		}
		return out
	}
	for _, mode := range []sortMode{sortAvg, sortJit} {
		m.sort, m.sortAsc = mode, false
		if got := order(m); len(got) != 3 || got[0] != none || got[1] != slow || got[2] != fast {
			t.Errorf("%v worst first: no-value target, then slow, then fast; got %v", mode, got)
		}
		m.sortAsc = true
		if got := order(m); len(got) != 3 || got[0] != fast || got[1] != slow || got[2] != none {
			t.Errorf("%v best first: fast, slow, then no-value target last; got %v", mode, got)
		}
	}
}

// headerOf returns the header line (after the status line), the only chrome line with a sort mark.
func headerOf(view string) string { return strings.Split(view, "\n")[1] }

func TestSortMarkOnHeader(t *testing.T) {
	m := testModel(t, 160)
	for _, want := range []string{"LOSS50▼", "LOSS50▲", "RTT▼", "RTT▲", "AVG▼", "AVG▲", "JIT▼", "JIT▲"} {
		m = press(m, "s")
		if h := headerOf(m.View()); !strings.Contains(h, want) {
			t.Fatalf("header %q lacks %q", h, want)
		}
	}
}

func TestReverseSortScrollsToTop(t *testing.T) {
	m := presetModel(t, 120, 12)
	m = press(m, "end")
	if m.offset == 0 {
		t.Fatal("setup: expected a scrolled list")
	}
	if m = press(m, "S"); m.offset != 0 || m.sort != sortJit || !m.sortAsc {
		t.Errorf("S from config order should go to JIT▲ at the top: offset=%d sort=%v asc=%v", m.offset, m.sort, m.sortAsc)
	}
}

func TestFrozenRowsDoNotFlash(t *testing.T) {
	m := testModel(t, 120)
	next, _ := m.Update(dataMsg{}) // the first results of d[1] and d[3] are failures, so flashing starts
	m = next.(model)
	d := m.cfg.Devices[1]
	if m.flashFor(d, m.clock()) == flashNone {
		t.Fatal("setup: expected an active flash")
	}
	m = press(m, "z")
	plain := m
	plain.flashes = nil // same frozen view, but no flashes
	if m.View() != plain.View() {
		t.Error("frozen rows must not flash")
	}
}

func TestFrozenIndicatorSurvivesNarrowWidths(t *testing.T) {
	for w := 20; w <= 200; w++ {
		v := press(statusModel(t, w), "z").View()
		if strings.Contains(statusOf(v), "with loss") && !strings.Contains(statusOf(v), "FROZEN") {
			t.Fatalf("width %d: FROZEN dropped before the counts", w)
		}
		if w >= 30 && !strings.Contains(statusOf(v), "FROZEN (z)") {
			t.Fatalf("width %d: FROZEN (z) missing: %q", w, statusOf(v))
		}
	}
}

func TestHelpListsFreezeMouseSort(t *testing.T) {
	h := strings.Join(helpLines(200), "\n")
	for _, k := range []string{"z ", "m ", "s / S", "Input method"} {
		if !strings.Contains(h, k) {
			t.Errorf("help lacks %q", k)
		}
	}
}

func TestViewFitsWidthFrozenAndAscending(t *testing.T) {
	for w := 20; w <= 200; w++ {
		m := press(testModel(t, w), "z")
		for range 9 { // walk the whole sort cycle, including each column's ▲
			m = press(m, "s")
			for i, line := range strings.Split(m.View(), "\n") {
				if lw := lipgloss.Width(line); lw > w {
					t.Fatalf("width %d sort %v asc %v: line %d is %d cells", w, m.sort, m.sortAsc, i, lw)
				}
			}
		}
	}
}

// when LOSS ties (0%), AVG decides the order, not the latest RTT, which jumps every second
func TestSortTieBreakers(t *testing.T) {
	steadySlow := monitor.Snapshot{Snt: 50, HasRTT: true, LastRTT: 5, AvgRTT: 80}
	steadyFast := monitor.Snapshot{Snt: 50, HasRTT: true, LastRTT: 90, AvgRTT: 10}
	if c := sortLoss.compare(steadySlow, steadyFast, lossWindow); c >= 0 {
		t.Errorf("LOSS tie: higher AVG should be worse even with a lower last RTT, got %d", c)
	}
	// when AVG ties, the row with loss is worse
	lossy := monitor.Snapshot{Snt: 2, Loss: 1, LossRate: 50, HasRTT: true, AvgRTT: 30}
	clean := monitor.Snapshot{Snt: 2, LossRate: 0, HasRTT: true, AvgRTT: 30}
	if c := sortAvg.compare(lossy, clean, lossTotal); c >= 0 {
		t.Errorf("AVG tie: the target with loss should be worse, got %d", c)
	}
	// when JIT ties, compare AVG
	a := monitor.Snapshot{HasRTT: true, HasJitter: true, Jitter: 2, AvgRTT: 50}
	b := monitor.Snapshot{HasRTT: true, HasJitter: true, Jitter: 2, AvgRTT: 20}
	if c := sortJit.compare(a, b, lossWindow); c >= 0 {
		t.Errorf("JIT tie: higher AVG should be worse, got %d", c)
	}
	// all equal gives 0, and the stable sort keeps config order
	if c := sortLoss.compare(clean, clean, lossWindow); c != 0 {
		t.Errorf("identical rows must compare equal, got %d", c)
	}
}
