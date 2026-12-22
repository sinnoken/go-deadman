package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// p/P: probe size; d: DF
// ---------------------------------------------------------

func TestNextSize(t *testing.T) {
	first, last := monitor.SizeSteps[0], monitor.SizeSteps[len(monitor.SizeSteps)-1]
	cases := []struct{ cur, dir, want int }{
		{56, 1, 128},
		{1400, 1, 1472},
		{last, 1, last}, // clamps at the ends, no wrap
		{first, -1, first},
		{1024, -1, 512},
		{300, 1, 512},  // off the SizeSteps ladder: next larger step
		{300, -1, 256}, // off the SizeSteps ladder: next smaller step
		{monitor.MinSize, 1, first},
		{monitor.MinSize, -1, monitor.MinSize},
		{monitor.MaxSize, 1, monitor.MaxSize},
		{monitor.MaxSize, -1, last},
	}
	for _, c := range cases {
		if got := nextSize(c.cur, c.dir); got != c.want {
			t.Errorf("nextSize(%d, %d) = %d, want %d", c.cur, c.dir, got, c.want)
		}
	}
}

func TestSizeKeysStepAndClamp(t *testing.T) {
	m := testModel(t, 120)
	steps := monitor.SizeSteps
	for i := 1; i < len(steps); i++ {
		m = pressTwice(m, "p")
		if got := m.cfg.Probe().Size; got != steps[i] {
			t.Fatalf("p #%d: size %d, want %d", i, got, steps[i])
		}
	}
	// p at the largest step: stays, no prompt, no stats reset (#21)
	d := m.cfg.Devices[0]
	d.UpdateStats(1, true, true)
	snt := d.Snapshot().Snt
	if m = press(m, "p"); m.confirm.key != "" {
		t.Errorf("p at the largest size should not ask for confirmation: %+v", m.confirm)
	}
	if m = pressTwice(m, "p"); m.cfg.Probe().Size != steps[len(steps)-1] || d.Snapshot().Snt != snt {
		t.Errorf("p at the largest size should stay there without a reset: size %d snt %d", m.cfg.Probe().Size, d.Snapshot().Snt)
	}
	for i := len(steps) - 2; i >= 0; i-- {
		m = pressTwice(m, "P")
		if got, want := m.cfg.Probe().Size, steps[i]; got != want {
			t.Fatalf("P: size %d, want %d", got, want)
		}
	}
	if m = pressTwice(m, "P"); m.cfg.Probe().Size != steps[0] || m.confirm.key != "" {
		t.Errorf("P at the smallest size should stay there: size %d", m.cfg.Probe().Size)
	}
	if m.cfg.Probe().DF {
		t.Error("p/P must not change DF")
	}

	// a size off the ladder, from the config or -size
	for key, want := range map[string]int{"p": 512, "P": 256} {
		m := testModel(t, 120, monitor.ProbeOptions{Size: 300, DF: true})
		m = pressTwice(m, key)
		if o := m.cfg.Probe(); o.Size != want || !o.DF {
			t.Errorf("%s from 300: %+v, want size %d with DF kept", key, o, want)
		}
	}
}

func TestDFKeyToggles(t *testing.T) {
	m := testModel(t, 120)
	footer := func(m model) string {
		v := m.View()
		return v[strings.LastIndex(v, "\n")+1:]
	}
	if f := footer(m); !strings.Contains(f, sepDot+"56B"+sepDot) {
		t.Fatalf("footer should show the size without DF: %q", f)
	}
	m = pressTwice(m, "d")
	if o := m.cfg.Probe(); !o.DF || o.Size != monitor.DefaultSize {
		t.Fatalf("d should turn DF on and keep the size: %+v", o)
	}
	if f := footer(m); !strings.Contains(f, sepDot+"56B DF"+sepDot) {
		t.Errorf("footer should show DF: %q", f)
	}
	m = pressTwice(m, "d")
	if m.cfg.Probe().DF {
		t.Fatal("second d should turn DF off")
	}
	if f := footer(m); strings.Contains(f, "B DF") || !strings.Contains(f, sepDot+"56B"+sepDot) {
		t.Errorf("footer should drop DF: %q", f)
	}
}

func TestProbeKeysResetStats(t *testing.T) {
	for _, key := range []string{"p", "P", "d"} {
		m := testModel(t, 120, monitor.ProbeOptions{Size: 128}) // P does nothing at the smallest step, so start at the second
		if key == "d" {
			// the first press only prompts; nothing is reset
			if pm := press(m, key); pm.cfg.Devices[0].Snapshot().Snt == 0 || pm.cfg.Probe().DF {
				t.Fatal("a single d must not change the probe or reset statistics")
			}
		}
		now := time.Unix(1_000_000, 0)
		m.now = func() time.Time { return now }
		d := m.cfg.Devices
		next, _ := m.Update(dataMsg{})
		m = next.(model)
		if m.flashFor(d[1], now) != flashDown {
			t.Fatalf("precondition: d[1] should be flashing: %+v", m.flashes)
		}

		m = pressTwice(m, key)
		for _, i := range []int{0, 1} {
			if ds := d[i].Snapshot(); ds.Snt != 0 || ds.HistCount != 0 || ds.HasRTT {
				t.Errorf("%s: d[%d] not reset: %+v", key, i, ds)
			}
		}
		if len(m.flashes) != 0 {
			t.Errorf("%s should end running flashes: %+v", key, m.flashes)
		}
		if v := m.View(); strings.Contains(v, "12346") || strings.Contains(v, "FAIL ") {
			t.Errorf("%s: view still shows old results:\n%s", key, v)
		}
		// up/down state is kept: a still-failing target does not flash again
		d[1].UpdateStats(0, false, false)
		next, _ = m.Update(dataMsg{})
		if fl := next.(model).flashes; len(fl) != 0 {
			t.Errorf("%s: unchanged states after the change should not flash: %+v", key, fl)
		}
	}
}

// A rejected change leaves the options, interval and flashes alone and shows the error
func TestRejectedProbeChangeShowsNotice(t *testing.T) {
	m := testModel(t, 120)
	m.flashes = map[*monitor.Device]flash{nil: {kind: flashDown}}
	probe, interval := m.cfg.Probe(), m.cfg.CurrentInterval()

	m.setProbe(monitor.ProbeOptions{Size: 1})
	if m.cfg.Probe() != probe || len(m.flashes) != 1 {
		t.Errorf("a rejected SetProbe changed state: %+v, flashes %d", m.cfg.Probe(), len(m.flashes))
	}
	if !strings.Contains(m.notice, "size 1 must be between") {
		t.Errorf("notice = %q, want the SetProbe error", m.notice)
	}

	m.setInterval(time.Nanosecond)
	if m.cfg.CurrentInterval() != interval {
		t.Errorf("a rejected SetInterval changed the interval to %s", m.cfg.CurrentInterval())
	}
	if !strings.Contains(m.notice, "below the minimum") {
		t.Errorf("notice = %q, want the SetInterval error", m.notice)
	}
}

func TestProbeLabel(t *testing.T) {
	cases := map[monitor.ProbeOptions]string{
		{Size: 56}:                        "56B",
		{Size: 1472, DF: true}:            "1472B DF",
		{Size: monitor.MaxSize, DF: true}: "65500B DF",
	}
	for o, want := range cases {
		if got := probeLabel(o); got != want {
			t.Errorf("probeLabel(%+v) = %q, want %q", o, got, want)
		}
	}
}

// ---------------------------------------------------------
// FRAG: an oversized probe with DF failed
// ---------------------------------------------------------

func TestFragCell(t *testing.T) {
	withANSI(t)
	ds := snapshotOf(5, -1)
	ds.FragNeeded = true
	row := renderRow(wideLayout, ds, colsBoth, lossWindow, palClassic, flashNone, 0)
	if !strings.Contains(row, "FRAG") || strings.Contains(row, "FAIL") {
		t.Errorf("DF failure should show FRAG instead of FAIL: %q", row)
	}
	// same failed-row style as FAIL
	assertWholeRow(t, row, sgrBrightRed, "1")

	down := renderRow(wideLayout, ds, colsBoth, lossWindow, palClassic, flashDown, 0)
	assertWholeRow(t, down, sgrReverse, sgrBrightRed)
	if !strings.Contains(down, "FRAG") {
		t.Errorf("flashing row should still show FRAG: %q", down)
	}

	// no FRAG when the latest probe succeeded (the mark only describes failures)
	ok := snapshotOf(5)
	ok.FragNeeded = true
	if row := renderRow(wideLayout, ok, colsBoth, lossWindow, palClassic, flashNone, 0); strings.Contains(row, "FRAG") {
		t.Errorf("successful probe must not show FRAG: %q", row)
	}
}

func TestFragInView(t *testing.T) {
	m := testModel(t, 120, monitor.ProbeOptions{Size: 1472, DF: true})
	m.cfg.Devices[1].RecordFragNeeded(false)
	v := m.View()
	if !strings.Contains(v, "FRAG") {
		t.Errorf("view should show FRAG for the DF failure:\n%s", v)
	}
	// a new probe result clears the mark
	m.cfg.Devices[1].UpdateStats(0, false, false)
	if v := m.View(); strings.Contains(v, "FRAG") {
		t.Errorf("a plain failure should show FAIL again:\n%s", v)
	}
}

// ---------------------------------------------------------
// i/I: probe interval
// ---------------------------------------------------------

func TestNextInterval(t *testing.T) {
	steps := monitor.IntervalSteps
	first, last := steps[0], steps[len(steps)-1]
	mid := (steps[1] + steps[2]) / 2 // off the ladder (e.g. 1.5s from a config)
	cases := []struct {
		cur  time.Duration
		dir  int
		want time.Duration
	}{
		{steps[1], 1, steps[2]},
		{steps[1], -1, steps[0]},
		{last, 1, last},     // clamps at the ends, no wrap
		{first, -1, first},  // clamps at the ends, no wrap
		{mid, 1, steps[2]},  // next longer step
		{mid, -1, steps[1]}, // next shorter step
		{first / 2, 1, first},
		{first / 2, -1, first / 2},
		{last * 2, 1, last * 2},
		{last * 2, -1, last},
	}
	for _, c := range cases {
		if got := nextInterval(c.cur, c.dir); got != c.want {
			t.Errorf("nextInterval(%v, %d) = %v, want %v", c.cur, c.dir, got, c.want)
		}
	}
}

func TestIntervalKeysStepAndClamp(t *testing.T) {
	m := testModel(t, 200)
	before := m.cfg.Devices[0].Snapshot()
	m.flashes = map[*monitor.Device]flash{m.cfg.Devices[0]: {}}
	steps := monitor.IntervalSteps
	// the config's 1s may be off the ladder: i first joins it, then steps up
	m = press(m, "i")
	start := slices.Index(steps, m.cfg.CurrentInterval())
	if start < 0 || m.cfg.CurrentInterval() != nextInterval(time.Second, 1) {
		t.Fatalf("i from 1s: %v", m.cfg.CurrentInterval())
	}
	for i := start + 1; i < len(steps); i++ {
		m = press(m, "i")
		if got := m.cfg.CurrentInterval(); got != steps[i] {
			t.Fatalf("i to step %d: interval %v, want %v", i, got, steps[i])
		}
		// testModel results are not native, so the footer adds the fallback jitter
		if f := footerOf(m.View()); !strings.Contains(f, " "+steps[i].String()+" +/-10%"+sepDot) {
			t.Fatalf("i to step %d: footer should show %v: %q", i, steps[i], f)
		}
	}
	// i at the longest interval: stays (#21)
	if m = press(m, "i"); m.cfg.CurrentInterval() != steps[len(steps)-1] {
		t.Errorf("i at the longest interval should stay there: %v", m.cfg.CurrentInterval())
	}
	for i := len(steps) - 2; i >= 0; i-- {
		m = press(m, "I")
		if got := m.cfg.CurrentInterval(); got != steps[i] {
			t.Fatalf("I: interval %v, want %v", got, steps[i])
		}
	}
	// I at the shortest interval: stays, no jump to the longest
	if m = press(m, "I"); m.cfg.CurrentInterval() != steps[0] {
		t.Errorf("I at the shortest interval should stay there: %v", m.cfg.CurrentInterval())
	}
	after := m.cfg.Devices[0].Snapshot()
	if after.Snt != before.Snt || after.History != before.History {
		t.Error("i/I must not reset statistics")
	}
	if len(m.flashes) != 1 {
		t.Error("i/I must not end flashes")
	}
	if m.cfg.Probe() != (monitor.ProbeOptions{Size: monitor.DefaultSize}) {
		t.Errorf("i/I must not change the probe: %+v", m.cfg.Probe())
	}

	// ignored while the help screen is open
	m.help = true
	if press(m, "i").cfg.CurrentInterval() != m.cfg.CurrentInterval() {
		t.Error("i should be ignored while help is open")
	}
}
