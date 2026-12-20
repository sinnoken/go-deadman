package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Spinner shown while waiting for the first result
// ---------------------------------------------------------

// spinInterval is the spinner frame interval (10 fps).
// A tick is scheduled only while some target awaits its first result; otherwise redraw stays on demand.
const spinInterval = 100 * time.Millisecond

// spinFrames are ASCII, since the default Windows console font lacks some glyphs (e.g. braille).
var spinFrames = []string{"|", "/", "-", `\`}

// spinMsg advances one frame.
type spinMsg struct{}

func spinTick() tea.Cmd {
	return tea.Tick(spinInterval, func(time.Time) tea.Msg { return spinMsg{} })
}

// pending means the target is resolving or awaiting its first result; DNS-failed rows stay static.
func pending(ds monitor.Snapshot) bool {
	return ds.Loading && ds.Snt == 0 && !ds.DNSFail
}

func anyPending(devices []*monitor.Device) bool {
	for _, d := range devices {
		if !d.IsSeparator() && pending(d.Snapshot()) {
			return true
		}
	}
	return false
}

// startSpinner starts the animation when a target is waiting and none is scheduled; no animation while frozen.
func (m *model) startSpinner() tea.Cmd {
	if m.spinning || m.frozen != nil || !anyPending(m.cfg.Devices) {
		return nil
	}
	m.spinning = true
	return spinTick()
}

// advanceSpinner handles spinMsg: advance and schedule the next frame while targets still wait, otherwise stop.
// It also stops while frozen (the view stays on the current frame); startSpinner restarts it on unfreeze.
func (m *model) advanceSpinner() tea.Cmd {
	if m.frozen != nil || !anyPending(m.cfg.Devices) {
		m.spinning = false
		return nil
	}
	m.spinFrame = (m.spinFrame + 1) % len(spinFrames)
	return spinTick()
}

// rowIndicator is the row's leading marker: spinner while awaiting the first result, "> " for other probing (each fallback send).
func rowIndicator(ds monitor.Snapshot, frame int) string {
	switch {
	case pending(ds):
		return arrowStyle.Render(spinFrames[frame%len(spinFrames)]) + " "
	case ds.Loading:
		return arrowStyle.Render("> ")
	default:
		return strings.Repeat(" ", indW)
	}
}
