package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 畫面外框：頂端狀態列、分隔列的群組標題、頁尾
// ---------------------------------------------------------

const (
	appName = "go-deadman"
	// 狀態列與頁尾各項之間的分隔。用 ASCII 的 |：· 屬於東亞寬度不明確的字元，
	// 在部分 Windows／CJK 終端機會畫成 2 格，與其他平台顯示不同、也會讓欄位錯位
	sepDot  = " | "
	minGapW = 2 // 左右兩區之間至少保留的空白
	edgeW   = 1 // 右區結尾保留的空白，與左區開頭的空白對稱
)

// statusLine 是頂端的一行狀態：左側為程式名稱、版本、主機名稱與探測路徑，右側為目標數、
// 有丟包的目標數與失敗數。寬度不夠時先由前往後捨棄右側項目（失敗數最後才捨棄），
// 都放不下時只顯示左側並截斷，標題永遠優先。
func (m model) statusLine(rows []row, probe string) string {
	info := []string{appName}
	for _, v := range []string{m.version, m.hostname, probe} {
		if v != "" {
			info = append(info, v)
		}
	}
	left := " " + info[0]
	if len(info) > 1 {
		left += " " + strings.Join(info[1:], sepDot)
	}

	targets, lossy, down := 0, 0, 0
	for _, r := range rows {
		if r.d.IsSeparator() {
			continue
		}
		targets++
		switch {
		case isDown(r.ds):
			down++
		case r.ds.WindowLossRate() > 0:
			lossy++
		}
	}
	lossSt, downSt := dimStyle, m.pal.normalStyle()
	if lossy > 0 {
		lossSt = warnStyle
	}
	if down > 0 {
		downSt = downStyle.Bold(true)
	}
	right := []styledText{
		{fmt.Sprintf("%d targets", targets), dimStyle},
		{fmt.Sprintf("%d with loss", lossy), lossSt},
		{fmt.Sprintf("%d down", down), downSt},
	}
	// 提示與凍結標記不隨其他項目捨棄（見下方 keep）；提示在前，FROZEN 仍在最後
	keep := 0
	if m.notice != "" {
		right = append(right, styledText{m.notice, warnStyle})
		keep++
	}
	// 凍結時放在最後：寬度不夠時最後才被捨棄，不會讓人誤以為畫面是即時的
	if m.frozen != nil {
		right = append(right, styledText{"FROZEN (z)", warnStyle.Bold(true)})
		keep++
	}
	avail := m.width - lipgloss.Width(left) - minGapW - edgeW
	for len(right) > keep && joinedWidth(right) > avail {
		right = right[1:]
	}
	// 提示與 FROZEN 並存仍放不下時先捨棄提示，凍結標記留到最後
	if m.notice != "" && m.frozen != nil && joinedWidth(right) > avail {
		right = right[1:]
	}
	// 只剩提示或 FROZEN 仍放不下時改截短左側（保留程式名稱）；連名稱加上它們都放不下才省略
	if len(right) > 0 && joinedWidth(right) > avail {
		room := m.width - joinedWidth(right) - minGapW - edgeW
		if room >= lipgloss.Width(" "+appName) {
			left = truncWidth(left, room)
		} else {
			right = nil
		}
	}

	left = truncWidth(left, m.width)
	// 程式名稱用標題樣式，其餘灰色；截斷落在名稱內時整段都是標題樣式
	n := min(len(left), len(" "+appName))
	out := titleStyle.Render(left[:n]) + dimStyle.Render(left[n:])
	if len(right) == 0 {
		return out
	}
	gap := m.width - lipgloss.Width(left) - joinedWidth(right) - edgeW
	return out + strings.Repeat(" ", gap) + joinStyled(right) + " "
}

// styledText 是一段純文字與它的樣式；先以純文字量寬，排定後才上色
type styledText struct {
	text  string
	style lipgloss.Style
}

func joinedWidth(items []styledText) int {
	w := 0
	for i, it := range items {
		if i > 0 {
			w += lipgloss.Width(sepDot)
		}
		w += lipgloss.Width(it.text)
	}
	return w
}

func joinStyled(items []styledText) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = it.style.Render(it.text)
	}
	return strings.Join(parts, dimStyle.Render(sepDot))
}

// separatorLine 畫出分隔列："--- Name" 是群組標題「── Name ───…」（ascii 字元集為 "-- Name ---…"），
// 未命名的 "---" 維持灰色虛線
func separatorLine(label string, width int, g *glyphSet) string {
	head := strings.Repeat(" ", indW) + strings.Repeat(g.hRule, 2) + " "
	headW := lipgloss.Width(head)
	// 名稱後至少留一個空白與一段橫線
	if label = truncWidth(label, width-headW-2); label == "" {
		return dimStyle.Render(truncWidth(strings.Repeat(" ", indW)+strings.Repeat("-", max(width-indW, 0)), width))
	}
	tail := " " + strings.Repeat(g.hRule, width-headW-lipgloss.Width(label)-1)
	return dimStyle.Render(head) + labelStyle.Render(label) + dimStyle.Render(tail)
}

// footerItem 是頁尾的一項；prio 越小越重要，寬度不夠時從 prio 最大的開始捨棄，顯示順序不變。
// key 為 true 的是接在左區按鍵提示後面、可捨棄的提示，其餘在右區。
type footerItem struct {
	text string
	prio int
	key  bool
}

// menuHint 是 preset 選單可用時加在按鍵提示後面的一項；比封包大小以外的設定項重要，空間不夠時先於它們保留
const menuHint = "  o: presets"

// footer 分成左右兩區：左側是按鍵提示，右側（靠右對齊）是目前的設定與捲動、排序狀態。
// 寬度不夠時先捨棄右側較不重要的項目，按鍵提示保留到最後才截斷；完整按鍵清單在說明畫面。
// 等待確認（r、p／P、d 按了一次）時，左側改為醒目的確認提示。
func (m model) footer(probe, rowsInfo string) string {
	g := m.glyphs.set()
	left := " ?: help  q: quit  s: sort  p: size  d: DF  c: colors"
	hint := menuHint
	keySt, alert := dimStyle, false
	switch {
	case m.menu.open:
		left, hint = " "+g.up+g.down+": select  Enter: switch  Esc: close", ""
	case m.help:
		left, hint = " ?/Esc: close help", ""
		if rowsInfo != "" {
			hint = "  " + g.up + g.down + ": scroll"
		}
	case m.confirm.key != "":
		left, hint = " "+m.confirm.prompt, ""
		keySt, alert = warnStyle.Bold(true), true
	case m.menu.list == nil:
		hint = ""
	}

	// 設定的 jitter 只套用在 fallback 的送出間隔，native 時不顯示，避免與 JIT 欄混淆
	interval := intervalLabel(m.cfg)
	if interval != "" && probe != "native" && probe != "-" {
		interval += fmt.Sprintf(" %s%.f%%", g.plusMinus, m.cfg.Jitter*100)
	}
	// 捲動位置與封包設定最重要：後者改變會重設統計，窄畫面也要看得到目前用的是哪個大小
	items := []footerItem{
		{rowsInfo, 0, false},
		{hint, 2, true},
		{"", 3, false},
		{interval, 5, false},
		{probeLabel(m.cfg.Probe()), 1, false},
		{fmt.Sprintf("window %d", monitor.WindowSize), 7, false},
		{"ms", 6, false},
		{m.pal.name(), 4, false},
	}
	if m.sort != sortConfig {
		items[2].text = "Sort: " + m.sort.label(m.loss) + m.sortMarkFor()
	}
	items = slices.DeleteFunc(items, func(it footerItem) bool { return it.text == "" })

	keys, right := footerText(left, items)
	for len(items) > 0 && lipgloss.Width(right) > m.width-lipgloss.Width(keys)-minGapW-edgeW {
		worst := 0
		for i, it := range items {
			if it.prio > items[worst].prio {
				worst = i
			}
		}
		items = slices.Delete(items, worst, worst+1)
		keys, right = footerText(left, items)
	}
	if right == "" {
		return keySt.Render(truncWidth(keys, m.width))
	}
	gap := m.width - lipgloss.Width(keys) - lipgloss.Width(right) - edgeW
	rest := strings.Repeat(" ", gap) + right + " "
	if alert {
		return keySt.Render(keys) + dimStyle.Render(rest)
	}
	return dimStyle.Render(keys + rest)
}

// footerText 回傳左區（按鍵提示加上 key 項）與右區（其餘各項以 sepDot 連接）的文字
func footerText(left string, items []footerItem) (string, string) {
	keys := []string{left}
	var parts []string
	for _, it := range items {
		if it.key {
			keys = append(keys, it.text)
		} else {
			parts = append(parts, it.text)
		}
	}
	return strings.Join(keys, ""), strings.Join(parts, sepDot)
}
