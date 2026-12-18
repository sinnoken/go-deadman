package tui

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// r：重設統計
// ---------------------------------------------------------

func TestResetKeyClearsStats(t *testing.T) {
	m := testModel(t, 120)
	now := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return now }
	d := m.cfg.Devices
	next, _ := m.Update(dataMsg{})
	m = next.(model)
	if m.flashFor(d[1], now) != flashDown {
		t.Fatalf("precondition: d[1] should be flashing: %+v", m.flashes)
	}

	m = pressTwice(m, "r")
	for _, i := range []int{0, 1} {
		ds := d[i].Snapshot()
		if ds.Snt != 0 || ds.Loss != 0 || ds.HistCount != 0 || ds.HasRTT || ds.HasJitter || ds.LastRTT != 0 {
			t.Errorf("d[%d] not reset: %+v", i, ds)
		}
		if ds.Name == "" || ds.IP == "" {
			t.Errorf("d[%d] lost its name/IP: %q %q", i, ds.Name, ds.IP)
		}
	}
	if ds := d[3].Snapshot(); !ds.DNSFail {
		t.Error("reset should keep the DNS failure state")
	}
	if len(m.flashes) != 0 {
		t.Errorf("reset should end running flashes: %+v", m.flashes)
	}
	v := m.View()
	if strings.Contains(v, "FAIL ") || strings.Contains(v, "12346") {
		t.Errorf("reset view still shows old results:\n%s", v)
	}
	for i, line := range strings.Split(v, "\n") {
		if w := lipgloss.Width(line); w > m.width {
			t.Fatalf("line %d is %d cells", i, w)
		}
	}

	// 重設後：仍失敗的目標（DNS 失敗、d[1] 再次失敗）不會因重設而再閃一次
	d[1].UpdateStats(0, false, false)
	next, _ = m.Update(dataMsg{})
	m = next.(model)
	if len(m.flashes) != 0 {
		t.Errorf("unchanged states after reset should not flash: %+v", m.flashes)
	}
	// 真正的狀態改變仍然閃爍
	d[1].UpdateStats(5, true, false)
	next, _ = m.Update(dataMsg{})
	if next.(model).flashFor(d[1], now) != flashUp {
		t.Error("recovery after reset should still flash")
	}
}

// ---------------------------------------------------------
// s：排序
// ---------------------------------------------------------

func sortModel(t *testing.T) model {
	t.Helper()
	cfg, err := monitor.LoadConfig([]byte(`
devices:
  - name: alpha
    ip: "192.0.2.1"
  - name: "---"
  - name: bravo
    ip: "192.0.2.2"
  - name: charlie
    ip: "192.0.2.3"
  - name: delta
    ip: "192.0.2.4"
`))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices
	probe := func(dev *monitor.Device, lost int, rtt float64) {
		for range lost {
			dev.UpdateStats(0, false, true)
		}
		for range 10 - lost {
			dev.UpdateStats(rtt, true, true)
		}
	}
	probe(d[0], 0, 20) // alpha：無丟包、20ms
	probe(d[2], 1, 5)  // bravo：10%、5ms
	probe(d[3], 1, 50) // charlie：10%、50ms（與 bravo 同丟包率，RTT 較高排前）
	// delta：尚無結果（無 RTT，視為最差）
	return model{cfg: cfg, width: 120, height: 20, hostname: "h", version: "v"}
}

// order 回傳 names 在畫面中出現的順序
func order(t *testing.T, v string, names ...string) []string {
	t.Helper()
	type pos struct {
		name string
		at   int
	}
	var ps []pos
	for _, n := range names {
		at := strings.Index(v, n)
		if at < 0 {
			t.Fatalf("%q not in view:\n%s", n, v)
		}
		ps = append(ps, pos{n, at})
	}
	for i := range ps {
		for j := i + 1; j < len(ps); j++ {
			if ps[j].at < ps[i].at {
				ps[i], ps[j] = ps[j], ps[i]
			}
		}
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.name
	}
	return out
}

func TestSortKeyCycles(t *testing.T) {
	m := sortModel(t)
	names := []string{"alpha", "bravo", "charlie", "delta"}
	cases := []struct {
		sort   sortMode
		want   string
		header string
		footer string
	}{
		{sortConfig, "alpha bravo charlie delta", "", ""},
		{sortLoss, "charlie bravo delta alpha", "LOSS50▼", "Sort: LOSS50▼"},
		{sortRTT, "delta charlie alpha bravo", "RTT▼", "Sort: RTT▼"},
	}
	for _, c := range cases {
		if m.sort != c.sort {
			t.Fatalf("sort = %d, want %d", m.sort, c.sort)
		}
		v := m.View()
		if got := strings.Join(order(t, v, names...), " "); got != c.want {
			t.Errorf("sort %d: order %q, want %q", c.sort, got, c.want)
		}
		hasSep := strings.Contains(v, "-----")
		if hasSep != (c.sort == sortConfig) {
			t.Errorf("sort %d: separator shown = %v", c.sort, hasSep)
		}
		if c.header == "" {
			if strings.Contains(v, uni.sortDesc) || strings.Contains(v, "Sort:") {
				t.Errorf("config order should not mark a column:\n%s", v)
			}
		} else if !strings.Contains(v, c.header) || !strings.Contains(v, c.footer) {
			t.Errorf("sort %d: want %q and %q:\n%s", c.sort, c.header, c.footer, v)
		}
		// 每欄都有 ▼、▲ 兩個狀態；這裡只看 ▼，▲ 由 keys_test.go 的 TestSortCycle 涵蓋
		m = press(m, "s")
		if m.sortAsc {
			m = press(m, "s")
		}
	}
	// RTT 之後還有 AVG、JIT 的 ▼▲，再回到設定順序
	for range 6 {
		if m.sort == sortConfig {
			break
		}
		m = press(m, "s")
	}
	if m.sort != sortConfig {
		t.Error("s should cycle back to config order")
	}
	// 排序只影響畫面，不重排設定
	if m.cfg.Devices[0].Name != "alpha" || !m.cfg.Devices[1].IsSeparator() {
		t.Error("sorting must not reorder cfg.Devices")
	}
}

func TestSortLossFollowsLossMode(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte("devices:\n  - name: old-loss\n    ip: \"192.0.2.1\"\n  - name: new-loss\n    ip: \"192.0.2.2\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	old, recent := cfg.Devices[0], cfg.Devices[1]
	// old-loss：前 50 筆全掉、後 50 筆全通 → 累計 50%、最近 50 筆 0%
	for i := range 100 {
		old.UpdateStats(5, i >= 50, true)
	}
	// new-loss：90 筆通、最後 10 筆掉 → 累計 10%、最近 50 筆 20%；最後一筆成功以免算成失敗列
	for i := range 101 {
		recent.UpdateStats(5, i < 90 || i == 100, true)
	}
	m := model{cfg: cfg, width: 120, height: 20, sort: sortLoss}
	if got := order(t, m.View(), "old-loss", "new-loss"); got[0] != "new-loss" {
		t.Errorf("LOSS50 sort: %v", got)
	}
	m.loss = lossTotal
	if got := order(t, m.View(), "old-loss", "new-loss"); got[0] != "old-loss" {
		t.Errorf("LOSS sort: %v", got)
	}
	m.loss = lossCount // 次數模式以累計丟包率排序
	if got := order(t, m.View(), "old-loss", "new-loss"); got[0] != "old-loss" {
		t.Errorf("LOST/SNT sort: %v", got)
	}
	if v := m.View(); !strings.Contains(v, "LOST/SNT▼") {
		t.Errorf("counts header should carry the marker:\n%s", v)
	}
}

func TestSortKeepsOffsetValid(t *testing.T) {
	m := presetModel(t, 120, 20)
	m = press(m, "end")
	if m.offset == 0 {
		t.Fatal("precondition: should be scrolled")
	}
	m = press(m, "s")
	if m.offset != 0 {
		t.Errorf("changing the sort should return to the top, offset %d", m.offset)
	}
	targets := m.rowCount()
	if targets >= len(m.cfg.Devices) {
		t.Fatalf("sorted rows %d should exclude separators (%d)", targets, len(m.cfg.Devices))
	}
	m = press(m, "end")
	if want := targets - m.visibleRows(); m.offset != want {
		t.Errorf("end while sorted: offset %d, want %d", m.offset, want)
	}
	if v := m.View(); !strings.Contains(v, "/"+strconv.Itoa(targets)+" ") {
		t.Errorf("footer should count only targets:\n%s", v)
	}
	// 回到設定順序（列數變多）與視窗放大（列數變少）時 offset 都要有效
	m.sort = sortConfig
	m.offset = len(m.cfg.Devices) + 10
	if n := strings.Count(m.View(), "\n") + 1; n > m.height {
		t.Errorf("stale offset: %d lines", n)
	}
	m.sort = sortRTT
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 80})
	if got := next.(model).offset; got != 0 {
		t.Errorf("tall window: offset %d", got)
	}
}

func TestCompareRTT(t *testing.T) {
	failed := snapshotOf(5, -1)
	slow, fast := snapshotOf(300), snapshotOf(3)
	none := monitor.Snapshot{}
	cases := []struct {
		a, b monitor.Snapshot
		want int
	}{
		{failed, slow, -1}, {slow, failed, 1}, {failed, none, 0},
		{slow, fast, -1}, {fast, slow, 1}, {fast, fast, 0},
	}
	for i, c := range cases {
		if got := compareRTT(c.a, c.b); got != c.want {
			t.Errorf("case %d: compareRTT = %d, want %d", i, got, c.want)
		}
	}
	if sortConfig.label(lossWindow) != "config" || sortRTT.label(lossTotal) != "RTT" || sortLoss.label(lossTotal) != "LOSS" {
		t.Error("sort labels")
	}
}

// ---------------------------------------------------------
// ?：說明畫面
// ---------------------------------------------------------

func TestHelpToggle(t *testing.T) {
	m := testModel(t, 120)
	before := m.cfg.Devices[0].Snapshot().Snt
	m = press(m, "?")
	if !m.help {
		t.Fatal("? should open help")
	}
	v := m.View()
	for _, want := range []string{"KEYS", "Mouse wheel", "Reset statistics", "?/Esc: close help", "p / P", "Don't fragment (IPv4): oversized probes fail as FRAG"} {
		if !strings.Contains(v, want) {
			t.Errorf("help view lacks %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "HiNet") || strings.Contains(v, "a-very-long") {
		t.Errorf("help should replace the target rows:\n%s", v)
	}

	// 說明開啟時其他按鍵與滾輪一律忽略
	for _, k := range []string{"tab", "l", "s", "r", "j", "end", "p", "P", "d"} {
		m = press(m, k)
	}
	if o := m.cfg.Probe(); o != (monitor.ProbeOptions{Size: monitor.DefaultSize}) {
		t.Errorf("p/P/d must not change the probe while help is open: %+v", o)
	}
	next, _ := m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress})
	m = next.(model)
	if m.cols != colsBoth || m.loss != lossWindow || m.sort != sortConfig || m.offset != 0 || !m.help {
		t.Errorf("keys should be ignored while help is open: %+v", m)
	}
	if m.cfg.Devices[0].Snapshot().Snt != before {
		t.Error("r must not reset while help is open")
	}
	if _, cmd := m.Update(runes("q")); count[tea.QuitMsg](collect(cmd)) != 1 {
		t.Error("q should still quit from help")
	}

	if press(m, "?").help {
		t.Error("? should close help")
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if next.(model).help {
		t.Error("Esc should close help")
	}
	// Esc 在一般畫面沒有作用
	if next, _ := testModel(t, 120).Update(tea.KeyMsg{Type: tea.KeyEsc}); next.(model).help {
		t.Error("Esc outside help should do nothing")
	}
}

func TestHelpLinesFit(t *testing.T) {
	for _, g := range []*glyphSet{uni, asc} {
		for width := 1; width <= 200; width++ {
			lines := helpLines(width, g)
			if width > indW && len(lines) < len(helpKeys(g)) {
				t.Fatalf("width %d: %d lines for %d keys", width, len(lines), len(helpKeys(g)))
			}
			var text strings.Builder
			for _, l := range lines {
				if w := lipgloss.Width(l); w > width {
					t.Fatalf("width %d: %q is %d cells", width, l, w)
				}
				// 不截斷：說明斷行而不是以 .. 結尾（issue #24）
				if strings.Contains(l, "..") {
					t.Fatalf("width %d: truncated help line %q", width, l)
				}
				text.WriteString(ansi.Strip(l) + "\n")
			}
			if width < 30 {
				continue // 極窄時長單字會被硬切
			}
			// 每一項的按鍵與完整說明都在（空白正規化後連續出現）
			all := strings.Join(strings.Fields(text.String()), " ")
			for _, k := range helpKeys(g) {
				for _, part := range k {
					if want := strings.Join(strings.Fields(part), " "); !strings.Contains(all, want) {
						t.Fatalf("width %d: help lacks %q", width, want)
					}
				}
			}
		}
	}
	// 寬畫面：按鍵欄之後接說明；80 欄時長說明斷成數行，接續行對齊說明欄
	lines := helpLines(80, uni)
	cont := 0
	for _, l := range lines {
		if strings.HasPrefix(l, strings.Repeat(" ", indW+helpKeyW+1)) {
			cont++
		}
	}
	if cont == 0 || len(lines) <= len(helpKeys(uni)) {
		t.Errorf("80 columns should wrap long descriptions onto continuation lines: %q", lines)
	}
	if wrapText("", 10) == nil || len(wrapText("abcdefghij", 3)) != 4 || wrapText("中文", 1)[0] != "中" {
		t.Error("wrapText edge cases")
	}
}

// 80x24 時說明可捲動到每一行，頁尾顯示位置與捲動提示（issue #24）
func TestHelpScrolls(t *testing.T) {
	m := presetModel(t, 80, 24)
	m = press(m, "?")
	all := helpLines(80, m.glyphs.set())
	rows := m.visibleRows()
	if len(all) <= rows {
		t.Fatalf("precondition: help (%d lines) should not fit %d rows", len(all), rows)
	}
	body := func(m model) []string {
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) > 24 {
			t.Fatalf("view is %d lines", len(lines))
		}
		for i, l := range lines {
			if w := lipgloss.Width(l); w > 80 {
				t.Fatalf("line %d is %d cells", i, w)
			}
		}
		return lines[3 : len(lines)-2]
	}
	if f := footerOf(m.View()); !strings.Contains(f, fmt.Sprintf("Lines 1-%d/%d", rows, len(all))) || !strings.Contains(f, "↑↓: scroll") {
		t.Errorf("footer should show the help position and the scroll hint: %q", f)
	}
	seen := map[string]bool{}
	for range len(all) {
		for _, l := range body(m) {
			seen[l] = true
		}
		m = press(m, "down")
	}
	for _, l := range all {
		if !seen[l] {
			t.Errorf("line never shown while scrolling: %q", l)
		}
	}
	last := m.clampHelp(len(all))
	if m.helpOff != last || !slices.Equal(body(m), all[last:]) {
		t.Errorf("down should stop at the last page: off %d", m.helpOff)
	}
	if f := footerOf(m.View()); !strings.Contains(f, fmt.Sprintf("Lines %d-%d/%d", last+1, len(all), len(all))) {
		t.Errorf("footer at the end: %q", f)
	}
	for _, c := range []struct {
		key  string
		from int
		want int
	}{
		{"home", last, 0}, {"g", last, 0}, {"end", 0, last}, {"G", 0, last},
		{"pgdown", 0, min(rows, last)}, {"f", 0, min(rows, last)}, {" ", 0, min(rows, last)},
		{"b", last, max(last-rows, 0)}, {"up", 1, 0}, {"k", 1, 0}, {"j", 0, 1}, {"up", 0, 0},
	} {
		h := m
		h.helpOff = c.from
		if got := press(h, c.key).helpOff; got != c.want {
			t.Errorf("%q from %d: offset %d, want %d", c.key, c.from, got, c.want)
		}
	}
	// 滾輪捲動說明，不動資料列
	next, _ := m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
	if h := next.(model); h.helpOff != last-wheelRows || h.offset != 0 {
		t.Errorf("wheel up in help: help %d rows %d", h.helpOff, h.offset)
	}
	// 關閉再開啟回到頂端；放大視窗時位置跟著修正
	if h := press(press(m, "?"), "?"); h.helpOff != 0 {
		t.Errorf("reopened help should start at the top: %d", h.helpOff)
	}
	next, _ = m.Update(tea.WindowSizeMsg{Width: 200, Height: 80})
	big := next.(model)
	if v := big.View(); !strings.Contains(v, "KEYS") || strings.Contains(footerOf(v), "Lines") || !strings.Contains(v, "Quit") {
		t.Errorf("a window that fits the whole help should not scroll:\n%s", v)
	}
}

func TestFooterKeyHintsFirst(t *testing.T) {
	const keys = " ?: help  q: quit  s: sort  p: size  d: DF  c: colors"
	for width := 20; width <= 200; width++ {
		m := presetModel(t, width, 20) // 需要捲動，頁尾最長
		m.sort = sortLoss
		footer := footerOf(m.View())
		if w := lipgloss.Width(footer); w > width {
			t.Fatalf("width %d: footer is %d cells: %q", width, w, footer)
		}
		// 按鍵提示在左區開頭，窄畫面時最後才被截斷
		if !strings.HasPrefix(footer, " ?: help") {
			t.Errorf("width %d: footer lost the help hint: %q", width, footer)
		}
		if width >= lipgloss.Width(keys) && !strings.HasPrefix(footer, keys) {
			t.Errorf("width %d: footer should start with all key hints: %q", width, footer)
		}
		// 右區靠右對齊：有設定項時頁尾剛好填滿寬度並以一個空白結尾
		if strings.Contains(footer, "Rows ") && (lipgloss.Width(footer) != width || !strings.HasSuffix(footer, " ")) {
			t.Errorf("width %d: settings should be right-aligned: %q", width, footer)
		}
	}
	m := presetModel(t, 140, 20)
	m.sort = sortLoss
	n := m.rowCount()
	full := fmt.Sprintf("Rows 1-%d/%d | Sort: LOSS50▼ | 1s | 56B | window 50 | ms | relative ", m.visibleRows(), n)
	if f := footerOf(m.View()); !strings.HasSuffix(f, full) || !strings.HasPrefix(f, keys+"  ") {
		t.Errorf("wide footer = %q, want keys and %q", f, full)
	}
	// 80 欄：按鍵提示完整，右區依重要性保留捲動位置與封包大小，其餘依序捨棄
	m.width = 80
	if f, want := footerOf(m.View()), fmt.Sprintf("Rows 1-%d/%d | 56B ", m.visibleRows(), n); !strings.HasPrefix(f, keys) || !strings.HasSuffix(f, want) {
		t.Errorf("80-column footer = %q, want suffix %q", f, want)
	}
	// 說明畫面：只有關閉與捲動提示；右側是說明的捲動位置，不顯示 Rows
	m.help = true
	if f := footerOf(m.View()); !strings.HasPrefix(f, " ?/Esc: close help  ↑↓: scroll") || strings.Contains(f, "Rows") || !strings.Contains(f, fmt.Sprintf("Lines 1-%d/", m.visibleRows())) {
		t.Errorf("help footer = %q", f)
	}
}

func TestFooterDropsLeastImportantFirst(t *testing.T) {
	m := testModel(t, 200) // 不需捲動：沒有 Rows
	m.sort = sortRTT
	m.pal = palColorblind
	want := []string{
		"Sort: RTT▼ | 1s ±10% | 56B | window 50 | ms | colorblind",
		"Sort: RTT▼ | 1s ±10% | 56B | ms | colorblind",
		"Sort: RTT▼ | 1s ±10% | 56B | colorblind",
		"Sort: RTT▼ | 56B | colorblind",
		"Sort: RTT▼ | 56B",
		"56B",
	}
	seen := map[string]bool{}
	for width := 200; width >= 20; width-- {
		m.width = width
		f := strings.TrimSpace(footerOf(m.View()))
		if i := strings.LastIndex(f, "  "); i >= 0 {
			seen[strings.TrimSpace(f[i:])] = true
		}
	}
	for _, w := range want {
		if !seen[w] {
			t.Errorf("never showed %q; saw %v", w, seen)
		}
	}
}

// ---------------------------------------------------------
// 滑鼠滾輪
// ---------------------------------------------------------

func TestMouseWheelScrolls(t *testing.T) {
	m := presetModel(t, 120, 20)
	wheel := func(b tea.MouseButton) {
		t.Helper()
		next, cmd := m.Update(tea.MouseMsg{Button: b, Action: tea.MouseActionPress})
		if cmd != nil {
			t.Errorf("wheel should not return a command")
		}
		m = next.(model)
	}
	wheel(tea.MouseButtonWheelDown)
	wheel(tea.MouseButtonWheelDown)
	if m.offset != 2*wheelRows {
		t.Errorf("two notches down: offset %d", m.offset)
	}
	wheel(tea.MouseButtonWheelUp)
	if m.offset != wheelRows {
		t.Errorf("one notch up: offset %d", m.offset)
	}
	wheel(tea.MouseButtonWheelLeft) // 其他滑鼠事件不動
	wheel(tea.MouseButtonLeft)
	if m.offset != wheelRows {
		t.Errorf("non-wheel events should not scroll: offset %d", m.offset)
	}
	wheel(tea.MouseButtonWheelUp)
	wheel(tea.MouseButtonWheelUp)
	if m.offset != 0 {
		t.Errorf("wheel up should clamp at 0: %d", m.offset)
	}
	last := m.clampOffset(len(m.cfg.Devices))
	for range 20 {
		wheel(tea.MouseButtonWheelDown)
	}
	if m.offset != last {
		t.Errorf("wheel down should clamp at %d: %d", last, m.offset)
	}
}

// ---------------------------------------------------------
// 等待第一筆結果的轉圈動畫
// ---------------------------------------------------------

func TestSpinnerTicksOnlyWhilePending(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte("devices:\n  - name: a\n    ip: \"192.0.2.1\"\n  - name: \"---\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices[0]
	if !pending(d.Snapshot()) {
		t.Fatal("precondition: target should await its first result")
	}

	// New 依目前狀態決定是否動畫，Init 與之一致
	nm := New(cfg, "h", "v").(model)
	if !nm.spinning || count[spinMsg](collect(nm.Init())) != 1 {
		t.Error("New/Init should start the spinner while a target is pending")
	}

	var m tea.Model = model{cfg: cfg, width: 80, height: 20}
	m, cmd := m.Update(dataMsg{})
	if count[spinMsg](collect(cmd)) != 1 || !m.(model).spinning {
		t.Fatal("dataMsg with a pending target should start the spinner")
	}
	// 已在動畫中：不再排第二條 tick 鏈
	m, cmd = m.Update(dataMsg{})
	if count[spinMsg](collect(cmd)) != 0 {
		t.Error("a running spinner should not be scheduled twice")
	}
	frame := m.(model).spinFrame
	m, cmd = m.Update(spinMsg{})
	if m.(model).spinFrame != (frame+1)%len(spinFrames) || count[spinMsg](collect(cmd)) != 1 {
		t.Error("spinMsg should advance and schedule the next frame")
	}

	// 第一筆結果到達：下一個 spinMsg 停止動畫，之後的 dataMsg 也不再排程
	d.UpdateStats(5, true, true)
	m, cmd = m.Update(spinMsg{})
	if cmd != nil || m.(model).spinning {
		t.Error("spinner should stop once no target is pending")
	}
	_, cmd = m.Update(dataMsg{})
	if count[spinMsg](collect(cmd)) != 0 {
		t.Error("no pending target: dataMsg must not schedule spinner ticks")
	}
	if New(cfg, "h", "v").(model).spinning {
		t.Error("New should not spin without pending targets")
	}
}

func TestSpinnerStopsWhileFrozen(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte("devices:\n  - name: a\n    ip: \"192.0.2.1\"\n  - name: b\n    ip: \"192.0.2.2\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	a, b := cfg.Devices[0], cfg.Devices[1]
	var m tea.Model = model{cfg: cfg, width: 80, height: 20}
	m, cmd := m.Update(dataMsg{})
	if count[spinMsg](collect(cmd)) != 1 || !m.(model).spinning {
		t.Fatal("precondition: spinner should run while targets are pending")
	}

	// 凍結：已排出的 spinMsg 到達時不推進影格、不排下一格
	m, _ = m.Update(runes("z"))
	frame := m.(model).spinFrame
	view := m.View()
	m, cmd = m.Update(spinMsg{})
	if cmd != nil || m.(model).spinning || m.(model).spinFrame != frame {
		t.Fatalf("frozen: spinMsg should stop the chain (cmd=%v spinning=%v frame=%d)", cmd != nil, m.(model).spinning, m.(model).spinFrame)
	}
	if m.View() != view {
		t.Error("frozen view changed after a spinMsg")
	}
	// 凍結中的資料更新也不重新開始動畫
	m, cmd = m.Update(dataMsg{})
	if count[spinMsg](collect(cmd)) != 0 || m.(model).spinning {
		t.Error("frozen: dataMsg must not restart the spinner")
	}

	// 解除凍結：仍有等待中的目標，動畫恢復
	m, cmd = m.Update(runes("z"))
	if count[spinMsg](collect(cmd)) != 1 || !m.(model).spinning {
		t.Fatal("unfreeze with pending targets should restart the spinner")
	}
	m, cmd = m.Update(spinMsg{})
	if m.(model).spinFrame != (frame+1)%len(spinFrames) || count[spinMsg](collect(cmd)) != 1 {
		t.Error("spinner should advance again after unfreeze")
	}

	// 凍結期間目標都有了結果：解除凍結時不再開始動畫
	m, _ = m.Update(runes("z"))
	m, _ = m.Update(spinMsg{})
	a.UpdateStats(5, true, true)
	b.UpdateStats(5, true, true)
	m, cmd = m.Update(runes("z"))
	if cmd != nil || m.(model).spinning {
		t.Error("unfreeze without pending targets should not start the spinner")
	}
}

func TestRowIndicator(t *testing.T) {
	for frame := range 2 * len(spinFrames) {
		got := rowIndicator(monitor.Snapshot{Loading: true}, frame)
		if got != spinFrames[frame%len(spinFrames)]+" " {
			t.Errorf("frame %d: %q", frame, got)
		}
	}
	if got := rowIndicator(monitor.Snapshot{DNSFail: true}, 1); got != "  " {
		t.Errorf("DNS failure should stay static: %q", got)
	}
	if got := rowIndicator(monitor.Snapshot{Loading: true, DNSFail: true}, 1); got != "> " {
		t.Errorf("DNS failure while loading should not spin: %q", got)
	}
	if got := rowIndicator(monitor.Snapshot{Loading: true, Snt: 3}, 1); got != "> " {
		t.Errorf("a fallback probe in flight keeps the static arrow: %q", got)
	}
	if got := rowIndicator(monitor.Snapshot{Snt: 3}, 1); got != "  " {
		t.Errorf("idle row: %q", got)
	}

	// 畫面上等待中的列顯示目前影格
	m := presetModel(t, 120, 20)
	m.spinFrame = 1
	if v := m.View(); !strings.Contains(v, "\n"+spinFrames[1]+" ") {
		t.Errorf("pending rows should show the spinner:\n%s", v)
	}
}

// ---------------------------------------------------------
// Fuzz：格式化輸出的寬度與丟包規則
// ---------------------------------------------------------

func FuzzFormatLoss(f *testing.F) {
	for _, r := range []float64{0, 1e-9, 0.05, 0.1, 9.99, 10, 99.99, 100, 100.5, -1, math.NaN(), math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64, math.Nextafter(100, 0)} {
		f.Add(r)
	}
	f.Fuzz(func(t *testing.T, rate float64) {
		got := formatLoss(rate)
		if lipgloss.Width(got) > lossW || len(got) > lossW {
			t.Fatalf("formatLoss(%v) = %q exceeds %d", rate, got, lossW)
		}
		switch {
		case math.IsNaN(rate):
			if got != "-" {
				t.Fatalf("formatLoss(NaN) = %q, want -", got)
			}
		case rate > 0 && got == "0%":
			t.Fatalf("formatLoss(%v) = 0%% for non-zero loss", rate)
		case rate > 0 && rate < 100 && got == "100%":
			t.Fatalf("formatLoss(%v) rounds up to 100%%", rate)
		case rate <= 0 && got != "0%":
			t.Fatalf("formatLoss(%v) = %q, want 0%%", rate, got)
		case rate >= 100 && got != "100%":
			t.Fatalf("formatLoss(%v) = %q, want 100%%", rate, got)
		}
	})
}

func FuzzCompactCount(f *testing.F) {
	seeds := []int{0, 99_999, 100_000, 9_999_999, 10_000_000, math.MaxInt32, math.MaxInt}
	if strconv.IntSize == 64 {
		// 超過 32 位元 int 的種子只在 64 位元平台加入；寫成常數會讓 windows/386 編譯失敗
		for _, big := range []int64{9_999_999_999, 10_000_000_000} {
			seeds = append(seeds, int(big))
		}
	}
	for _, n := range seeds {
		f.Add(n)
	}
	f.Fuzz(func(t *testing.T, n int) {
		if n < 0 {
			t.Skip()
		}
		if got := compactCount(n); len(got) > 5 {
			t.Fatalf("compactCount(%d) = %q exceeds 5 chars", n, got)
		}
	})
}

func TestResetKeepsDownCountInTitle(t *testing.T) {
	m := testModel(t, 120) // d[1] 最近一次失敗、d[3] DNS 失敗 → 2 down
	next, _ := m.Update(dataMsg{})
	m = next.(model)
	if m.title != "go-deadman — 2 down" {
		t.Fatalf("before reset: %q", m.title)
	}
	m = pressTwice(m, "r")
	next, _ = m.Update(dataMsg{})
	m = next.(model)
	// d[1] 重設後尚無結果，沿用上次的斷線狀態；d[3] 仍是 DNS 失敗
	if m.title != "go-deadman — 2 down" {
		t.Fatalf("after reset the down count should not drop until new results: %q", m.title)
	}
}
