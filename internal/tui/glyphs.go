package tui

import (
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 字元集：畫面上所有非 ASCII 的符號都經由 glyphSet 取得
// ---------------------------------------------------------

// Symbols such as ▁…█, ─│, ▼▲, ↑↓, ±, — are East Asian Ambiguous width. The ascii set is an
// opt-in for terminals that draw them 2 cells wide (issue #12). The unicode box corners are
// square (┌┐└┘, WGL4) because Windows console fonts lack the arc corners and fall back to a
// wide CJK font, which wraps the menu rows (issue #63).

// glyphMode 是畫面使用的字元集；零值是 unicode，與 monitor.GlyphModes 中的具體名稱對應
type glyphMode int

const (
	glyphUnicode glyphMode = iota
	glyphASCII
	glyphModes
)

var glyphModeNames = [glyphModes]string{"unicode", "ascii"}

func (g glyphMode) name() string {
	return glyphModeNames[g]
}

// histLevels 是 HISTORY 延遲柱的高度階數；barLevel 的結果介於 0 與 histLevels-1
const histLevels = 7

// glyphSet 是一種字元集中畫面用到的每個符號。框線、排序標記與 HISTORY 柱在各字元集中都是 1 格
// （由測試保證），欄寬計算因此不必區分字元集；± 與 — 只出現在以 lipgloss.Width 量寬的文字中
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

var glyphSets = [glyphModes]glyphSet{
	glyphUnicode: {
		hRule: "─", vRule: "│", topL: "┌", topR: "┐", bottomL: "└", bottomR: "┘",
		sortDesc: "▼", sortAsc: "▲",
		up: "↑", down: "↓",
		plusMinus: "±", dash: "—",
		// 延遲柱最高只到 ▇，█ 保留給丟包，即使同為紅色也能以形狀區分
		bars: [histLevels]string{"▁", "▂", "▃", "▄", "▅", "▆", "▇"},
		loss: "█",
	},
	glyphASCII: {
		hRule: "-", vRule: "|", topL: "+", topR: "+", bottomL: "+", bottomR: "+",
		sortDesc: "v", sortAsc: "^",
		up: "^", down: "v",
		plusMinus: "+/-", dash: "-",
		// 由低到高大致依字元的墨量遞增；丟包用 X，與延遲柱的形狀明顯不同
		bars: [histLevels]string{"_", ".", ":", "-", "=", "+", "*"},
		loss: "X",
	},
}

// set 回傳此字元集的符號；未知值（不應出現）視為 unicode
func (g glyphMode) set() *glyphSet {
	if g < 0 || g >= glyphModes {
		g = glyphUnicode
	}
	return &glyphSets[g]
}

// glyphModeNamed 回傳具體名稱對應的字元集；auto 應先經 ResolveGlyphs 解析，未解析或未知時為 unicode
func glyphModeNamed(name string) glyphMode {
	if i := slices.Index(glyphModeNames[:], name); i >= 0 {
		return glyphMode(i)
	}
	return glyphUnicode
}

// ResolveGlyphs maps the setting (auto, unicode, ascii) to a concrete glyph set name:
// auto is always unicode; ascii only when chosen explicitly.
func ResolveGlyphs(mode string) string {
	if mode == "" || mode == monitor.DefaultGlyphs {
		return glyphModeNames[glyphUnicode]
	}
	return mode
}

// Glyphs 回傳畫面結束時的字元集名稱，讓切換後的 preset 沿用；m 不是本套件的 model 時回傳空字串
func Glyphs(m tea.Model) string {
	mm, ok := m.(model)
	if !ok {
		return ""
	}
	return mm.glyphs.name()
}
