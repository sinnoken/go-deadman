package tui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/rivo/uniseg"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 依終端字元格寬度排版
// ---------------------------------------------------------

const (
	indW     = 2  // 列首指示符號
	lossW    = 5  // formatLoss 的最長輸出
	lossCntW = 11 // 次數模式："99999/99999"
	numW     = 6  // fmtMs 的最長輸出
	colMin   = 8
	colMid   = 20
	colMax   = 30
	histMin  = 10
	histGapW = 2
)

// colMode 決定名稱與位址要顯示哪幾欄，以 Tab 循環切換
type colMode int

const (
	colsBoth colMode = iota // HOSTNAME 與 ADDRESS 兩欄
	colsName                // 只顯示 HOSTNAME
	colsAddr                // 只顯示 ADDRESS（佔用名稱欄的位置）
	colModes
)

// label 是第一欄的表頭
func (c colMode) label() string {
	if c == colsAddr {
		return "ADDRESS"
	}
	return "HOSTNAME"
}

// layout 描述各欄位寬度；0 / false 表示隱藏
type layout struct {
	name, addr, loss int
	avg, jit         bool
	hist             int
}

// computeLayout 依優先順序配置欄位：第一欄與 RTT 一定保留，
// 接著依序是 LOSS（寬度 lossW）、ADDRESS（僅 colsBoth）、AVG、JIT，剩餘空間給 HISTORY，
// 名稱欄則在空間充裕時加寬。整列寬度不會超過 width。
// colsName／colsAddr 只有一欄，第一欄放名稱或位址，ADDRESS 欄不配置。
func computeLayout(width int, cols colMode, lossW int) layout {
	var l layout
	free := width - indW - (1 + numW)
	l.name = max(min(free, colMin), 1)
	free -= l.name

	take := func(w int) bool {
		if free >= w {
			free -= w
			return true
		}
		return false
	}
	grow := func(col *int, to int) {
		if *col == 0 {
			return
		}
		if g := min(free, to-*col); g > 0 {
			*col += g
			free -= g
		}
	}

	if take(1 + lossW) {
		l.loss = lossW
	}
	if cols == colsBoth && take(1+colMin) {
		l.addr = colMin
	}
	l.avg = take(1 + numW)
	l.jit = take(1 + numW)

	grow(&l.name, colMid)
	grow(&l.addr, colMid)
	if free >= histGapW+histMin {
		l.hist = min(free-histGapW, monitor.HistSize)
		free -= histGapW + l.hist
	}
	grow(&l.name, colMax)
	grow(&l.addr, colMax)
	return l
}

type rowCells struct {
	name, addr, loss, rtt, avg, jit string
	lossStyle, rttStyle             *lipgloss.Style // nil 表示不上色
}

// styled 在補齊寬度之後才上色，避免 ANSI 碼影響截斷與對齊
func styled(s string, st *lipgloss.Style) string {
	if st == nil {
		return s
	}
	return st.Render(s)
}

// render 組出不含指示符號與 HISTORY 的欄位部分
func (l layout) render(c rowCells) string {
	var b strings.Builder
	b.WriteString(fitWidth(c.name, l.name))
	if l.addr > 0 {
		b.WriteString(" " + fitWidth(c.addr, l.addr))
	}
	if l.loss > 0 {
		b.WriteString(" " + styled(padLeft(c.loss, l.loss), c.lossStyle))
	}
	b.WriteString(" " + styled(padLeft(c.rtt, numW), c.rttStyle))
	if l.avg {
		b.WriteString(" " + padLeft(c.avg, numW))
	}
	if l.jit {
		b.WriteString(" " + padLeft(c.jit, numW))
	}
	return b.String()
}

// truncWidth 依顯示寬度截斷（CJK 字元佔 2 格），超出時以 ".." 結尾。
// 以字素（grapheme）為單位計算：emoji 加變體選擇符（如 ☺️）或 ZWJ 序列要整組量寬，
// 逐 rune 加總會低估寬度而超出欄位
func truncWidth(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = sanitize(s)
	if lipgloss.Width(s) <= w {
		return s
	}
	tail := ".."
	if w < 3 {
		tail = ""
	}
	limit := w - len(tail)
	var b strings.Builder
	cur := 0
	for g := uniseg.NewGraphemes(s); g.Next(); {
		cluster := g.Str()
		cw := lipgloss.Width(cluster)
		if cur+cw > limit {
			break
		}
		b.WriteString(cluster)
		cur += cw
	}
	return b.String() + tail
}

// sanitize 把控制字元（含 ESC）換成 '?'：名稱可能來自 YAML（例如 "\e[2J"），
// 直接輸出會注入終端控制序列，也會讓寬度計算失準。只用於尚未上色的純文字。
func sanitize(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

func fitWidth(s string, w int) string {
	s = truncWidth(s, w)
	return s + strings.Repeat(" ", max(w-lipgloss.Width(s), 0))
}

func padLeft(s string, w int) string {
	s = truncWidth(s, w)
	return strings.Repeat(" ", max(w-lipgloss.Width(s), 0)) + s
}
