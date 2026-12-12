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

// benchAddr 產生第 i 個文件用位址：依序用完 192.0.2.0/24、198.51.100.0/24、203.0.113.0/24，
// 之後改用 2001:db8::/32；不需要網路
func benchAddr(i int) string {
	nets := []string{"192.0.2", "198.51.100", "203.0.113"}
	if n := i / 254; n < len(nets) {
		return fmt.Sprintf("%s.%d", nets[n], i%254+1)
	}
	return fmt.Sprintf("2001:db8::%x", i+1)
}

// benchConfig 建立 n 個目標（每 16 個插一列分隔列），每個目標填滿 History：
// RTT 隨目標與序號變化、偶有丟包與尖峰，讓 HISTORY、配色與排序都有實際工作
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
				rtt *= 3 // 偶發的慢回應
			}
			d.UpdateStats(rtt, (j+k)%23 != 0, true)
		}
		k++
	}
	return cfg
}

// BenchmarkView 量測一次資料更新的完整成本：Update(dataMsg) 加上 View()。
// 只在 -bench 時執行，不影響一般的 go test。以 ANSI256 輸出，與實際終端機一樣產生色碼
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
				// 每個畫面輸出的位元組數：跳脫序列越少，終端機每次重繪要處理的資料越少
				b.ReportMetric(float64(out), "bytes/frame")
			})
		}
	}
}
