package tui

import (
	"strconv"

	"go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 探測封包設定：p／P 切換大小、d 切換 DF
// ---------------------------------------------------------

// nextSize 回傳 monitor.SizeSteps 中比 cur 大（dir > 0）或小（dir < 0）的最近一階，超出兩端時繞回。
// cur 不在 SizeSteps 中（例如 -size 300）時同樣取下一個較大／較小的階，不必先對齊。
func nextSize(cur, dir int) int {
	steps := monitor.SizeSteps
	if dir > 0 {
		for _, s := range steps {
			if s > cur {
				return s
			}
		}
		return steps[0]
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i] < cur {
			return steps[i]
		}
	}
	return steps[len(steps)-1]
}

// setProbe 套用新的探測設定。cfg.SetProbe 會重設所有目標的統計，
// 因此和 r 一樣結束進行中的閃爍、保留上下線狀態（見 endFlashes）。
// cfg 未經 LoadConfig 建立時 SetProbe 會失敗，此時畫面維持原狀。
func (m *model) setProbe(o monitor.ProbeOptions) {
	if m.cfg.SetProbe(o) == nil {
		m.endFlashes()
	}
}

// probeLabel 是頁尾的封包設定，例如 "Size: 56B" 或 "Size: 1472B DF"
func probeLabel(o monitor.ProbeOptions) string {
	s := "Size: " + strconv.Itoa(o.Size) + "B"
	if o.DF {
		s += " DF"
	}
	return s
}
