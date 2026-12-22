package tui

// ---------------------------------------------------------
// Glyphs: every non-ASCII symbol shown on screen is defined here.
// ---------------------------------------------------------

// Symbols such as ▁…█, ─│, ▼▲, ↑↓, — are East Asian Ambiguous width. None may appear in the
// status line or footer, which are ASCII only (issue #83, see chrome.go). The box corners are
// square (┌┐└┘, WGL4) because Windows console fonts lack the arc corners and fall back to a
// wide CJK font, which wraps the menu rows (issue #63).

// histLevels is the number of HISTORY bar heights; barLevel returns 0 to histLevels-1.
const histLevels = 7

// glyphSet holds every symbol the screen uses. Rules, sort markers and HISTORY bars are 1 cell wide (enforced by tests),
// so column widths need no special handling; — appears only in the tab title.
type glyphSet struct {
	hRule   string // rule under the header, group titles and the menu box's horizontal edges
	vRule   string // the menu box's vertical edges
	topL    string // the menu box's four corners
	topR    string
	bottomL string
	bottomR string

	sortDesc string // sort marker on the header: worst first
	sortAsc  string // best first

	up   string // arrow keys in help rows (the footer spells them Up/Dn)
	down string

	dash string // dash in the tab title

	bars [histLevels]string // HISTORY latency bars, low to high
	loss string             // HISTORY loss; red in every palette
}

var glyphs = glyphSet{
	hRule: "─", vRule: "│", topL: "┌", topR: "┐", bottomL: "└", bottomR: "┘",
	sortDesc: "▼", sortAsc: "▲",
	up: "↑", down: "↓",
	dash: "—",
	// Latency bars stop at ▇; █ is reserved for loss so the two differ in shape even though both are red.
	bars: [histLevels]string{"▁", "▂", "▃", "▄", "▅", "▆", "▇"},
	loss: "█",
}
