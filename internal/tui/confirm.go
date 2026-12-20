package tui

import (
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// ---------------------------------------------------------
// Destructive bindings (r, p/P, d; see bindings.go) clear stats: the first press only prompts in the footer; pressing the same key again within confirmWindow takes effect (issue #21).
// ---------------------------------------------------------

// confirmWindow is the deadline for the second press; a tick is scheduled only while confirming, never a permanent redraw timer.
const confirmWindow = 2 * time.Second

// confirmState is the key awaiting a second press; an empty key means nothing is pending.
type confirmState struct {
	key    string
	prompt string // prompt shown in the footer
	until  time.Time
	seq    int // matches the scheduled confirmEndMsg; a stale tick must not clear state set by a later key
}

// confirmEndMsg fires when the window expires, clearing the unconfirmed prompt and redrawing.
type confirmEndMsg struct{ seq int }

// guard handles a destructive binding: armed is the confirmation pending before this press (handleKey already cancelled it).
// The same key pressed again in time acts; if there is nothing to change (e.g. p already at the largest step), do nothing and show no prompt.
func (m model) guard(b binding, key string, armed confirmState) (tea.Model, tea.Cmd) {
	prompt, apply := b.confirm(m, key)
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

// endConfirm handles confirmEndMsg: clears only the wait that scheduled this tick.
func (m *model) endConfirm(msg confirmEndMsg) {
	if m.confirm.key != "" && m.confirm.seq == msg.seq {
		m.confirm = confirmState{}
	}
}
