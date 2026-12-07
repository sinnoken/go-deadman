package tui

import (
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// HISTORY sparkline
// ---------------------------------------------------------

// 柱高沿用對數刻度（底數 2.4：1ms 為 ▁、約 190ms 以上為 ▇）。
// 延遲柱最高只到 ▇，█ 保留給丟包，即使同為紅色也能以形狀區分。
var barChars = []string{"▁", "▂", "▃", "▄", "▅", "▆", "▇"}

const (
	lossChar = "█"
	warnRTT  = 50.0  // 毫秒；以上為黃色
	badRTT   = 150.0 // 毫秒；以上為紅色
)

func barLevel(rtt float64) int {
	lvl := int(math.Log(math.Max(1, rtt)) / math.Log(2.4))
	return max(min(lvl, len(barChars)-1), 0)
}

// latencyStyle 以絕對延遲上色：<50ms 綠、<150ms 黃、其餘紅
func latencyStyle(rtt float64) lipgloss.Style {
	switch {
	case rtt < warnRTT:
		return upStyle
	case rtt < badRTT:
		return warnStyle
	default:
		return downStyle
	}
}

// renderHistory 畫出最近 width 筆探測（最新在左）；顏色代表延遲高低，丟包為整格紅色
func renderHistory(ds monitor.Snapshot, width int) string {
	var b strings.Builder
	for j := 1; j <= min(ds.HistCount, width); j++ {
		h := ds.Recent(j)
		if !h.Success {
			b.WriteString(downStyle.Render(lossChar))
			continue
		}
		b.WriteString(latencyStyle(h.RTT).Render(barChars[barLevel(h.RTT)]))
	}
	return b.String()
}
