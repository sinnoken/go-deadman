package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// ---------------------------------------------------------
// Keys that clear stats (r, p/P, d): the first press only prompts in the footer; pressing the same key again within confirmWindow takes effect (issue #21).
// ---------------------------------------------------------

// confirmWindow is the deadline for the second press; a tick is scheduled only while confirming, never a permanent redraw timer.
const confirmWindow = 2 * time.Second

// destructiveKeys clear stats and need two presses. Zhuyin keys deliberately do not map to these or q (see keys.go).
var destructiveKeys = []string{"r", "p", "P", "d"}

// confirmState is the key awaiting a second press; an empty key means nothing is pending.
type confirmState struct {
	key    string
	prompt string // prompt shown in the footer
	until  time.Time
	seq    int // matches the scheduled confirmEndMsg; a stale tick must not clear state set by a later key
}

// confirmEndMsg fires when the window expires, clearing the unconfirmed prompt and redrawing.
type confirmEndMsg struct{ seq int }

// guard handles stats-clearing keys: armed is the confirmation pending before this press (handleKey already cancelled it).
// The same key pressed again in time acts; if there is nothing to change (e.g. p already at the largest step), do nothing and show no prompt.
func (m model) guard(key string, armed confirmState) (tea.Model, tea.Cmd) {
	prompt, apply := m.destructive(key)
	if apply == nil {
		return m, nil
	}
	now := m.clock()
	if armed.key == key && now.Before(armed.until) {
		apply(&m)
		return m, nil
	}
	m.confirmSeq++
	seq := m.confirmSeq
	m.confirm = confirmState{key: key, prompt: prompt, until: now.Add(confirmWindow), seq: seq}
	return m, tea.Tick(confirmWindow, func(time.Time) tea.Msg { return confirmEndMsg{seq: seq} })
}

// destructive returns the key's confirm prompt and the action to run once confirmed; apply is nil when there is nothing to change.
func (m model) destructive(key string) (prompt string, apply func(*model)) {
	switch key {
	case "r":
		return "Press r again to reset all statistics", func(mm *model) {
			mm.resetStats()
			if mm.frozen != nil {
				mm.frozen = freeze(mm.cfg.Devices) // reset while frozen: the view must also show the cleared stats
			}
		}
	case "p", "P":
		// p goes up, P goes down, stopping at both ends
		o := m.cfg.Probe()
		dir := 1
		if key == "P" {
			dir = -1
		}
		size := nextSize(o.Size, dir)
		if size == o.Size {
			return "", nil
		}
		o.Size = size
		return fmt.Sprintf("Press %s again for %dB (resets statistics)", key, size), func(mm *model) { mm.setProbe(o) }
	case "d":
		o := m.cfg.Probe()
		o.DF = !o.DF
		state := "off"
		if o.DF {
			state = "on"
		}
		return "Press d again to turn DF " + state + " (resets statistics)", func(mm *model) { mm.setProbe(o) }
	}
	return "", nil
}

// endConfirm handles confirmEndMsg: clears only the wait that scheduled this tick.
func (m *model) endConfirm(msg confirmEndMsg) {
	if m.confirm.key != "" && m.confirm.seq == msg.seq {
		m.confirm = confirmState{}
	}
}
