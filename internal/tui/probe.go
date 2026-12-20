package tui

import (
	"cmp"
	"strconv"
	"time"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Probe settings: p/P change size, d toggles DF (both need two presses, see confirm.go), i/I change the interval.
// ---------------------------------------------------------

// nextSize returns the nearest step in monitor.SizeSteps larger (dir > 0) or smaller (dir < 0) than cur;
// at the end in that direction it returns cur (no wraparound, issue #21).
// If cur is not in SizeSteps (e.g. -size 300) it likewise takes the next larger/smaller step, with no prior alignment.
func nextSize(cur, dir int) int {
	return nextStep(monitor.SizeSteps, cur, dir)
}

// nextInterval is like nextSize but over monitor.IntervalSteps (i/I);
// if the config's interval is off the ladder (e.g. 1.5s) it takes the next longer/shorter step.
func nextInterval(cur time.Duration, dir int) time.Duration {
	return nextStep(monitor.IntervalSteps, cur, dir)
}

// nextStep returns the nearest step in ascending steps larger (dir > 0) or smaller (dir < 0) than cur;
// with no further step in that direction it returns cur: repeated I stops at the shortest interval and never jumps to 5 minutes.
func nextStep[T cmp.Ordered](steps []T, cur T, dir int) T {
	if dir > 0 {
		for _, s := range steps {
			if s > cur {
				return s
			}
		}
		return cur
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i] < cur {
			return steps[i]
		}
	}
	return cur
}

// setProbe applies new probe options. SetProbe resets every target's statistics, so,
// like r, it ends running flashes and keeps up/down states (see endFlashes).
// A rejected change leaves the screen as is and shows the error as the notice.
func (m *model) setProbe(o monitor.ProbeOptions) {
	if err := m.cfg.SetProbe(o); err != nil {
		m.notice = err.Error()
		return
	}
	m.endFlashes()
	if m.frozen != nil {
		m.frozen = freeze(m.cfg.Devices) // like r: statistics were reset, so refreeze under the new options
	}
}

// probeLabel is the footer's packet setting, e.g. "56B" or "1472B DF".
func probeLabel(o monitor.ProbeOptions) string {
	s := strconv.Itoa(o.Size) + "B"
	if o.DF {
		s += " DF"
	}
	return s
}

// setInterval applies a new probe interval. It keeps statistics and flashes, since the
// interval does not change measured RTT or loss. A rejected change shows the error as the notice.
func (m *model) setInterval(d time.Duration) {
	if err := m.cfg.SetInterval(d); err != nil {
		m.notice = err.Error()
	}
}

// intervalLabel is the footer's probe interval, e.g. "1s" or "200ms"
func intervalLabel(cfg monitor.Config) string {
	return cfg.CurrentInterval().String()
}
