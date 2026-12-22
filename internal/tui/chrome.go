package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"golang.org/x/text/width"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Screen chrome: top status line, group titles on separator rows, footer
// ---------------------------------------------------------

const (
	appName = "go-deadman"
	// Separator between status and footer items. ASCII "|" on purpose: "·" has ambiguous East Asian
	// width and renders 2 cells wide on some Windows/CJK terminals, misaligning columns.
	sepDot  = " | "
	minGapW = 2 // minimum gap between the left and right areas
	edgeW   = 1 // trailing space on the right area, mirroring the left area's leading space
)

// The status line and footer span the full width and must have no ambiguous-width runes: a glyph the
// terminal draws 2 cells wide while lipgloss counts 1 wraps the line, the last line scrolls the screen,
// and stale rows remain (issue #83). Their fixed texts are ASCII; body text (help rows, HISTORY, rules,
// the menu box, header sort marks) keeps its glyphs.

// stripAmbiguous replaces control characters and East Asian Ambiguous runes with '?', for outside text shown in
// the chrome (hostname, version, notice). Wide runes (CJK, kana) stay: lipgloss measures them as 2 cells, like terminals.
func stripAmbiguous(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || width.LookupRune(r).Kind() == width.EastAsianAmbiguous {
			return '?'
		}
		return r
	}, s)
}

// statusLine is the top line: program name, version, host and probe path on the left; target,
// lossy and down counts on the right. When narrow, right items are dropped front to back (down count last);
// if nothing fits, only the left side is shown, truncated. The title always wins.
func (m model) statusLine(rows []row, probe string) string {
	info := []string{appName}
	for _, v := range []string{m.version, m.hostname, probe} {
		if v != "" {
			info = append(info, stripAmbiguous(v))
		}
	}
	left := " " + info[0]
	if len(info) > 1 {
		left += " " + strings.Join(info[1:], sepDot)
	}

	targets, lossy, down := 0, 0, 0
	for _, r := range rows {
		if r.d.IsSeparator() {
			continue
		}
		targets++
		switch {
		case isDown(r.ds):
			down++
		case r.ds.WindowLossRate() > 0:
			lossy++
		}
	}
	lossSt, downSt := dimStyle, m.pal.normalStyle()
	if lossy > 0 {
		lossSt = warnStyle
	}
	if down > 0 {
		downSt = downStyle.Bold(true)
	}
	right := []styledText{
		{fmt.Sprintf("%d targets", targets), dimStyle},
		{fmt.Sprintf("%d with loss", lossy), lossSt},
		{fmt.Sprintf("%d down", down), downSt},
	}
	// The hint and frozen marker are never dropped with the other items (see keep below); hint first, FROZEN last.
	keep := 0
	if m.notice != "" {
		right = append(right, styledText{stripAmbiguous(m.notice), warnStyle})
		keep++
	}
	// FROZEN goes last and is dropped last, so a stale view is never mistaken for live.
	if m.frozen != nil {
		right = append(right, styledText{"FROZEN (z)", warnStyle.Bold(true)})
		keep++
	}
	avail := m.width - lipgloss.Width(left) - minGapW - edgeW
	for len(right) > keep && joinedWidth(right) > avail {
		right = right[1:]
	}
	// If hint plus FROZEN still do not fit, drop the hint first and keep the frozen marker.
	if m.notice != "" && m.frozen != nil && joinedWidth(right) > avail {
		right = right[1:]
	}
	// If even that does not fit, truncate the left side (keeping the name); omit them only when the name plus them cannot fit.
	if len(right) > 0 && joinedWidth(right) > avail {
		room := m.width - joinedWidth(right) - minGapW - edgeW
		if room >= lipgloss.Width(" "+appName) {
			left = truncWidth(left, room)
		} else {
			right = nil
		}
	}

	left = truncWidth(left, m.width)
	// The program name uses the title style, the rest is gray; a cut inside the name stays title-styled.
	n := min(len(left), len(" "+appName))
	out := titleStyle.Render(left[:n]) + dimStyle.Render(left[n:])
	if len(right) == 0 {
		return out
	}
	gap := m.width - lipgloss.Width(left) - joinedWidth(right) - edgeW
	return out + strings.Repeat(" ", gap) + joinStyled(right) + " "
}

// styledText is plain text plus its style; width is measured on the plain text, then colored.
type styledText struct {
	text  string
	style lipgloss.Style
}

func joinedWidth(items []styledText) int {
	w := 0
	for i, it := range items {
		if i > 0 {
			w += lipgloss.Width(sepDot)
		}
		w += lipgloss.Width(it.text)
	}
	return w
}

func joinStyled(items []styledText) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = it.style.Render(it.text)
	}
	return strings.Join(parts, dimStyle.Render(sepDot))
}

// separatorLine draws a separator row: "--- Name" becomes a group title "── Name ───…";
// an unnamed "---" stays a gray dashed line.
func separatorLine(label string, width int) string {
	head := strings.Repeat(" ", indW) + strings.Repeat(glyphs.hRule, 2) + " "
	headW := lipgloss.Width(head)
	// leave at least one space after the name and a run of rules
	if label = truncWidth(label, width-headW-2); label == "" {
		return dimStyle.Render(truncWidth(strings.Repeat(" ", indW)+strings.Repeat("-", max(width-indW, 0)), width))
	}
	tail := " " + strings.Repeat(glyphs.hRule, width-headW-lipgloss.Width(label)-1)
	return dimStyle.Render(head) + labelStyle.Render(label) + dimStyle.Render(tail)
}

// footerItem is one footer entry; lower prio matters more and higher prio is dropped first when narrow; display order is unchanged.
// key items trail the left-area key hints and are droppable; the rest go in the right area.
type footerItem struct {
	text string
	prio int
	key  bool
}

// footer has two areas: key hints on the left (from bindings; the menu, help and confirm screens write their own), right-aligned current settings, scroll and sort state on the right.
// When narrow, less important right items go first and key hints are truncated last; the full key list is on the help screen.
// While a confirmation is pending (r, p/P, d pressed once), the left side shows a prominent confirm prompt.
func (m model) footer(probe, rowsInfo string) string {
	left := footerKeys
	hint := menuHint
	keySt, alert := dimStyle, false
	switch scr := m.screen(); {
	case scr == screenMenu:
		left, hint = " Up/Dn: select  Enter: switch  Esc: close", ""
	case scr == screenHelp:
		left, hint = " ?/Esc: close help", ""
		if rowsInfo != "" {
			hint = "  Up/Dn: scroll"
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
		interval += fmt.Sprintf(" +/-%.f%%", m.cfg.Jitter*100)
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
		dir := "desc" // worst first, the header's sortDesc mark
		if m.sortAsc {
			dir = "asc"
		}
		items[2].text = "Sort: " + m.sort.label(m.loss) + " " + dir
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

// footerText returns the left area (key hints plus key items) and the right area (other items joined by sepDot).
func footerText(left string, items []footerItem) (string, string) {
	keys := []string{left}
	var parts []string
	for _, it := range items {
		if it.key {
			keys = append(keys, it.text)
		} else {
			parts = append(parts, it.text)
		}
	}
	return strings.Join(keys, ""), strings.Join(parts, sepDot)
}
