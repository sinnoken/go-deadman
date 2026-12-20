package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// ---------------------------------------------------------
// Key bindings: one table drives dispatch (handleKey), scrolling (scrollTo), the help rows and the footer hints (issue #35).
// ---------------------------------------------------------

// binding is one help row and the keys it handles. Exactly one of run, confirm and scroll is set for a bound row;
// rows without keys (mouse wheel, input method) only document behaviour handled elsewhere.
type binding struct {
	keys   []string // normalized key strings (see normalizeKey) that trigger it
	help   string   // key column of the help row
	desc   string   // description column of the help row
	footer string   // footer hint label shown as "<first key>: <footer>"; "" keeps it out of the footer
	global bool     // handled on every screen, before the menu and help (quit); Zhuyin must never map here
	// run acts on the dashboard; key tells paired keys (s/S, i/I) apart.
	run func(m *model, key string) tea.Cmd
	// confirm marks a destructive binding: it clears stats and needs a second press (confirm.go); Zhuyin must never map here.
	// It returns the footer prompt and the action to apply once confirmed; apply is nil when there is nothing to change.
	confirm func(m model, key string) (prompt string, apply func(*model))
	// scroll returns the position after the key, before range correction (page is lines per page, last is End's target).
	// Data rows, help and the preset menu cursor share these keys.
	scroll func(key string, off, page, last int) int
}

// destructive reports whether the binding clears stats and so needs a second press.
func (b binding) destructive() bool { return b.confirm != nil }

// bindings is in help order; the footer hints follow the same order.
var bindings = []binding{
	{keys: []string{"?"}, help: "? / Esc", desc: "Show / close this help; the scroll keys below scroll it, other keys are ignored here", footer: "help",
		run: func(m *model, _ string) tea.Cmd {
			// closing (? or Esc while help is open) is handled in handleKey
			m.help, m.helpOff = true, 0
			return nil
		}},
	{keys: []string{"q", "ctrl+c"}, help: "q / Ctrl+C", desc: "Quit", footer: "quit", global: true,
		run: func(*model, string) tea.Cmd { return tea.Quit }},
	{keys: []string{"tab"}, help: "Tab", desc: "Cycle name columns: HOSTNAME+ADDRESS, HOSTNAME, ADDRESS",
		run: func(m *model, _ string) tea.Cmd {
			m.cols = (m.cols + 1) % colModes
			return nil
		}},
	{keys: []string{"l"}, help: "l", desc: "Cycle loss column: LOSS50, LOSS, LOST/SNT",
		run: func(m *model, _ string) tea.Cmd {
			m.loss = (m.loss + 1) % lossModes
			return nil
		}},
	{keys: []string{"s", "S"}, help: "s / S", footer: "sort",
		desc: fmt.Sprintf("Next / previous sort: none, LOSS %[1]s%[2]s, RTT %[1]s%[2]s, AVG %[1]s%[2]s, JIT %[1]s%[2]s (%[1]s worst first, %[2]s best first)", glyphs.sortDesc, glyphs.sortAsc),
		run: func(m *model, key string) tea.Cmd {
			// the sort reorders the whole list; go back to the top to see the worst targets
			m.sort, m.sortAsc = nextSort(m.sort, m.sortAsc, keyDir(key, "S"))
			m.offset = 0
			return nil
		}},
	{keys: []string{"r"}, help: "r", desc: "Reset statistics of all targets; press twice within 2 s (the footer asks first)",
		confirm: func(model, string) (string, func(*model)) {
			return "Press r again to reset all statistics", func(mm *model) {
				mm.resetStats()
				if mm.frozen != nil {
					mm.frozen = freeze(mm.cfg.Devices) // reset while frozen: the view must also show the cleared stats
				}
			}
		}},
	{keys: []string{"p", "P"}, help: "p / P", desc: "Next / previous probe size, stopping at the ends; press twice (resets statistics)", footer: "size",
		confirm: func(m model, key string) (string, func(*model)) {
			// p goes up, P goes down, stopping at both ends
			o := m.cfg.Probe()
			size := nextSize(o.Size, keyDir(key, "P"))
			if size == o.Size {
				return "", nil
			}
			o.Size = size
			return fmt.Sprintf("Press %s again for %dB (resets statistics)", key, size), func(mm *model) { mm.setProbe(o) }
		}},
	{keys: []string{"d"}, help: "d", desc: "Don't fragment (IPv4): oversized probes fail as FRAG; press twice (resets statistics)", footer: "DF",
		confirm: func(m model, _ string) (string, func(*model)) {
			o := m.cfg.Probe()
			o.DF = !o.DF
			state := "off"
			if o.DF {
				state = "on"
			}
			return "Press d again to turn DF " + state + " (resets statistics)", func(mm *model) { mm.setProbe(o) }
		}},
	{keys: []string{"i", "I"}, help: "i / I", desc: "Next / previous probe interval, stopping at the ends (keeps statistics)",
		run: func(m *model, key string) tea.Cmd {
			// i goes longer, I goes shorter, stopping at both ends; stats are not reset
			m.setInterval(nextInterval(m.cfg.CurrentInterval(), keyDir(key, "I")))
			return nil
		}},
	{keys: []string{"c"}, help: "c", desc: "Cycle latency colors: relative, classic, colorblind", footer: "colors",
		run: func(m *model, _ string) tea.Cmd {
			// only changes coloring; stats are not reset
			m.pal = (m.pal + 1) % palettes
			return nil
		}},
	{keys: []string{"z"}, help: "z", desc: "Freeze / resume the display (probing continues); handy for copying or screenshots",
		run: func(m *model, _ string) tea.Cmd {
			// while frozen the spinner tick chain stops at the next spinMsg; on unfreeze restart it if targets still wait
			if m.frozen == nil {
				m.frozen = freeze(m.cfg.Devices)
				return nil
			}
			m.frozen = nil
			return m.startSpinner()
		}},
	{keys: []string{"m"}, help: "m", desc: "Mouse capture on / off (off by default so text can be selected); on lets the wheel scroll",
		run: func(m *model, _ string) tea.Cmd {
			// Mouse is not captured by default: selecting and copying text matters more than the wheel. When on, the wheel scrolls but selecting by drag needs a modifier key.
			m.mouseOn = !m.mouseOn
			if m.mouseOn {
				return tea.EnableMouseCellMotion
			}
			return tea.DisableMouse
		}},
	// o's hint is the footer's menuHint, shown only when the preset menu is available; the menu's own keys are in menuKey.
	{keys: []string{"o"}, help: "o", desc: "Switch preset: " + glyphs.up + glyphs.down + " select, Enter switch (statistics restart), Esc close", footer: "presets",
		run: func(m *model, _ string) tea.Cmd {
			m.openMenu()
			return nil
		}},
	{keys: []string{"up", "k", "down", "j"}, help: glyphs.up + " " + glyphs.down + " / k j", desc: "Scroll one row",
		scroll: func(key string, off, _, _ int) int {
			if key == "up" || key == "k" {
				return off - 1
			}
			return off + 1
		}},
	{keys: []string{"pgup", "b", "pgdown", "f", " "}, help: "PgUp PgDn / b f Space", desc: "Scroll one page",
		scroll: func(key string, off, page, _ int) int {
			if key == "pgup" || key == "b" {
				return off - page
			}
			return off + page
		}},
	{keys: []string{"home", "g", "end", "G"}, help: "Home End / g G", desc: "Jump to top / bottom",
		scroll: func(key string, _, _, last int) int {
			if key == "home" || key == "g" {
				return 0
			}
			return last
		}},
	{help: "Mouse wheel", desc: "Scroll 3 rows (after m turns mouse capture on)"},
	{help: "Input method", desc: "Full-width and Zhuyin keys work; while it is composing, keys do not reach the app (switch to English)"},
}

// keyDir is -1 for the backward key of a pair (S, I, P) and 1 otherwise.
func keyDir(key, back string) int {
	if key == back {
		return -1
	}
	return 1
}

// lookupBinding returns the binding that handles key; ok is false for an unbound key.
func lookupBinding(key string) (binding, bool) {
	for _, b := range bindings {
		for _, k := range b.keys {
			if k == key {
				return b, true
			}
		}
	}
	return binding{}, false
}

// scrollTo returns the position after a scroll key, before range correction (page is the lines per page, last is End's target);
// ok is false for a non-scroll key. Data rows, help and the preset menu cursor share the same keys.
func scrollTo(key string, off, page, last int) (int, bool) {
	if b, ok := lookupBinding(key); ok && b.scroll != nil {
		return b.scroll(key, off, page, last), true
	}
	return off, false
}

// footerHints builds the footer key hints from the bindings: keys is the left area, menu is o's hint
// (added only when the preset menu is available).
func footerHints() (keys, menu string) {
	var b strings.Builder
	for _, bd := range bindings {
		if bd.footer == "" {
			continue
		}
		hint := "  " + bd.keys[0] + ": " + bd.footer
		if bd.keys[0] == "o" {
			menu = hint
			continue
		}
		b.WriteString(hint)
	}
	return " " + strings.TrimPrefix(b.String(), "  "), menu
}

// footerKeys is the footer's default left area; menuHint follows it when the preset menu is available.
// menuHint outranks the settings other than packet size, so it survives longer.
var footerKeys, menuHint = footerHints()
