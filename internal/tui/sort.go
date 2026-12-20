package tui

import (
	"cmp"
	"slices"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// Sorting: changes only the on-screen order, never cfg.Devices.
// ---------------------------------------------------------

// sortMode sets the row order; s cycles it.
type sortMode int

const (
	sortConfig sortMode = iota // config order (including separator rows)
	sortLoss                   // highest loss first (per the current LOSS column mode), ties by RTT
	sortRTT                    // highest RTT first; failed rows or rows without RTT are worst and come first
	sortAvg                    // highest AVG first; rows without a successful RTT are worst
	sortJit                    // highest JIT first; rows without an adjacent successful pair are worst
	sortModes
)

// Width of the sort marker on the column header: ▼/v worst first (default), ▲/^ best first (S toggles); the glyphs come from the glyph set.
// lossMode.width and numW both reserve this width.
const sortMarkW = 1

// nextSort cycles: none, LOSS▼, LOSS▲, RTT▼, RTT▲, AVG▼, AVG▲, JIT▼, JIT▲, none.
// step is 1 for forward (s) and -1 for backward (S).
func nextSort(s sortMode, asc bool, step int) (sortMode, bool) {
	// state index: 0 is unsorted, then two per column (▼, ▲)
	idx := 0
	if s != sortConfig {
		idx = 1 + (int(s)-1)*2
		if asc {
			idx++
		}
	}
	n := 1 + (int(sortModes)-1)*2
	idx = ((idx+step)%n + n) % n
	if idx == 0 {
		return sortConfig, false
	}
	return sortMode(1 + (idx-1)/2), (idx-1)%2 == 1
}

// mark returns the header marker for the current direction.
func (m model) sortMarkFor() string {
	if m.sortAsc {
		return glyphs.sortAsc
	}
	return glyphs.sortDesc
}

// label is the sort column name shown in the footer.
func (s sortMode) label(lm lossMode) string {
	switch s {
	case sortLoss:
		return lm.label()
	case sortRTT:
		return "RTT"
	case sortAvg:
		return "AVG"
	case sortJit:
		return "JIT"
	default:
		return "config"
	}
}

// row is one on-screen row; a separator row has a zero-value ds.
type row struct {
	d  *monitor.Device
	ds monitor.Snapshot
}

// rowCount is the number of on-screen rows (separators excluded when sorting); it matches len(rows()) without taking snapshots.
func (m model) rowCount() int {
	if m.sort == sortConfig {
		return len(m.cfg.Devices)
	}
	n := 0
	for _, d := range m.cfg.Devices {
		if !d.IsSeparator() {
			n++
		}
	}
	return n
}

// rows returns the on-screen rows in the current order; separators are hidden when sorting and ties keep config order.
func (m model) rows() []row {
	out := make([]row, 0, len(m.cfg.Devices))
	for _, d := range m.cfg.Devices {
		if d.IsSeparator() {
			if m.sort == sortConfig {
				out = append(out, row{d: d})
			}
			continue
		}
		out = append(out, row{d: d, ds: m.snapshot(d)})
	}
	if m.sort != sortConfig {
		slices.SortStableFunc(out, func(a, b row) int {
			c := m.sort.compare(a.ds, b.ds, m.loss)
			if m.sortAsc {
				return -c // best first: rows without a value (worst) naturally go last
			}
			return c
		})
	}
	return out
}

// compare returns negative if a should come before b (worse first).
// Secondary keys: when LOSS ties (most targets are 0%) compare AVG, not the latest RTT, because AVG changes slowly
// and the big tied group does not reshuffle and jump every second. AVG ties compare loss; JIT and RTT ties compare AVG.
// If all tie, SortStableFunc keeps config order.
func (s sortMode) compare(a, b monitor.Snapshot, lm lossMode) int {
	avg := func() int { return compareValue(!a.HasRTT, !b.HasRTT, a.AvgRTT, b.AvgRTT) }
	loss := func() int { return cmp.Compare(lm.rate(b), lm.rate(a)) }
	var c int
	switch s {
	case sortLoss:
		c = cmp.Or(loss(), avg())
	case sortAvg:
		c = cmp.Or(avg(), loss())
	case sortJit:
		c = cmp.Or(compareValue(!a.HasJitter, !b.HasJitter, a.Jitter, b.Jitter), avg())
	default:
		c = cmp.Or(compareRTT(a, b), avg())
	}
	return c
}

// compareValue: rows without a value are worst and come first; otherwise higher values first (worst to best).
func compareValue(aNone, bNone bool, a, b float64) int {
	switch {
	case aNone && bNone:
		return 0
	case aNone:
		return -1
	case bNone:
		return 1
	}
	return cmp.Compare(b, a)
}

// compareRTT: rows without a usable RTT (failed, DNS failure, no result yet) come first; otherwise higher RTT first.
func compareRTT(a, b monitor.Snapshot) int {
	aBad, bBad := noRTT(a), noRTT(b)
	switch {
	case aBad && bBad:
		return 0
	case aBad:
		return -1
	case bBad:
		return 1
	}
	return cmp.Compare(b.LastRTT, a.LastRTT)
}

func noRTT(ds monitor.Snapshot) bool {
	return isDown(ds) || !ds.HasRTT
}

// snapshot returns the data to show for a target: the Snapshot saved when z was pressed while frozen, otherwise a live read.
func (m model) snapshot(d *monitor.Device) monitor.Snapshot {
	if ds, ok := m.frozen[d]; ok {
		return ds
	}
	return d.Snapshot()
}

// freeze saves every target's current Snapshot for the z frozen view.
func freeze(devices []*monitor.Device) map[*monitor.Device]monitor.Snapshot {
	out := make(map[*monitor.Device]monitor.Snapshot, len(devices))
	for _, d := range devices {
		if !d.IsSeparator() {
			out[d] = d.Snapshot()
		}
	}
	return out
}
