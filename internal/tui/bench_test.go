package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// benchAddr yields the i-th documentation address: exhausts 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24 in turn,
// then uses 2001:db8::/32; no network needed.
func benchAddr(i int) string {
	nets := []string{"192.0.2", "198.51.100", "203.0.113"}
	if n := i / 254; n < len(nets) {
		return fmt.Sprintf("%s.%d", nets[n], i%254+1)
	}
	return fmt.Sprintf("2001:db8::%x", i+1)
}

// benchConfig builds n targets (a separator row every 16), each with History filled:
// RTT varies by target and index, with occasional loss and spikes, so HISTORY, palettes and sorting do real work.
func benchConfig(b *testing.B, n int) monitor.Config {
	b.Helper()
	var y strings.Builder
	y.WriteString("devices:\n")
	for i := range n {
		if i%16 == 0 {
			fmt.Fprintf(&y, "  - name: \"--- Group %d\"\n", i/16)
		}
		fmt.Fprintf(&y, "  - name: \"target-%04d.example.net\"\n    ip: \"%s\"\n", i, benchAddr(i))
	}
	cfg, err := monitor.LoadConfig([]byte(y.String()))
	if err != nil {
		b.Fatal(err)
	}
	k := 0
	for _, d := range cfg.Devices {
		if d.IsSeparator() {
			continue
		}
		base := float64(5 + k%120)
		for j := range monitor.HistSize {
			rtt := base + float64((j*7+k)%11)
			if j%17 == 0 {
				rtt *= 3 // occasional slow reply
			}
			d.UpdateStats(rtt, (j+k)%23 != 0, true)
		}
		k++
	}
	return cfg
}

// BenchmarkView measures the full cost of one data update: Update(dataMsg) plus View().
// Runs only with -bench, leaving ordinary go test unaffected. Uses ANSI256 output so it emits color codes like a real terminal.
func BenchmarkView(b *testing.B) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	b.Cleanup(func() { lipgloss.SetColorProfile(prev) })
	for _, n := range []int{31, 254, 1000} {
		cfg := benchConfig(b, n)
		cases := []struct {
			name  string
			setup func(*model)
		}{
			{"config", func(*model) {}},
			{"sortRTT", func(m *model) { m.sort, m.sortAsc = sortRTT, false }},
			{"frozen", func(m *model) { m.frozen = freeze(m.cfg.Devices) }},
		}
		for _, c := range cases {
			b.Run(fmt.Sprintf("n=%d/%s", n, c.name), func(b *testing.B) {
				m := New(cfg, "bench-host", "v0.0.0").(model)
				next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 50})
				m = next.(model)
				c.setup(&m)
				var tm tea.Model = m
				b.ReportAllocs()
				var out int
				for b.Loop() {
					tm, _ = tm.Update(dataMsg{})
					out = len(tm.View())
				}
				// bytes output per frame: fewer escape sequences mean less data for the terminal to process per redraw
				b.ReportMetric(float64(out), "bytes/frame")
			})
		}
	}
}
