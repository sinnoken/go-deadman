package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// ---------------------------------------------------------
// preset 選單：o 開啟，在儀表板中央疊一個方框；Enter 結束畫面並要求切換 preset
// ---------------------------------------------------------

// PresetInfo 是選單中的一個 preset，資料與 -list-presets 相同
type PresetInfo struct {
	Name        string
	Targets     int
	Description string
}

// WithPresets 啟用 o 的 preset 選單。list 在第一次開啟選單時才呼叫；current 是目前執行中的 preset，
// 以 -config 讀取外部設定檔時為空字串（選單不標記任何項目）。未設定時 o 沒有作用。
func WithPresets(list func() ([]PresetInfo, error), current string) Option {
	return func(m *model) {
		m.menu.list, m.menu.current = list, current
	}
}

// NextPreset 回傳使用者在選單中選定、要切換過去的 preset；m 是畫面結束時的 model。
// 一般的結束（q、Ctrl+C）回傳 false。
func NextPreset(m tea.Model) (string, bool) {
	mm, ok := m.(model)
	if !ok || mm.menu.next == "" {
		return "", false
	}
	return mm.menu.next, true
}

// Palette 回傳畫面結束時的延遲配色名稱（執行中可能已用 c 改變），讓切換後的 preset 沿用；
// m 不是本套件的 model 時回傳空字串
func Palette(m tea.Model) string {
	mm, ok := m.(model)
	if !ok {
		return ""
	}
	return mm.pal.name()
}

type presetMenu struct {
	list    func() ([]PresetInfo, error)
	current string

	loaded bool // 已呼叫過 list；結果在畫面存續期間不變
	items  []PresetInfo
	err    string // list 失敗時顯示的訊息

	open   bool
	cursor int
	offset int    // 第一個可見項目的索引；繪製時依可見列數再修正
	next   string // Enter 選定的 preset
}

const (
	menuTitle  = "Presets"
	menuMinW   = 50 // 畫面比這窄或比 menuMinH 矮時，不畫方框，改用全螢幕清單
	menuMinH   = 12
	menuMargin = 2 // 方框與畫面四邊至少保留的距離，讓狀態列與頁尾露出來
	countW     = 3 // 目標數欄寬
)

var (
	borderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	cursorStyle = lipgloss.NewStyle().Reverse(true).Bold(true)
	fadedStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("240")) // 選單下方變暗的儀表板
)

// openMenu 開啟選單，游標停在目前的 preset（沒有時停在第一項）
func (m *model) openMenu() {
	if m.menu.list == nil {
		return
	}
	if !m.menu.loaded {
		items, err := m.menu.list()
		m.menu.loaded = true
		if err != nil {
			m.menu.err = err.Error()
		} else {
			m.menu.items = items
		}
	}
	m.menu.open = true
	m.menu.cursor = max(slices.IndexFunc(m.menu.items, func(p PresetInfo) bool { return p.Name == m.menu.current }), 0)
	m.menu.offset = 0
}

// menuKey 處理選單開啟時的按鍵；q／Ctrl+C 已在 handleKey 處理，其餘未列出的按鍵一律忽略
func (m model) menuKey(key string) (tea.Model, tea.Cmd) {
	n, page := len(m.menu.items), m.menuRows()
	cur := m.menu.cursor
	switch key {
	case "esc", "o":
		m.menu.open = false
		return m, nil
	case "enter":
		if n == 0 {
			return m, nil
		}
		m.menu.open = false
		if name := m.menu.items[cur].Name; name != m.menu.current {
			// 由 main 停止目前的 worker、載入新 preset 後重新開始畫面
			m.menu.next = name
			return m, tea.Quit
		}
		return m, nil
	case "up", "k":
		cur--
	case "down", "j":
		cur++
	case "pgup", "b":
		cur -= page
	case "pgdown", "f", " ":
		cur += page
	case "home", "g":
		cur = 0
	case "end", "G":
		cur = n - 1
	}
	m.menu.cursor = max(min(cur, n-1), 0)
	m.menu.offset = keepVisible(m.menu.offset, m.menu.cursor, page, n)
	return m, nil
}

// keepVisible 調整捲動位置，讓 cur 落在 rows 列的可見範圍內，且不捲過清單結尾
func keepVisible(off, cur, rows, n int) int {
	off = max(min(off, cur), cur-rows+1)
	return max(min(off, n-rows), 0)
}

// menuBox 回傳方框的寬高（含邊框）；畫面太小時 ok 為 false，改用全螢幕清單
func (m model) menuBox() (w, h int, ok bool) {
	if m.width < menuMinW || m.height < menuMinH {
		return 0, 0, false
	}
	w = min(m.menuNaturalW()+2, m.width-2*menuMargin)
	h = min(max(len(m.menu.items), 1)+2, m.height-2*menuMargin)
	return w, h, true
}

// menuRows 是一頁可顯示的選單項目數
func (m model) menuRows() int {
	if _, h, ok := m.menuBox(); ok {
		return h - 2
	}
	return m.visibleRows()
}

// nameW 是名稱欄寬度：最長的 preset 名稱
func (m model) nameW() int {
	w := 0
	for _, p := range m.menu.items {
		w = max(w, lipgloss.Width(p.Name))
	}
	return w
}

// menuNaturalW 是不截斷時最寬一項的寬度，至少容得下標題
func (m model) menuNaturalW() int {
	w := lipgloss.Width(menuTitle) + 6
	if m.menu.err != "" {
		w = max(w, lipgloss.Width(m.menu.err)+2)
	}
	for _, p := range m.menu.items {
		w = max(w, joinedSegsW(m.itemSegs(p, false, m.nameW())))
	}
	return w
}

// itemSegs 把一項拆成可分別上色的片段：游標、目前標記、名稱、目標數、說明
func (m model) itemSegs(p PresetInfo, cursor bool, nameW int) []styledText {
	ptr, mark := "  ", "  "
	if cursor {
		ptr = "> "
	}
	if p.Name == m.menu.current {
		mark = "* "
	}
	return []styledText{
		{" " + ptr, arrowStyle},
		{mark, arrowStyle},
		{fitWidth(p.Name, nameW), lipgloss.NewStyle()},
		{fmt.Sprintf("  %*d  ", countW, p.Targets), dimStyle},
		{p.Description + " ", dimStyle},
	}
}

func joinedSegsW(segs []styledText) int {
	w := 0
	for _, s := range segs {
		w += lipgloss.Width(s.text)
	}
	return w
}

// renderSegs 依序輸出各片段，總寬恰為 w：超出時截斷，不足時補空白。
// plain 不為 nil 時忽略各片段的樣式，整行套用 plain（游標所在的反白列）。
func renderSegs(segs []styledText, w int, plain *lipgloss.Style) string {
	var b, raw strings.Builder
	avail := w
	for _, s := range segs {
		if avail <= 0 {
			break
		}
		t := s.text
		if lipgloss.Width(t) > avail {
			t = truncWidth(t, avail)
		}
		avail -= lipgloss.Width(t)
		raw.WriteString(t)
		b.WriteString(s.style.Render(t))
	}
	pad := strings.Repeat(" ", max(avail, 0))
	if plain != nil {
		return plain.Render(raw.String() + pad)
	}
	return b.String() + pad
}

// menuLines 回傳最多 rows 行、每行恰為 width 寬的選單項目，以及捲動時的位置提示（例如 "Rows 3-12/22"）
func (m model) menuLines(width, rows int) ([]string, string) {
	if m.menu.err != "" || len(m.menu.items) == 0 {
		msg := m.menu.err
		if msg == "" {
			msg = "no presets"
		}
		return []string{renderSegs([]styledText{{" " + msg, downStyle}}, width, nil)}, ""
	}
	n := len(m.menu.items)
	rows = max(rows, 1)
	off := keepVisible(m.menu.offset, m.menu.cursor, rows, n)
	end := min(off+rows, n)
	nameW := m.nameW()
	out := make([]string, 0, end-off)
	for i := off; i < end; i++ {
		var plain *lipgloss.Style
		if i == m.menu.cursor {
			plain = &cursorStyle
		}
		out = append(out, renderSegs(m.itemSegs(m.menu.items[i], i == m.menu.cursor, nameW), width, plain))
	}
	info := ""
	if off > 0 || end < n {
		info = fmt.Sprintf("Rows %d-%d/%d", off+1, end, n)
	}
	return out, info
}

// boxLines 畫出 w×h 的方框：標題在上框線，捲動時位置提示在下框線
func (m model) boxLines(w, h int) []string {
	inner := w - 2
	g := m.glyphs.set()
	items, info := m.menuLines(inner, h-2)
	rest := inner - lipgloss.Width(g.hRule+" "+menuTitle+" ")
	top := borderStyle.Render(g.topL+g.hRule+" ") + titleStyle.Render(menuTitle) + borderStyle.Render(" "+strings.Repeat(g.hRule, rest)+g.topR)
	bottom := strings.Repeat(g.hRule, inner)
	if info != "" && lipgloss.Width(info)+4 <= inner {
		bottom = strings.Repeat(g.hRule, inner-lipgloss.Width(info)-3) + " " + info + " " + g.hRule
	}
	out := make([]string, 0, h)
	out = append(out, top)
	side := borderStyle.Render(g.vRule)
	for i := range h - 2 {
		line := strings.Repeat(" ", inner)
		if i < len(items) {
			line = items[i]
		}
		out = append(out, side+line+side)
	}
	return append(out, borderStyle.Render(g.bottomL+bottom+g.bottomR))
}

// menuOverlay 把變暗的儀表板補滿整個畫面高度（頁尾留在最後一行），再把方框疊在中央
func (m model) menuOverlay(w, h int) string {
	lines := strings.Split(m.dashboard(false), "\n")
	if pad := m.height - len(lines); pad > 0 {
		lines = slices.Insert(lines, len(lines)-1, make([]string, pad)...)
	}
	for i, l := range lines {
		if l != "" {
			lines[i] = fadedStyle.Render(ansi.Strip(l))
		}
	}
	return strings.Join(overlay(lines, m.boxLines(w, h), (m.width-w)/2, (m.height-h)/2), "\n")
}

const sgrReset = "\x1b[0m"

// overlay 把 box 的每一行蓋在 base 的第 y 行起、第 x 欄的位置，回傳新的各行；base 不會被修改。
// 以 ANSI 感知的方式切割，方框左右兩側的文字與樣式保持原樣；切點落在寬字元（CJK）中間時，
// 該字元以空白取代，讓兩側的欄位不移動。
func overlay(base, box []string, x, y int) []string {
	out := slices.Clone(base)
	for i, b := range box {
		r := y + i
		if r < 0 || r >= len(out) {
			continue
		}
		line, bw := out[r], ansi.StringWidth(b)
		lw := ansi.StringWidth(line)

		left := ansi.Truncate(line, x, "")
		if strings.Contains(left, "\x1b") {
			left += sgrReset // 不讓左側未結束的樣式延續到方框
		}
		left += strings.Repeat(" ", x-ansi.StringWidth(left))

		right := ""
		if cut := x + bw; lw > cut {
			right = ansi.TruncateLeft(line, cut, "")
			if ansi.StringWidth(right) > lw-cut {
				right = " " + ansi.TruncateLeft(line, cut+1, "")
			}
		}
		out[r] = left + b + right
	}
	return out
}
