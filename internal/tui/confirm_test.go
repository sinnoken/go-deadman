package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// r, p/P, d: two presses to clear stats (issue #21)
// ---------------------------------------------------------

// confirmModel is a testModel with packet size at the second step (P also has a next step) and a fixed clock.
func confirmModel(t *testing.T, now *time.Time) model {
	t.Helper()
	m := testModel(t, 160, monitor.ProbeOptions{Size: 128})
	m.now = func() time.Time { return *now }
	return m
}

func TestDestructiveKeysNeedTwoPresses(t *testing.T) {
	cases := []struct {
		key, prompt string
		applied     func(monitor.ProbeOptions) bool
	}{
		{"r", "Press r again to reset all statistics", func(o monitor.ProbeOptions) bool { return o == monitor.ProbeOptions{Size: 128} }},
		{"p", "Press p again for 256B (resets statistics)", func(o monitor.ProbeOptions) bool { return o.Size == 256 }},
		{"P", "Press P again for 56B (resets statistics)", func(o monitor.ProbeOptions) bool { return o.Size == 56 }},
		{"d", "Press d again to turn DF on (resets statistics)", func(o monitor.ProbeOptions) bool { return o.DF }},
	}
	for _, c := range cases {
		now := time.Unix(1_000_000, 0)
		m := confirmModel(t, &now)
		d := m.cfg.Devices[0]
		snt := d.Snapshot().Snt

		next, cmd := m.Update(runes(c.key))
		m = next.(model)
		if d.Snapshot().Snt != snt || m.cfg.Probe() != (monitor.ProbeOptions{Size: 128}) {
			t.Fatalf("%s: a single press must not change anything", c.key)
		}
		if m.confirm.key != c.key || cmd == nil {
			t.Fatalf("%s: a single press should wait for confirmation and schedule its expiry: %+v", c.key, m.confirm)
		}
		if f := footerOf(m.View()); !strings.HasPrefix(f, " "+c.prompt) {
			t.Errorf("%s: footer should ask for confirmation: %q", c.key, f)
		}

		now = now.Add(confirmWindow - time.Millisecond)
		m = press(m, c.key)
		if d.Snapshot().Snt != 0 || !c.applied(m.cfg.Probe()) {
			t.Errorf("%s: the second press should apply: snt %d probe %+v", c.key, d.Snapshot().Snt, m.cfg.Probe())
		}
		if m.confirm.key != "" || strings.Contains(footerOf(m.View()), "again") {
			t.Errorf("%s: the prompt should be gone after confirming", c.key)
		}
	}
}

func TestConfirmExpiresAndCancels(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := confirmModel(t, &now)
	d := m.cfg.Devices[0]
	snt := d.Snapshot().Snt

	// a second press after the window only prompts again
	m = press(m, "r")
	first := m.confirm.seq
	now = now.Add(confirmWindow)
	if m = press(m, "r"); d.Snapshot().Snt != snt || m.confirm.key != "r" || m.confirm.seq == first {
		t.Fatalf("a late second press should only ask again: snt %d confirm %+v", d.Snapshot().Snt, m.confirm)
	}

	// a stale tick does not clear the new wait; the matching tick clears the prompt
	next, cmd := m.Update(confirmEndMsg{seq: first})
	if m = next.(model); m.confirm.key != "r" || cmd != nil {
		t.Error("a stale expiry must not clear the new prompt")
	}
	next, _ = m.Update(confirmEndMsg{seq: m.confirm.seq})
	if m = next.(model); m.confirm.key != "" || strings.Contains(footerOf(m.View()), "again") {
		t.Error("the expiry should clear the prompt")
	}
	if m = press(m, "r"); d.Snapshot().Snt != snt {
		t.Error("r after the prompt expired should only ask again")
	}

	// any other key (Esc, scroll, another destructive key) cancels the wait
	for _, other := range []string{"c", "esc", "j", "p", "?"} {
		m := press(confirmModel(t, &now), "r")
		d := m.cfg.Devices[0]
		snt := d.Snapshot().Snt
		if other == "esc" {
			next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
			m = next.(model)
		} else {
			m = press(m, other)
		}
		if m.help {
			m = press(m, "?")
		}
		if m = press(m, "r"); d.Snapshot().Snt != snt || m.confirm.key != "r" {
			t.Errorf("%q should cancel the pending r", other)
		}
	}

	// unaffected while the menu or help is open: keys are ignored there
	m = press(confirmModel(t, &now), "?")
	if m = press(m, "r"); m.confirm.key != "" {
		t.Error("r in help should not ask for confirmation")
	}
}

func TestConfirmFooterFits(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	for width := 20; width <= 200; width++ {
		for _, key := range destructiveKeys {
			m := confirmModel(t, &now)
			m.width = width
			m = press(m, key)
			f := footerOf(m.View())
			if w := lipgloss.Width(f); w > width {
				t.Fatalf("width %d %s: footer is %d cells: %q", width, key, w, f)
			}
			if !strings.HasPrefix(f, " Press") {
				t.Fatalf("width %d %s: prompt should come first: %q", width, key, f)
			}
		}
	}
	// the footer prompt uses a prominent style
	withANSI(t)
	m := press(confirmModel(t, &now), "d")
	if f := footerOf(m.View()); !strings.HasPrefix(f, warnStyle.Bold(true).Render(" Press d again to turn DF on (resets statistics)")) {
		t.Errorf("prompt should be highlighted: %q", f)
	}
}

// Zhuyin keys (other layouts place them differently) must not map to quit or stats-clearing keys.
func TestZhuyinNeverMapsToDestructiveKeys(t *testing.T) {
	for _, k := range []string{"r", "p", "P", "d"} {
		if !slices.Contains(destructiveKeys, k) {
			t.Errorf("%s should be a destructive key", k)
		}
	}
	for z, k := range zhuyinKeys {
		if k == 'q' || slices.Contains(destructiveKeys, string(k)) {
			t.Errorf("Zhuyin %q maps to %q", z, k)
		}
	}
}
