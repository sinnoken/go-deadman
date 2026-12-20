package tui

import (
	"math"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// HISTORY sparkline and latency palettes
// ---------------------------------------------------------

// Bar height follows a log scale (base 2.4: 1ms is the lowest level ▁/_, about 190ms and up the highest ▇/*);
// the characters come from glyphSet.bars and glyphSet.loss (see glyphs.go).

const (
	warnRTT = 50.0  // ms; classic is yellow from here
	badRTT  = 150.0 // ms; classic is red from here

	slowRatio  = 1.5  // relative/colorblind: how many times the baseline before counting as slow
	slowJitter = 3.0  // and the excess over the baseline must exceed this many jitters...
	slowMinMs  = 10.0 // ...and this many ms, whichever is larger
)

func barLevel(rtt float64) int {
	lvl := int(math.Log(math.Max(1, rtt)) / math.Log(2.4))
	return max(min(lvl, histLevels-1), 0)
}

// palette is the latency palette for the RTT column and HISTORY bars; c cycles it.
// The order matches monitor.Palettes and the zero value is monitor.DefaultPalette (enforced by tests).
// Loss, FAIL and FRAG are red in every palette.
type palette int

const (
	palRelative   palette = iota // compared with the target's own baseline: usually green, yellow when slow; never red
	palClassic                   // absolute latency: <50ms green, <150ms yellow, otherwise red
	palColorblind                // like relative, with teal/violet to avoid red-green confusion
	palettes
)

var paletteNames = [palettes]string{"relative", "classic", "colorblind"}

func (p palette) name() string {
	return paletteNames[p]
}

// paletteNamed returns the palette for a name; an empty or unknown name (LoadConfig validates, so it should not occur) gives the default.
func paletteNamed(name string) palette {
	if i := slices.Index(paletteNames[:], name); i >= 0 {
		return palette(i)
	}
	return 0
}

var (
	tealStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("73"))  // colorblind: normal
	violetStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("177")) // colorblind: slow
)

// normalStyle is the "normal" color in this palette; the status line's 0 down uses it too.
func (p palette) normalStyle() lipgloss.Style {
	if p == palColorblind {
		return tealStyle
	}
	return upStyle
}

// latencyPaint is one row's coloring rule for one frame; the baseline is computed once per row per frame, not per bar.
type latencyPaint struct {
	pal     palette
	base    float64 // median of successful RTTs
	hasBase bool
	jitter  float64
}

// paintFor builds a row's rule; classic needs no baseline, so it skips scanning history.
func (p palette) paintFor(ds monitor.Snapshot) latencyPaint {
	lp := latencyPaint{pal: p, jitter: ds.Jitter}
	if p != palClassic {
		lp.base, lp.hasBase = baseline(ds)
	}
	return lp
}

// baseline is the median successful RTT in History; ok is false when there is none.
func baseline(ds monitor.Snapshot) (float64, bool) {
	v := make([]float64, 0, ds.HistCount)
	for j := 1; j <= ds.HistCount; j++ {
		if h := ds.Recent(j); h.Success {
			v = append(v, h.RTT)
		}
	}
	if len(v) == 0 {
		return 0, false
	}
	slices.Sort(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2], true
	}
	return (v[n/2-1] + v[n/2]) / 2, true
}

// isSlow: rtt exceeds baseline by slowRatio and the excess is more than max(slowJitter x jitter, slowMinMs).
// Both must hold, so small wobble on low-latency targets and targets that are naturally jittery are not misjudged.
func isSlow(rtt, base, jitter float64) bool {
	return rtt > base*slowRatio && rtt-base > max(slowJitter*jitter, slowMinMs)
}

// tone is a color a latency bar may use. lipgloss.Style is not comparable, so HISTORY compares tones to see if adjacent bars share a color;
// a same-colored run calls Render once, which cuts the SGR output considerably.
type tone uint8

const (
	toneUp     tone = iota // upStyle: green
	toneWarn               // warnStyle: yellow
	toneDown               // downStyle: red (classic high latency and loss)
	toneTeal               // tealStyle: colorblind normal
	toneViolet             // violetStyle: colorblind slow
)

// style returns the style for a tone; a switch rather than an array so it reads the current style variables in tui.go.
func (t tone) style() lipgloss.Style {
	switch t {
	case toneWarn:
		return warnStyle
	case toneDown:
		return downStyle
	case toneTeal:
		return tealStyle
	case toneViolet:
		return violetStyle
	default:
		return upStyle
	}
}

// tone returns the color for rtt in this palette.
func (lp latencyPaint) tone(rtt float64) tone {
	if lp.pal == palClassic {
		return latencyTone(rtt)
	}
	slow := lp.hasBase && isSlow(rtt, lp.base, lp.jitter)
	switch {
	case lp.pal == palColorblind && slow:
		return toneViolet
	case lp.pal == palColorblind:
		return toneTeal
	case slow:
		return toneWarn
	default:
		return toneUp
	}
}

// style returns the style for rtt in this palette (used by the RTT column).
func (lp latencyPaint) style(rtt float64) lipgloss.Style {
	return lp.tone(rtt).style()
}

// latencyTone colors by absolute latency (classic): <50ms green, <150ms yellow, otherwise red.
func latencyTone(rtt float64) tone {
	switch {
	case rtt < warnRTT:
		return toneUp
	case rtt < badRTT:
		return toneWarn
	default:
		return toneDown
	}
}

// renderHistory draws the latest width probes (newest on the left); colors show latency per palette and loss is always a full red cell.
// Adjacent same-colored bars merge into one run rendered once: characters and colors match per-bar coloring,
// but escape sequences per row drop from one per bar to one per run, the largest output and CPU cost per frame.
func renderHistory(ds monitor.Snapshot, width int, lp latencyPaint) string {
	n := min(ds.HistCount, width)
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(n * 8)
	run := make([]byte, 0, n*len(glyphs.loss)) // characters of the current run; bar glyphs have equal byte length
	var cur tone
	flush := func() {
		if len(run) > 0 {
			b.WriteString(cur.style().Render(string(run)))
			run = run[:0]
		}
	}
	for j := 1; j <= n; j++ {
		h := ds.Recent(j)
		t, ch := toneDown, glyphs.loss
		if h.Success {
			t, ch = lp.tone(h.RTT), glyphs.bars[barLevel(h.RTT)]
		}
		if t != cur {
			flush()
			cur = t
		}
		run = append(run, ch...)
	}
	flush()
	return b.String()
}
