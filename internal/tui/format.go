package tui

import (
	"fmt"
	"math"

	"github.com/charmbracelet/lipgloss"

	"go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 欄位內容的格式化與上色
// ---------------------------------------------------------

// lossMode 決定 LOSS 欄的內容，以 l 循環切換
type lossMode int

const (
	lossWindow lossMode = iota // 最近 WindowSize 筆的丟包率（預設）
	lossTotal                  // 啟動以來的累計丟包率
	lossCount                  // 丟包數 / 已結算探測數（SNT）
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

// width 是 LOSS 欄在此模式下的寬度（容納表頭與最長的值）
func (lm lossMode) width() int {
	if lm == lossCount {
		return lossCntW
	}
	return max(lossW, lipgloss.Width(lm.label()))
}

// rate 是用來上色的丟包率；次數模式以累計丟包率為準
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

// compactCount 讓次數在長時間執行後仍放得進 lossCntW：每個數字最多 5 字元
func compactCount(n int) string {
	switch {
	case n < 100_000:
		return fmt.Sprint(n)
	case n < 10_000_000:
		return fmt.Sprintf("%dk", n/1000)
	default:
		return fmt.Sprintf("%dM", n/1_000_000)
	}
}

// lossCellStyle 是正常列 LOSS 欄的顏色：LOSS50 尚未累積滿 WindowSize 筆時以灰色表示
// 樣本不足（例如剛啟動時 1/3 掉包會顯示 33%），其餘依丟包率上色
func lossCellStyle(lm lossMode, ds monitor.Snapshot) *lipgloss.Style {
	if lm == lossWindow && ds.Snt > 0 && ds.HistCount < monitor.WindowSize {
		return &dimStyle
	}
	return lossStyle(lm.rate(ds))
}

// lossStyle 依丟包率上色：0 不上色、<5% 黃、其餘紅
func lossStyle(rate float64) *lipgloss.Style {
	switch {
	case rate <= 0:
		return nil
	case rate < 5:
		return &warnStyle
	default:
		return &downStyle
	}
}

// formatLoss 回傳最多 5 字元的丟包率字串；非零丟包永遠不會顯示成 0%，
// 未滿 100% 也不會被進位成 100%。
func formatLoss(rate float64) string {
	switch {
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

// fmtMs 依數值大小調整小數位數，最多 numW 字元（99999 ms 以上才會被截斷）：
// <1ms 3 位、<10ms 2 位、<100ms 1 位，其餘取整數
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
