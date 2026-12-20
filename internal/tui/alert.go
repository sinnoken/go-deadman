package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Status-change alerts: row flash and terminal tab title
// ---------------------------------------------------------

// flashDur is how long a row stays highlighted after a target changes state.
// A tick is scheduled only while a flash is active; otherwise redraw stays on demand.
const flashDur = time.Second

type flashKind int

const (
	flashNone flashKind = iota
	flashDown           // went down (including a failed first result)
	flashUp             // recovered from down
)

type flash struct {
	kind  flashKind
	until time.Time
}

// flashEndMsg fires at the earliest flash expiry to clear expired flashes and redraw.
type flashEndMsg struct{}

const appTitle = "go-deadman"

// isDown matches renderRow's down-row test: DNS failure or the last probe failed.
func isDown(ds monitor.Snapshot) bool {
	return ds.DNSFail || (ds.Snt > 0 && !ds.LastOK)
}

func (m model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// trackStates compares each target's previous state, starts a flash on change, and updates the tab title when the down count changes.
// A target with no result has no state; a failed first result flashes, a successful one does not.
func (m *model) trackStates(now time.Time) tea.Cmd {
	if m.state == nil {
		m.state = map[*monitor.Device]bool{}
		m.flashes = map[*monitor.Device]flash{}
	}
	down, flashed := 0, false
	for _, d := range m.cfg.Devices {
		if d.IsSeparator() {
			continue
		}
		ds := d.Snapshot()
		if !ds.DNSFail && ds.Snt == 0 {
			// No result yet (e.g. just reset with r): keep the last known state in the title count so it does not briefly drop to zero.
			if m.state[d] {
				down++
			}
			continue
		}
		cur := isDown(ds)
		if cur {
			down++
		}
		prev, seen := m.state[d]
		m.state[d] = cur
		if (!seen && cur) || (seen && prev != cur) {
			kind := flashUp
			if cur {
				kind = flashDown
			}
			m.flashes[d] = flash{kind: kind, until: now.Add(flashDur)}
			flashed = true
		}
	}

	var cmds []tea.Cmd
	if flashed {
		cmds = append(cmds, tea.Tick(flashDur, func(time.Time) tea.Msg { return flashEndMsg{} }))
	}
	title := appTitle
	if down > 0 {
		title = fmt.Sprintf("%s %s %d down", appTitle, glyphs.dash, down)
	}
	if title != m.title {
		m.title = title
		cmds = append(cmds, tea.SetWindowTitle(title))
	}
	return tea.Batch(cmds...)
}

// expireFlashes drops expired flashes and, if any remain, schedules a tick for the earliest expiry.
func (m *model) expireFlashes(now time.Time) tea.Cmd {
	var next time.Duration
	for d, f := range m.flashes {
		left := f.until.Sub(now)
		if left <= 0 {
			delete(m.flashes, d)
			continue
		}
		if next == 0 || left < next {
			next = left
		}
	}
	if next == 0 {
		return nil
	}
	return tea.Tick(next, func(time.Time) tea.Msg { return flashEndMsg{} })
}

// flashFor returns the target's current flash state.
func (m model) flashFor(d *monitor.Device, now time.Time) flashKind {
	if f, ok := m.flashes[d]; ok && now.Before(f.until) {
		return f.kind
	}
	return flashNone
}
