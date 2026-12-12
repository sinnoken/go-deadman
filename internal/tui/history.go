package tui

import (
	"math"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// HISTORY sparkline 與延遲配色
// ---------------------------------------------------------

// 柱高沿用對數刻度（底數 2.4：1ms 為 ▁、約 190ms 以上為 ▇）。
// 延遲柱最高只到 ▇，█ 保留給丟包，即使同為紅色也能以形狀區分。
var barChars = []string{"▁", "▂", "▃", "▄", "▅", "▆", "▇"}

const (
	lossChar = "█"
	warnRTT  = 50.0  // 毫秒；classic 配色以上為黃色
	badRTT   = 150.0 // 毫秒；classic 配色以上為紅色

	slowRatio  = 1.5  // relative／colorblind：超過基準的倍數才可能算慢
	slowJitter = 3.0  // 且超出基準的量要大於 jitter 的倍數……
	slowMinMs  = 10.0 // ……與這個毫秒數兩者中較大者
)

func barLevel(rtt float64) int {
	lvl := int(math.Log(math.Max(1, rtt)) / math.Log(2.4))
	return max(min(lvl, len(barChars)-1), 0)
}

// palette 是 RTT 欄與 HISTORY 柱的延遲配色，以 c 循環切換。
// 順序與 monitor.Palettes 相同，零值是 monitor.DefaultPalette（由測試保證）。
// 丟包、FAIL、FRAG 在任何配色下都是紅色。
type palette int

const (
	palRelative   palette = iota // 與目標自己的基準比較：平常綠、變慢黃；不用紅色
	palClassic                   // 絕對延遲：<50ms 綠、<150ms 黃、其餘紅
	palColorblind                // 同 relative，改用青綠／紫，避開紅綠色盲難分的組合
	palettes
)

var paletteNames = [palettes]string{"relative", "classic", "colorblind"}

func (p palette) name() string {
	return paletteNames[p]
}

// paletteNamed 回傳名稱對應的配色；空字串或未知名稱（LoadConfig 已驗證，不應出現）為預設配色
func paletteNamed(name string) palette {
	if i := slices.Index(paletteNames[:], name); i >= 0 {
		return palette(i)
	}
	return 0
}

var (
	tealStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("73"))  // colorblind：正常
	violetStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("177")) // colorblind：變慢
)

// normalStyle 是此配色下「正常」的顏色，狀態列的 0 down 也用它
func (p palette) normalStyle() lipgloss.Style {
	if p == palColorblind {
		return tealStyle
	}
	return upStyle
}

// latencyPaint 是一列在某個畫面中的延遲上色規則；基準每列每個畫面只計算一次，不是每根柱子各算一次
type latencyPaint struct {
	pal     palette
	base    float64 // 成功 RTT 的中位數
	hasBase bool
	jitter  float64
}

// paintFor 為一列建立上色規則；classic 不需要基準，不必掃描歷史
func (p palette) paintFor(ds monitor.Snapshot) latencyPaint {
	lp := latencyPaint{pal: p, jitter: ds.Jitter}
	if p != palClassic {
		lp.base, lp.hasBase = baseline(ds)
	}
	return lp
}

// baseline 是 History 中成功 RTT 的中位數；沒有任何成功時 ok 為 false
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

// isSlow：rtt 超過基準的 slowRatio 倍，且多出的量大於 max(slowJitter × jitter, slowMinMs)。
// 兩個條件同時成立才算慢，低延遲目標的小幅波動與本來就抖動大的目標都不會被誤判
func isSlow(rtt, base, jitter float64) bool {
	return rtt > base*slowRatio && rtt-base > max(slowJitter*jitter, slowMinMs)
}

// tone 是延遲柱可能用到的顏色。lipgloss.Style 不可比較，HISTORY 以 tone 判斷相鄰柱是否同色，
// 同色的一段只呼叫一次 Render，輸出的 SGR 序列因此少很多
type tone uint8

const (
	toneUp     tone = iota // upStyle：綠
	toneWarn               // warnStyle：黃
	toneDown               // downStyle：紅（classic 的高延遲與丟包）
	toneTeal               // tealStyle：colorblind 正常
	toneViolet             // violetStyle：colorblind 變慢
)

// style 回傳 tone 對應的樣式；用 switch 而非陣列，才會取到 tui.go 中 style 變數目前的值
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

// tone 回傳 rtt 在此配色下的顏色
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

// style 回傳 rtt 在此配色下的樣式（RTT 欄使用）
func (lp latencyPaint) style(rtt float64) lipgloss.Style {
	return lp.tone(rtt).style()
}

// latencyTone 以絕對延遲上色（classic）：<50ms 綠、<150ms 黃、其餘紅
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

// renderHistory 畫出最近 width 筆探測（最新在左）；顏色依配色代表延遲，丟包一律為整格紅色。
// 相鄰同色的柱合併成一段、整段只 Render 一次：畫面上的字元與顏色與逐柱上色相同，
// 但每列的跳脫序列從每柱一組降為每段一組，這是每個畫面中最大宗的輸出與 CPU 成本
func renderHistory(ds monitor.Snapshot, width int, lp latencyPaint) string {
	n := min(ds.HistCount, width)
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(n * 8)
	run := make([]byte, 0, n*len(lossChar)) // 目前這段的字元；柱狀字元都是 3 位元組
	var cur tone
	flush := func() {
		if len(run) > 0 {
			b.WriteString(cur.style().Render(string(run)))
			run = run[:0]
		}
	}
	for j := 1; j <= n; j++ {
		h := ds.Recent(j)
		t, ch := toneDown, lossChar
		if h.Success {
			t, ch = lp.tone(h.RTT), barChars[barLevel(h.RTT)]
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
