package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

func TestScreen(t *testing.T) {
	m := testModel(t, 80)
	if m.screen() != screenRows {
		t.Fatalf("default screen = %d", m.screen())
	}
	if h := press(m, "?"); h.screen() != screenHelp {
		t.Errorf("? screen = %d", h.screen())
	}
	if z := press(m, "z"); z.screen() != screenRows {
		t.Errorf("frozen is not a screen: got %d", z.screen())
	}
	m.menu.open = true
	m.help = true // not reachable by keys; the menu still wins
	if m.screen() != screenMenu {
		t.Errorf("menu screen = %d", m.screen())
	}
}

// TestViewMatchesLegacy checks that View is byte-identical to the renderer before the screen refactor (#36)
// in every mode forEachModeView builds. legacyView is a frozen copy of that renderer; delete both once the
// screen code has to change output on purpose.
func TestViewMatchesLegacy(t *testing.T) {
	forEachModeView(t, func(m model, what string) {
		if got, want := m.View(), m.legacyView(); got != want {
			t.Fatalf("%s (width %d): View differs from the pre-#36 renderer\ngot:\n%s\nwant:\n%s", what, m.width, got, want)
		}
	})
}

func (m model) legacyView() string {
	if m.height == 0 || m.width == 0 {
		return " Loading..."
	}
	if m.menu.open {
		if w, h, ok := m.menuBox(); ok {
			return m.legacyOverlay(w, h)
		}
		// too small for a box: the list goes full screen, replacing the data rows
		return m.legacyDashboard(true)
	}
	return m.legacyDashboard(false)
}

// legacyDashboard is dashboard before #36; with menuList true the preset list replaces the data rows.
func (m model) legacyDashboard(menuList bool) string {
	l := computeLayout(m.width, m.cols, m.loss.width())
	var s strings.Builder

	rows := m.rows()
	probe := probeMode(m.cfg.Devices)
	s.WriteString(m.statusLine(rows, probe) + "\n")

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
	switch {
	case menuList:
		header = strings.Repeat(" ", indW) + "PRESETS"
	case m.help:
		header = strings.Repeat(" ", indW) + "KEYS"
	}
	s.WriteString(headerStyle.Render(truncWidth(header, m.width)) + "\n")
	s.WriteString(dimStyle.Render(strings.Repeat(glyphs.hRule, m.width)) + "\n")

	now := m.clock()
	off := m.clampOffset(m.offset)
	end := min(off+m.visibleRows(), len(rows))
	rowsInfo := ""
	switch {
	case menuList:
		lines, info := m.menuLines(m.width, m.visibleRows())
		for _, line := range lines {
			s.WriteString(line + "\n")
		}
		rowsInfo = info
	case m.help:
		lines := helpLines(m.width)
		hOff := m.clampHelp(m.helpOff)
		hEnd := min(hOff+m.visibleRows(), len(lines))
		for _, line := range lines[hOff:hEnd] {
			s.WriteString(line + "\n")
		}
		if hOff > 0 || hEnd < len(lines) {
			rowsInfo = fmt.Sprintf("Lines %d-%d/%d", hOff+1, hEnd, len(lines))
		}
	default:
		for _, r := range rows[off:end] {
			if r.d.IsSeparator() {
				s.WriteString(separatorLine(r.d.SeparatorLabel(), m.width) + "\n")
				continue
			}
			fl := m.flashFor(r.d, now)
			if m.frozen != nil {
				fl = flashNone // a frozen view does not flash: a flash means a live state change
			}
			s.WriteString(renderRow(l, r.ds, m.cols, m.loss, m.pal, fl, m.spinFrame) + "\n")
		}
	}

	if !m.help && !m.menu.open && (off > 0 || end < len(rows)) {
		rowsInfo = fmt.Sprintf("Rows %d-%d/%d", off+1, end, len(rows))
	}
	s.WriteString("\n" + m.legacyFooter(probe, rowsInfo))
	return s.String()
}

// legacyOverlay is menuOverlay before #36.
func (m model) legacyOverlay(w, h int) string {
	lines := strings.Split(m.legacyDashboard(false), "\n")
	if pad := m.height - len(lines); pad > 0 {
		lines = slices.Insert(lines, len(lines)-1, make([]string, pad)...)
	}
	for i, l := range lines {
		if l != "" {
			lines[i] = fadedStyle.Render(ansi.Strip(l))
		}
	}
	return strings.Join(overlay(lines, m.boxLines(w, h), (m.width-w)/2, (m.height-h)/2), "\n")
}

// legacyFooter is footer before #36.
func (m model) legacyFooter(probe, rowsInfo string) string {
	left := footerKeys
	hint := menuHint
	keySt, alert := dimStyle, false
	switch {
	case m.menu.open:
		left, hint = " "+glyphs.up+glyphs.down+": select  Enter: switch  Esc: close", ""
	case m.help:
		left, hint = " ?/Esc: close help", ""
		if rowsInfo != "" {
			hint = "  " + glyphs.up + glyphs.down + ": scroll"
		}
	case m.confirm.key != "":
		left, hint = " "+m.confirm.prompt, ""
		keySt, alert = warnStyle.Bold(true), true
	case m.menu.list == nil:
		hint = ""
	}

	// The configured jitter applies only to the fallback send interval; hidden for native to avoid confusion with the JIT column.
	interval := intervalLabel(m.cfg)
	if interval != "" && probe != "native" && probe != "-" {
		interval += fmt.Sprintf(" %s%.f%%", glyphs.plusMinus, m.cfg.Jitter*100)
	}
	// Scroll position and packet settings matter most: changing the latter resets stats, so the current size must be visible even when narrow.
	items := []footerItem{
		{rowsInfo, 0, false},
		{hint, 2, true},
		{"", 3, false},
		{interval, 5, false},
		{probeLabel(m.cfg.Probe()), 1, false},
		{fmt.Sprintf("window %d", monitor.WindowSize), 7, false},
		{"ms", 6, false},
		{m.pal.name(), 4, false},
	}
	if m.sort != sortConfig {
		items[2].text = "Sort: " + m.sort.label(m.loss) + m.sortMarkFor()
	}
	items = slices.DeleteFunc(items, func(it footerItem) bool { return it.text == "" })

	keys, right := footerText(left, items)
	for len(items) > 0 && lipgloss.Width(right) > m.width-lipgloss.Width(keys)-minGapW-edgeW {
		worst := 0
		for i, it := range items {
			if it.prio > items[worst].prio {
				worst = i
			}
		}
		items = slices.Delete(items, worst, worst+1)
		keys, right = footerText(left, items)
	}
	if right == "" {
		return keySt.Render(truncWidth(keys, m.width))
	}
	gap := m.width - lipgloss.Width(keys) - lipgloss.Width(right) - edgeW
	rest := strings.Repeat(" ", gap) + right + " "
	if alert {
		return keySt.Render(keys) + dimStyle.Render(rest)
	}
	return dimStyle.Render(keys + rest)
}
