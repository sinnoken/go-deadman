package tui

import (
	"cmp"
	"slices"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 排序：只改變畫面上的順序，不重排 cfg.Devices
// ---------------------------------------------------------

// sortMode 決定資料列的順序，以 s 循環切換
type sortMode int

const (
	sortConfig sortMode = iota // 設定檔順序（含分隔列）
	sortLoss                   // 丟包率高者在前（依目前 LOSS 欄模式），同值再依 RTT
	sortRTT                    // RTT 高者在前；失敗或尚無 RTT 的列最差，排最前
	sortAvg                    // AVG 高者在前；尚無成功 RTT 的列最差
	sortJit                    // JIT 高者在前；尚無相鄰成功配對的列最差
	sortModes
)

// 排序欄表頭的標記寬度：▼／v 由差到好（預設），▲／^ 由好到差（S 切換），符號由字元集決定。
// lossMode.width 與 numW 都預留了這個寬度
const sortMarkW = 1

// nextSort 依序循環：不排序 → LOSS▼ → LOSS▲ → RTT▼ → RTT▲ → AVG▼ → AVG▲ → JIT▼ → JIT▲ → 不排序。
// step 為 1 往後（s）、-1 往前（S）
func nextSort(s sortMode, asc bool, step int) (sortMode, bool) {
	// 狀態編號：0 為不排序，之後每欄兩個（▼、▲）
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

// mark 回傳目前方向的表頭標記
func (m model) sortMarkFor() string {
	g := m.glyphs.set()
	if m.sortAsc {
		return g.sortAsc
	}
	return g.sortDesc
}

// label 是頁尾顯示的排序欄名稱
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

// row 是畫面上的一列；分隔列的 ds 為零值
type row struct {
	d  *monitor.Device
	ds monitor.Snapshot
}

// rowCount 是畫面上的列數（排序時不含分隔列），與 rows() 的長度一致但不取快照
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

// rows 依目前排序回傳畫面上的列；排序時隱藏分隔列，同值維持設定順序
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
				return -c // 由好到差：沒有數值的列（最差）自然排到最後
			}
			return c
		})
	}
	return out
}

// compare 回傳負值表示 a 應排在 b 前面（較差者在前）
// 次要 key：LOSS 同值（多數目標都是 0%）時改比 AVG 而非最近一次 RTT，因為 AVG 變化慢，
// 同值的那一大群才不會每秒重新排序、列上下跳動。AVG 同值時改比丟包，JIT 與 RTT 同值時比 AVG。
// 都相同時由 SortStableFunc 維持設定順序。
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

// compareValue：沒有數值的列最差、排最前，其餘數值高者在前（由差到好）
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

// compareRTT：沒有可用 RTT（失敗、DNS 失敗、尚無結果）的列排最前，其餘 RTT 高者在前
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

// snapshot 回傳目標要顯示的資料：凍結時用按下 z 當下保存的 Snapshot，否則即時讀取
func (m model) snapshot(d *monitor.Device) monitor.Snapshot {
	if ds, ok := m.frozen[d]; ok {
		return ds
	}
	return d.Snapshot()
}

// freeze 保存所有目標目前的 Snapshot，供 z 凍結畫面使用
func freeze(devices []*monitor.Device) map[*monitor.Device]monitor.Snapshot {
	out := make(map[*monitor.Device]monitor.Snapshot, len(devices))
	for _, d := range devices {
		if !d.IsSeparator() {
			out[d] = d.Snapshot()
		}
	}
	return out
}
