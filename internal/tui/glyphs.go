package tui

import (
	"os"
	"runtime"
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 字元集：畫面上所有非 ASCII 的符號都經由 glyphSet 取得
// ---------------------------------------------------------

// 這些符號（▁…█、─│╭╮╰╯、▼▲、↑↓、±、—）都屬於東亞寬度不明確（Ambiguous）的字元。
// 傳統 Windows 主控台（conhost）在 CJK 代碼頁（932／936／949／950）與預設的 CJK 字型下
// 把它們畫成 2 格，版面卻以 1 格計算（uniseg），整行因此超出寬度而折行、畫面錯位（issue #12）。
// ascii 字元集只用 ASCII，在任何終端機都是 1 格。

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
		hRule: "─", vRule: "│", topL: "╭", topR: "╮", bottomL: "╰", bottomR: "╯",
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

// ResolveGlyphs 把設定值（auto、unicode、ascii）解析成具體的字元集名稱：
// auto 在偵測到會把寬度不明確的字元畫成 2 格的傳統 CJK 主控台時為 ascii，其他情況為 unicode。
// 由 main 在建立畫面前呼叫；tui.New 本身不做偵測，測試因此不受執行環境影響
func ResolveGlyphs(mode string) string {
	if mode == "" || mode == monitor.DefaultGlyphs {
		if legacyCJKConsole() {
			return glyphModeNames[glyphASCII]
		}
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

// 偵測用的替換點：測試以假的作業系統、環境變數與代碼頁驗證判斷邏輯
var (
	hostOS          = runtime.GOOS
	getenv          = os.Getenv
	consoleOutputCP = consoleCP // 平台相關（glyphs_windows.go／glyphs_other.go）；取不到時回傳 0
)

// legacyCJKConsole：Windows 上、不在 Windows Terminal（WT_SESSION）或 VS Code 等會設定 TERM_PROGRAM
// 的終端機中，且主控台輸出代碼頁是日、簡中、韓、繁中（932、936、949、950）時為 true。
// Windows Terminal 把寬度不明確的字元畫成 1 格，不需要改用 ASCII
func legacyCJKConsole() bool {
	if hostOS != "windows" || getenv("WT_SESSION") != "" || getenv("TERM_PROGRAM") != "" {
		return false
	}
	switch consoleOutputCP() {
	case 932, 936, 949, 950:
		return true
	}
	return false
}
