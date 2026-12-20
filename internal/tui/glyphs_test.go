package tui

import (
	"slices"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// Column width calculations assume these symbols are 1 cell wide.
func layoutGlyphs() []string {
	g := glyphs
	return append([]string{g.hRule, g.vRule, g.topL, g.topR, g.bottomL, g.bottomR, g.sortDesc, g.sortAsc, g.up, g.down, g.loss}, g.bars[:]...)
}

func TestGlyphs(t *testing.T) {
	for _, s := range layoutGlyphs() {
		if w := lipgloss.Width(s); w != 1 {
			t.Errorf("%q is %d cells, want 1", s, w)
		}
	}
	if slices.Contains(glyphs.bars[:], glyphs.loss) || len(slices.Compact(slices.Clone(glyphs.bars[:]))) != histLevels {
		t.Errorf("bars %q must be distinct and differ from the loss glyph %q", glyphs.bars, glyphs.loss)
	}
}

func TestWindowTitleDash(t *testing.T) {
	m := testModel(t, 120)
	m.trackStates(m.clock())
	if m.title != appTitle+" "+glyphs.dash+" 2 down" {
		t.Errorf("window title = %q", m.title)
	}
}
