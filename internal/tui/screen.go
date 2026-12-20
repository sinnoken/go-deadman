package tui

import (
	"fmt"
	"strings"
)

// ---------------------------------------------------------
// Screens: one body at a time between the column rule and the footer (issue #36).
// ---------------------------------------------------------

// screen is what fills the body. m.screen() is the single place that ranks the modes (menu over help over rows);
// keys, the mouse, View, the header, the scroll info and the footer all switch on it.
// The frozen view (z) is not a screen: it only swaps the data rows' source (see snapshot) and adds a status item,
// so it stays under the menu and is still there after help closes.
type screen int

const (
	screenRows screen = iota // data rows, live or frozen
	screenHelp               // key list opened by ?
	screenMenu               // preset menu opened by o
)

// screen returns the active screen.
func (m model) screen() screen {
	switch {
	case m.menu.open:
		return screenMenu
	case m.help:
		return screenHelp
	}
	return screenRows
}

// body is one screen's content: the unstyled header text, the lines below the rule and the footer scroll info.
type body struct {
	header string
	lines  []string
	info   string
}

// frame draws the status line, header, rule, body lines, a blank line and the footer.
func (m model) frame(rows []row, b body) string {
	var s strings.Builder
	probe := probeMode(m.cfg.Devices)
	s.WriteString(m.statusLine(rows, probe) + "\n")
	s.WriteString(headerStyle.Render(truncWidth(b.header, m.width)) + "\n")
	s.WriteString(dimStyle.Render(strings.Repeat(glyphs.hRule, m.width)) + "\n")
	for _, line := range b.lines {
		s.WriteString(line + "\n")
	}
	s.WriteString("\n" + m.footer(probe, b.info))
	return s.String()
}

// rowsBody is the data rows screen: column header with the sort mark, the visible page of rows and "Rows a-b/n" when scrolled.
func (m model) rowsBody(rows []row) body {
	l := computeLayout(m.width, m.cols, m.loss.width())
	lossLabel, rttLabel, avgLabel, jitLabel := m.loss.label(), "RTT", "AVG", "JIT"
	switch mark := m.sortMarkFor(); m.sort {
	case sortLoss:
		lossLabel += mark
	case sortRTT:
		rttLabel += mark
	case sortAvg:
		avgLabel += mark
	case sortJit:
		jitLabel += mark
	}
	header := strings.Repeat(" ", indW) + l.render(rowCells{
		name: m.cols.label(), addr: "ADDRESS", loss: lossLabel,
		rtt: rttLabel, avg: avgLabel, jit: jitLabel,
	})
	if l.hist > 0 {
		header += strings.Repeat(" ", histGapW) + "HISTORY"
	}

	now := m.clock()
	off := m.clampOffset(m.offset)
	end := min(off+m.visibleRows(), len(rows))
	page := rows[off:end]
	lines := make([]string, 0, len(page))
	for _, r := range page {
		if r.d.IsSeparator() {
			lines = append(lines, separatorLine(r.d.SeparatorLabel(), m.width))
			continue
		}
		fl := m.flashFor(r.d, now)
		if m.frozen != nil {
			fl = flashNone // a frozen view does not flash: a flash means a live state change
		}
		lines = append(lines, renderRow(l, r.ds, m.cols, m.loss, m.pal, fl, m.spinFrame))
	}
	b := body{header: header, lines: lines}
	if off > 0 || end < len(rows) {
		b.info = fmt.Sprintf("Rows %d-%d/%d", off+1, end, len(rows))
	}
	return b
}

// helpBody is the help screen: the visible page of key lines and "Lines a-b/n" when it scrolls.
func (m model) helpBody() body {
	lines := helpLines(m.width)
	off := m.clampHelp(m.helpOff)
	end := min(off+m.visibleRows(), len(lines))
	b := body{header: strings.Repeat(" ", indW) + "KEYS", lines: lines[off:end]}
	if off > 0 || end < len(lines) {
		b.info = fmt.Sprintf("Lines %d-%d/%d", off+1, end, len(lines))
	}
	return b
}

// menuBody is the full-screen preset list, used when the terminal is too small for the menu box.
func (m model) menuBody() body {
	lines, info := m.menuLines(m.width, m.visibleRows())
	return body{header: strings.Repeat(" ", indW) + "PRESETS", lines: lines, info: info}
}

// underMenu is the rows screen drawn beneath the menu box; it has no scroll info since the footer belongs to the menu.
func (m model) underMenu(rows []row) string {
	b := m.rowsBody(rows)
	b.info = ""
	return m.frame(rows, b)
}
