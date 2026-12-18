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
		{"? / Esc", "Show / close this help (other keys are ignored here)"},
		{"q / Ctrl+C", "Quit"},
		{"Tab", "Cycle name columns: HOSTNAME+ADDRESS, HOSTNAME, ADDRESS"},
		{"l", "Cycle loss column: LOSS50, LOSS, LOST/SNT"},
		{"s / S", sortHelp},
		{"r", "Reset statistics of all targets"},
		{"p / P", "Next / previous probe size (resets statistics)"},
		{"d", "Don't fragment (IPv4): oversized probes fail as FRAG"},
		{"i / I", "Next / previous probe interval (keeps statistics)"},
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

// helpLines 回傳最多 rows 行、每行不超過 width 的說明；按鍵欄在補齊寬度後才上色。
// 放不下全部時，最後一行改為提示還有幾項
func helpLines(width, rows int, g *glyphSet) []string {
	avail := width - indW
	all := helpKeys(g)
	keys := all
	more := ""
	if rows < len(keys) {
		keys = keys[:max(rows-1, 0)]
		more = fmt.Sprintf("... %d more (enlarge the window)", len(all)-len(keys))
	}
	out := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		if avail <= 0 {
			out = append(out, "")
			continue
		}
		key := fitWidth(k[0], min(helpKeyW, avail))
		desc := truncWidth(" "+k[1], avail-lipgloss.Width(key))
		out = append(out, strings.Repeat(" ", indW)+arrowStyle.Render(key)+desc)
	}
	if more != "" {
		out = append(out, dimStyle.Render(truncWidth(strings.Repeat(" ", indW)+more, width)))
	}
	return out
}
