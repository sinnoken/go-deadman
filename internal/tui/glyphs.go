package tui

// ---------------------------------------------------------
// 字元：畫面上所有非 ASCII 的符號都定義在這裡
// ---------------------------------------------------------

// Symbols such as ▁…█, ─│, ▼▲, ↑↓, ±, — are East Asian Ambiguous width. The box corners are
// square (┌┐└┘, WGL4) because Windows console fonts lack the arc corners and fall back to a
// wide CJK font, which wraps the menu rows (issue #63).

// histLevels 是 HISTORY 延遲柱的高度階數；barLevel 的結果介於 0 與 histLevels-1
const histLevels = 7

// glyphSet 是畫面用到的每個符號。框線、排序標記與 HISTORY 柱都是 1 格（由測試保證），
// 欄寬計算因此不必特別處理；± 與 — 只出現在以 lipgloss.Width 量寬的文字中
type glyphSet struct {
	hRule   string // 表頭下的橫線、群組標題與選單方框的橫邊
	vRule   string // 選單方框的直邊
	topL    string // 選單方框四角
	topR    string
	bottomL string
	bottomR string

	sortDesc string // 排序欄表頭標記：由差到好
	sortAsc  string // 由好到差

	up   string // 說明與頁尾中的方向鍵
	down string

	plusMinus string // 頁尾 fallback 的送出間隔 jitter
	dash      string // 分頁標題中的破折號

	bars [histLevels]string // HISTORY 延遲柱，由低到高
	loss string             // HISTORY 的丟包；所有配色都是紅色
}

var glyphs = glyphSet{
	hRule: "─", vRule: "│", topL: "┌", topR: "┐", bottomL: "└", bottomR: "┘",
	sortDesc: "▼", sortAsc: "▲",
	up: "↑", down: "↓",
	plusMinus: "±", dash: "—",
	// 延遲柱最高只到 ▇，█ 保留給丟包，即使同為紅色也能以形狀區分
	bars: [histLevels]string{"▁", "▂", "▃", "▄", "▅", "▆", "▇"},
	loss: "█",
}
