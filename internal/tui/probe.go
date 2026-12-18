package tui

import (
	"cmp"
	"strconv"
	"time"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 探測設定：p／P 切換大小、d 切換 DF（兩者都要按兩次，見 confirm.go）、i／I 切換間隔
// ---------------------------------------------------------

// nextSize 回傳 monitor.SizeSteps 中比 cur 大（dir > 0）或小（dir < 0）的最近一階；
// 已在該方向的盡頭時回傳 cur（不繞回，issue #21）。
// cur 不在 SizeSteps 中（例如 -size 300）時同樣取下一個較大／較小的階，不必先對齊。
func nextSize(cur, dir int) int {
	return nextStep(monitor.SizeSteps, cur, dir)
}

// nextInterval 與 nextSize 相同，但對象是 monitor.IntervalSteps（i／I）；
// 設定檔的 interval 不在階梯上（例如 1.5s）時取下一個較長／較短的階
func nextInterval(cur time.Duration, dir int) time.Duration {
	return nextStep(monitor.IntervalSteps, cur, dir)
}

// nextStep 回傳遞增排列的 steps 中比 cur 大（dir > 0）或小（dir < 0）的最近一階；
// 該方向沒有下一階時回傳 cur：連按 I 停在最短間隔，不會跳到 5 分鐘
func nextStep[T cmp.Ordered](steps []T, cur T, dir int) T {
	if dir > 0 {
		for _, s := range steps {
			if s > cur {
				return s
			}
		}
		return cur
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i] < cur {
			return steps[i]
		}
	}
	return cur
}

// setProbe 套用新的探測設定。cfg.SetProbe 會重設所有目標的統計，
// 因此和 r 一樣結束進行中的閃爍、保留上下線狀態（見 endFlashes）。
// cfg 未經 LoadConfig 建立時 SetProbe 會失敗，此時畫面維持原狀。
func (m *model) setProbe(o monitor.ProbeOptions) {
	if m.cfg.SetProbe(o) == nil {
		m.endFlashes()
		if m.frozen != nil {
			m.frozen = freeze(m.cfg.Devices) // 與 r 相同：統計已重設，凍結的畫面也要跟著換成新設定
		}
	}
}

// probeLabel 是頁尾的封包設定，例如 "56B" 或 "1472B DF"
func probeLabel(o monitor.ProbeOptions) string {
	s := strconv.Itoa(o.Size) + "B"
	if o.DF {
		s += " DF"
	}
	return s
}

// setInterval 套用新的探測間隔。間隔不影響已量到的 RTT 與丟包，所以不重設統計、不結束閃爍。
// cfg 未經 LoadConfig 建立時 SetInterval 會失敗，此時畫面維持原狀。
func (m *model) setInterval(d time.Duration) {
	_ = m.cfg.SetInterval(d)
}

// intervalLabel 是頁尾的探測間隔，例如 "1s"、"200ms"；cfg 未經 LoadConfig 建立時為空字串
func intervalLabel(cfg monitor.Config) string {
	d := cfg.CurrentInterval()
	if d <= 0 {
		return ""
	}
	return d.String()
}
