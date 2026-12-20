package tui

import (
	"fmt"
	"math"
	"strconv"

	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Formatting and coloring of column values
// ---------------------------------------------------------

// lossMode selects what the LOSS column shows; l cycles it.
type lossMode int

const (
	lossWindow lossMode = iota // loss rate over the last WindowSize probes (default)
	lossTotal                  // cumulative loss rate since start
	lossCount                  // lost count / settled probes (SNT)
	lossModes
)

func (lm lossMode) label() string {
	switch lm {
	case lossTotal:
		return "LOSS"
	case lossCount:
		return "LOST/SNT"
	default:
		return fmt.Sprintf("LOSS%d", monitor.WindowSize)
	}
}

// width is the LOSS column width in this mode: it fits the longest value and the header plus sort marker,
// so toggling the sort does not change the column width.
func (lm lossMode) width() int {
	if lm == lossCount {
		return max(lossCntW, lipgloss.Width(lm.label())+sortMarkW)
	}
	return max(lossW, lipgloss.Width(lm.label())+sortMarkW)
}

// rate is the loss rate used for coloring; count mode uses the cumulative rate.
func (lm lossMode) rate(ds monitor.Snapshot) float64 {
	if lm == lossWindow {
		return ds.WindowLossRate()
	}
	return ds.LossRate
}

func (lm lossMode) cell(ds monitor.Snapshot) string {
	switch {
	case ds.Snt == 0:
		return "-"
	case lm == lossCount:
		return compactCount(ds.Loss) + "/" + compactCount(ds.Snt)
	default:
		return formatLoss(lm.rate(ds))
	}
}

// compactCount keeps counts within lossCntW after long runs: at most 5 chars for non-negative values.
// From 100000 it abbreviates with k, M, G, T, P (up to 4 digits plus a unit); the 64-bit int maximum is 9223P.
func compactCount(n int) string {
	if n < 100_000 {
		return strconv.Itoa(n)
	}
	const units = "kMGTP"
	div, i := 1000, 0
	for n/div >= 10_000 {
		div *= 1000
		i++
	}
	return fmt.Sprintf("%d%c", n/div, units[i])
}

// lossCellStyle is the LOSS color for a normal row: gray while LOSS50 has fewer than WindowSize samples
// (e.g. 1/3 lost right after start shows 33%); otherwise colored by loss rate.
func lossCellStyle(lm lossMode, ds monitor.Snapshot) *lipgloss.Style {
	if lm == lossWindow && ds.Snt > 0 && ds.HistCount < monitor.WindowSize {
		return &dimStyle
	}
	return lossStyle(lm.rate(ds))
}

// lossStyle colors by loss rate: 0 (or NaN) uncolored, <5% yellow, otherwise red.
func lossStyle(rate float64) *lipgloss.Style {
	switch {
	case rate <= 0 || math.IsNaN(rate):
		return nil
	case rate < 5:
		return &warnStyle
	default:
		return &downStyle
	}
}

// formatLoss returns a loss string of at most 5 chars; nonzero loss never shows as 0%
// and a rate below 100% never rounds up to 100%. NaN shows "-"; negatives and values over 100 clamp to 0%-100%.
func formatLoss(rate float64) string {
	switch {
	case math.IsNaN(rate):
		return "-"
	case rate <= 0:
		return "0%"
	case rate < 0.1:
		return "<0.1%"
	case rate < 10:
		return fmt.Sprintf("%.1f%%", math.Floor(rate*10)/10)
	case rate < 100:
		return fmt.Sprintf("%.0f%%", math.Floor(rate))
	default:
		return "100%"
	}
}

// fmtMs picks decimals by magnitude, at most numW chars (truncated only from 99999 ms):
// <1ms 3 decimals, <10ms 2, <100ms 1, otherwise an integer.
func fmtMs(v float64, ok bool) string {
	switch {
	case !ok:
		return "-"
	case v < 1:
		return fmt.Sprintf("%.3f", v)
	case v < 10:
		return fmt.Sprintf("%.2f", v)
	case v < 100:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.0f", v)
	}
}
