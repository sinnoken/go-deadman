package tui

import (
	"cmp"
	"slices"

	"go-deadman/internal/monitor"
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
	sortModes
)

// sortMark 標在排序欄的表頭；lossMode.width 與 numW 都預留了它的寬度
const sortMark = "▼"

// label 是頁尾顯示的排序欄名稱
func (s sortMode) label(lm lossMode) string {
	switch s {
	case sortLoss:
		return lm.label()
	case sortRTT:
		return "RTT"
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
		out = append(out, row{d: d, ds: d.Snapshot()})
	}
	if m.sort != sortConfig {
		slices.SortStableFunc(out, func(a, b row) int { return m.sort.compare(a.ds, b.ds, m.loss) })
	}
	return out
}

// compare 回傳負值表示 a 應排在 b 前面（較差者在前）
func (s sortMode) compare(a, b monitor.Snapshot, lm lossMode) int {
	if s == sortLoss {
		if c := cmp.Compare(lm.rate(b), lm.rate(a)); c != 0 {
			return c
		}
	}
	return compareRTT(a, b)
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
