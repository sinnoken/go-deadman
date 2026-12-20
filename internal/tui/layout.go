package tui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/rivo/uniseg"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Layout by terminal cell width
// ---------------------------------------------------------

const (
	indW     = 2  // row indicator
	lossW    = 5  // longest formatLoss output
	lossCntW = 11 // count mode: "99999/99999"
	numW     = 6  // longest fmtMs output
	colMin   = 8
	colMid   = 20
	colMax   = 30
	histMin  = 10
	histGapW = 2
)

// colMode selects which name and address columns show; Tab cycles it.
type colMode int

const (
	colsBoth colMode = iota // HOSTNAME and ADDRESS columns
	colsName                // HOSTNAME only
	colsAddr                // ADDRESS only (in the name column's place)
	colModes
)

// label is the first column's header.
func (c colMode) label() string {
	if c == colsAddr {
		return "ADDRESS"
	}
	return "HOSTNAME"
}

// layout holds the column widths; 0 or false means hidden.
type layout struct {
	name, addr, loss int
	avg, jit         bool
	hist             int
}

// computeLayout allocates columns by priority: the first column and RTT are always kept,
// then LOSS (width lossW), ADDRESS (colsBoth only), AVG, JIT; HISTORY gets the rest,
// and the name column widens when space allows. The row width never exceeds width.
// colsName and colsAddr have a single column holding the name or address; the ADDRESS column is not allocated.
func computeLayout(width int, cols colMode, lossW int) layout {
	var l layout
	free := width - indW - (1 + numW)
	l.name = max(min(free, colMin), 1)
	free -= l.name

	take := func(w int) bool {
		if free >= w {
			free -= w
			return true
		}
		return false
	}
	grow := func(col *int, to int) {
		if *col == 0 {
			return
		}
		if g := min(free, to-*col); g > 0 {
			*col += g
			free -= g
		}
	}

	if take(1 + lossW) {
		l.loss = lossW
	}
	if cols == colsBoth && take(1+colMin) {
		l.addr = colMin
	}
	l.avg = take(1 + numW)
	l.jit = take(1 + numW)

	grow(&l.name, colMid)
	grow(&l.addr, colMid)
	if free >= histGapW+histMin {
		l.hist = min(free-histGapW, monitor.HistSize)
		free -= histGapW + l.hist
	}
	grow(&l.name, colMax)
	grow(&l.addr, colMax)
	return l
}

type rowCells struct {
	name, addr, loss, rtt, avg, jit string
	lossStyle, rttStyle             *lipgloss.Style // nil means no color
}

// styled colors after padding so ANSI codes do not disturb truncation and alignment.
func styled(s string, st *lipgloss.Style) string {
	if st == nil {
		return s
	}
	return st.Render(s)
}

// render builds the column part without the indicator and HISTORY.
func (l layout) render(c rowCells) string {
	var b strings.Builder
	b.WriteString(fitWidth(c.name, l.name))
	if l.addr > 0 {
		b.WriteString(" " + fitWidth(c.addr, l.addr))
	}
	if l.loss > 0 {
		b.WriteString(" " + styled(padLeft(c.loss, l.loss), c.lossStyle))
	}
	b.WriteString(" " + styled(padLeft(c.rtt, numW), c.rttStyle))
	if l.avg {
		b.WriteString(" " + padLeft(c.avg, numW))
	}
	if l.jit {
		b.WriteString(" " + padLeft(c.jit, numW))
	}
	return b.String()
}

// truncWidth truncates by display width (CJK takes 2 cells), ending with ".." when cut.
// It counts graphemes: an emoji with a variation selector (e.g. ☺️) or a ZWJ sequence is measured whole;
// summing runes would underestimate the width and overflow the column.
func truncWidth(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = sanitize(s)
	if lipgloss.Width(s) <= w {
		return s
	}
	tail := ".."
	if w < 3 {
		tail = ""
	}
	limit := w - len(tail)
	var b strings.Builder
	cur := 0
	for g := uniseg.NewGraphemes(s); g.Next(); {
		cluster := g.Str()
		cw := lipgloss.Width(cluster)
		if cur+cw > limit {
			break
		}
		b.WriteString(cluster)
		cur += cw
	}
	return b.String() + tail
}

// sanitize replaces control characters (including ESC) with '?': names may come from YAML (e.g. "\e[2J"),
// and printing them would inject terminal control sequences and break width math. Only for uncolored plain text.
func sanitize(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

func fitWidth(s string, w int) string {
	s = truncWidth(s, w)
	return s + strings.Repeat(" ", max(w-lipgloss.Width(s), 0))
}

func padLeft(s string, w int) string {
	s = truncWidth(s, w)
	return strings.Repeat(" ", max(w-lipgloss.Width(s), 0)) + s
}
