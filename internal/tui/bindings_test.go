package tui

import (
	"slices"
	"testing"

	"golang.org/x/text/width"
)

// boundKeys returns the keys of every binding matching keep.
func boundKeys(keep func(binding) bool) []string {
	var keys []string
	for _, b := range bindings {
		if keep(b) {
			keys = append(keys, b.keys...)
		}
	}
	return keys
}

// Every bound key has one binding, one handler and a help row; info rows have no keys and no handler.
func TestBindingsTable(t *testing.T) {
	seen := map[string]string{}
	for _, b := range bindings {
		if b.help == "" || b.desc == "" {
			t.Errorf("binding %q lacks a help row: %+v", b.keys, b)
		}
		handlers := 0
		for _, set := range []bool{b.run != nil, b.confirm != nil, b.scroll != nil} {
			if set {
				handlers++
			}
		}
		if len(b.keys) == 0 {
			if handlers != 0 || b.footer != "" || b.global {
				t.Errorf("info row %q should have no handler", b.help)
			}
			continue
		}
		if handlers != 1 {
			t.Errorf("binding %q has %d handlers, want 1", b.keys, handlers)
		}
		if b.global && b.run == nil {
			t.Errorf("global binding %q needs run", b.keys)
		}
		for _, k := range b.keys {
			if prev, dup := seen[k]; dup {
				t.Errorf("key %q bound by both %q and %q", k, prev, b.help)
			}
			seen[k] = b.help
			if got, ok := lookupBinding(k); !ok || got.help != b.help {
				t.Errorf("lookupBinding(%q) = %q, %v", k, got.help, ok)
			}
		}
	}
	if _, ok := lookupBinding("x"); ok {
		t.Error("x should be unbound")
	}
	if _, ok := scrollTo("x", 5, 10, 20); ok {
		t.Error("x should not scroll")
	}
}

// Zhuyin keys (other layouts place them differently) must not map to quit or stats-clearing keys.
func TestZhuyinNeverMapsToDestructiveKeys(t *testing.T) {
	destructive := boundKeys(binding.destructive)
	for _, k := range []string{"r", "p", "P", "d"} {
		if !slices.Contains(destructive, k) {
			t.Errorf("%s should be a destructive key", k)
		}
	}
	global := boundKeys(func(b binding) bool { return b.global })
	if !slices.Equal(global, []string{"q", "ctrl+c"}) {
		t.Errorf("global keys = %q", global)
	}
	for z, k := range zhuyinKeys {
		if slices.Contains(destructive, string(k)) || slices.Contains(global, string(k)) {
			t.Errorf("Zhuyin %q maps to %q", z, k)
		}
	}
}

// The help rows and footer hints generated from the table match the hand-written ones they replaced (issue #35).
func TestBindingsHelpAndFooterUnchanged(t *testing.T) {
	sortHelp := "Next / previous sort: none, then LOSS, RTT, AVG, JIT, each worst first (desc) and best first (asc)"
	want := [][2]string{
		{"? / Esc", "Show / close this help; the scroll keys below scroll it, other keys are ignored here"},
		{"q / Ctrl+C", "Quit"},
		{"Tab", "Cycle name columns: HOSTNAME+ADDRESS, HOSTNAME, ADDRESS"},
		{"l", "Cycle loss column: LOSS50, LOSS, LOST/SNT"},
		{"s / S", sortHelp},
		{"r", "Reset statistics of all targets; press twice within 2 s (the footer asks first)"},
		{"p / P", "Next / previous probe size, stopping at the ends; press twice (resets statistics)"},
		{"d", "Don't fragment (IPv4): oversized probes fail as FRAG; press twice (resets statistics)"},
		{"i / I", "Next / previous probe interval, stopping at the ends (keeps statistics)"},
		{"c", "Cycle latency colors: relative, classic, colorblind"},
		{"z", "Freeze / resume the display (probing continues); handy for copying or screenshots"},
		{"m", "Mouse capture on / off (off by default so text can be selected); on lets the wheel scroll"},
		{"o", "Switch preset: Up/Dn select, Enter switch (statistics restart), Esc close"},
		{glyphs.up + " " + glyphs.down + " / k j", "Scroll one row"},
		{"PgUp PgDn / b f Space", "Scroll one page"},
		{"Home End / g G", "Jump to top / bottom"},
		{"Mouse wheel", "Scroll 3 rows (after m turns mouse capture on)"},
		{"Input method", "Full-width and Zhuyin keys work; while it is composing, keys do not reach the app (switch to English)"},
	}
	if got := helpKeys(); !slices.Equal(got, want) {
		t.Errorf("help rows changed:\n got %q\nwant %q", got, want)
	}
	if footerKeys != " ?: help  q: quit  s: sort  p: size  d: DF  c: colors" || menuHint != "  o: presets" {
		t.Errorf("footer hints changed: %q %q", footerKeys, menuHint)
	}
}

// scrollTo keeps the old per-key positions.
func TestScrollToKeys(t *testing.T) {
	for key, want := range map[string]int{
		"up": 4, "k": 4, "down": 6, "j": 6,
		"pgup": -5, "b": -5, "pgdown": 15, "f": 15, " ": 15,
		"home": 0, "g": 0, "end": 20, "G": 20,
	} {
		if got, ok := scrollTo(key, 5, 10, 20); !ok || got != want {
			t.Errorf("scrollTo(%q) = %d, %v, want %d", key, got, ok, want)
		}
	}
}

// Help descriptions wrap to the terminal width, so an East Asian Ambiguous rune (2 cells on some consoles) would misplace the wrap (issue #85).
func TestHelpDescriptionsAreNotAmbiguous(t *testing.T) {
	for _, b := range bindings {
		for _, r := range b.desc {
			if width.LookupRune(r).Kind() == width.EastAsianAmbiguous {
				t.Errorf("help desc of %q contains ambiguous-width rune %q: %s", b.help, r, b.desc)
			}
		}
	}
}
