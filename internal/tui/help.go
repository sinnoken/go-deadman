package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// ---------------------------------------------------------
// 說明畫面：以 ? 開關，取代資料列顯示所有按鍵
// ---------------------------------------------------------

const helpKeyW = 22 // 按鍵欄寬度

// helpKeys 回傳說明的每一項；方向鍵與排序標記依字元集而定，項目數與字元集無關
func helpKeys(g *glyphSet) [][2]string {
	sortHelp := fmt.Sprintf("Next / previous sort: none, LOSS %[1]s%[2]s, RTT %[1]s%[2]s, AVG %[1]s%[2]s, JIT %[1]s%[2]s (%[1]s worst first, %[2]s best first)", g.sortDesc, g.sortAsc)
	return [][2]string{
		{"? / Esc", "Show / close this help; the scroll keys below scroll it, other keys are ignored here"},
		{"q / Ctrl+C", "Quit"},
		{"Tab", "Cycle name columns: HOSTNAME+ADDRESS, HOSTNAME, ADDRESS"},
		{"l", "Cycle loss column: LOSS50, LOSS, LOST/SNT"},
		{"s / S", sortHelp},
		{"r", "Reset statistics of all targets; press twice within 2 s (the footer asks first)"},
		{"p / P", "Next / previous probe size, stopping at the ends; press twice (resets statistics)"},
		{"d", "Don't fragment (IPv4): oversized probes fail as FRAG; press twice (resets statistics)"},
		{"i / I", "Next / previous probe interval, stopping at the ends (keeps statistics)"},
		{"c", "Cycle latency colors: relative, classic, colorblind"},
		{"z", "Freeze / resume the display (probing continues); handy for copying or screenshots"},
		{"m", "Mouse capture on / off (off by default so text can be selected); on lets the wheel scroll"},
		{"o", "Switch preset: " + g.up + g.down + " select, Enter switch (statistics restart), Esc close"},
		{g.up + " " + g.down + " / k j", "Scroll one row"},
		{"PgUp PgDn / b f Space", "Scroll one page"},
		{"Home End / g G", "Jump to top / bottom"},
		{"Mouse wheel", "Scroll 3 rows (after m turns mouse capture on)"},
		{"Input method", "Full-width and Zhuyin keys work; while it is composing, keys do not reach the app (switch to English)"},
	}
}

// helpMinDescW 是說明欄至少要有的寬度；按鍵欄之後放不下時，改為按鍵獨佔一行、說明縮排在下方
const helpMinDescW = 20

// helpStackIndent 是窄畫面（按鍵獨佔一行）時說明的縮排
const helpStackIndent = 2

// helpLines 回傳完整的說明，每行不超過 width：說明依寬度斷行，接續行對齊說明欄，不截斷任何文字。
// 按鍵欄在補齊寬度後才上色。行數可能超過畫面，由 helpOff 捲動（issue #24）
func helpLines(width int, g *glyphSet) []string {
	avail := width - indW
	if avail <= 0 {
		return nil
	}
	pad := strings.Repeat(" ", indW)
	keyW := min(helpKeyW, avail)
	descW := avail - keyW - 1
	stacked := descW < helpMinDescW
	indent := 0
	if stacked {
		indent = min(helpStackIndent, avail-1)
		descW = avail - indent
	}
	var out []string
	for _, k := range helpKeys(g) {
		desc := wrapText(k[1], descW)
		if stacked {
			for _, line := range wrapText(k[0], avail) {
				out = append(out, pad+arrowStyle.Render(line))
			}
			for _, line := range desc {
				out = append(out, pad+strings.Repeat(" ", indent)+line)
			}
			continue
		}
		cont := strings.Repeat(" ", keyW)
		for i, line := range desc {
			if i == 0 {
				out = append(out, pad+arrowStyle.Render(fitWidth(k[0], keyW))+" "+line)
			} else {
				out = append(out, pad+cont+" "+line)
			}
		}
	}
	return out
}

// helpLineCount 是目前寬度下說明的總行數
func (m model) helpLineCount() int {
	return len(helpLines(m.width, m.glyphs.set()))
}

// clampHelp 把說明的捲動位置限制在 0 到最後一頁的開頭之間
func (m model) clampHelp(off int) int {
	return max(min(off, m.helpLineCount()-m.visibleRows()), 0)
}

// wrapText 以空白斷行，每行不超過 width 格（width < 1 視為 1）；比 width 長的單字硬切。
// 至少回傳一行，讓沒有說明的項目也有按鍵那一行
func wrapText(s string, width int) []string {
	width = max(width, 1)
	var lines []string
	line := ""
	for _, word := range strings.Fields(s) {
		for lipgloss.Width(word) > width {
			if line != "" {
				lines = append(lines, line)
				line = ""
			}
			head := widthPrefix(word, width)
			lines = append(lines, head)
			word = word[len(head):]
		}
		switch {
		case word == "":
		case line == "":
			line = word
		case lipgloss.Width(line)+1+lipgloss.Width(word) <= width:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" || len(lines) == 0 {
		lines = append(lines, line)
	}
	return lines
}

// widthPrefix 回傳 s 開頭不超過 width 格的最長前綴；第一個字元就超過時仍回傳它，避免呼叫端無窮迴圈
func widthPrefix(s string, width int) string {
	w := 0
	for i, r := range s {
		rw := lipgloss.Width(string(r))
		if i > 0 && w+rw > width {
			return s[:i]
		}
		w += rw
	}
	return s
}
