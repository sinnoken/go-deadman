package tui

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// testModel 建立含各種狀態的目標；給了 probe 時先套用該探測設定（SetProbe 會重設統計，所以要在寫入結果之前）
func testModel(t *testing.T, width int, probe ...monitor.ProbeOptions) model {
	t.Helper()
	cfg, err := monitor.LoadConfig([]byte(`
devices:
  - name: "a-very-long-hostname-that-will-not-fit-anywhere.example.net"
    ip: "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff"
  - name: "中華電信-HiNet-骨幹"
    ip: "168.95.1.1"
  - name: "---"
  - name: "dns-fail"
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range probe {
		if err := cfg.SetProbe(o); err != nil {
			t.Fatal(err)
		}
	}
	d := cfg.Devices
	for i := range 150 {
		d[0].UpdateStats(float64(i), i%7 != 0, true)
	}
	d[1].UpdateStats(12345.678, true, false)
	d[1].UpdateStats(0, false, false)
	d[3].DNSFail = true
	d[3].Loading = false
	return model{cfg: cfg, width: width, height: 40, hostname: "test-host", version: "v0.0.0-test"}
}

func TestViewFitsWidth(t *testing.T) {
	for width := 20; width <= 200; width++ {
		view := testModel(t, width).View()
		for i, line := range strings.Split(view, "\n") {
			if w := lipgloss.Width(line); w > width {
				t.Fatalf("width %d: line %d is %d cells: %q", width, i, w, line)
			}
		}
		if !strings.Contains(view, "HOSTNAME") || !strings.Contains(view, "RTT") {
			t.Fatalf("width %d: HOSTNAME/RTT column missing", width)
		}
		if !strings.Contains(view, "FAIL") {
			t.Fatalf("width %d: failed latest probe not shown", width)
		}
		if width >= 60 && !strings.Contains(view, "12346") {
			t.Fatalf("width %d: large RTT truncated", width)
		}
	}
}

func TestComputeLayoutPriority(t *testing.T) {
	narrow := computeLayout(30, colsBoth, lossW)
	if narrow.name == 0 || narrow.hist != 0 || narrow.jit {
		t.Errorf("narrow layout = %+v", narrow)
	}
	wide := computeLayout(200, colsBoth, lossW)
	if wide.loss != lossW || wide.addr == 0 || !wide.avg || !wide.jit || wide.hist != monitor.HistSize {
		t.Errorf("wide layout = %+v", wide)
	}
	if wide.name > colMax || wide.addr > colMax {
		t.Errorf("columns exceed max: %+v", wide)
	}
}

func TestFitWidthCJK(t *testing.T) {
	cases := []struct {
		in   string
		w    int
		want string
	}{
		{"abc", 5, "abc  "},
		{"abcdef", 5, "abc.."},
		{"中華電信", 5, "中.. "},
		{"中華", 4, "中華"},
		{"abcdef", 2, "ab"},
		{"abc", 0, ""},
	}
	for _, c := range cases {
		if got := fitWidth(c.in, c.w); got != c.want {
			t.Errorf("fitWidth(%q, %d) = %q, want %q", c.in, c.w, got, c.want)
		}
	}
}

func TestFormatLoss(t *testing.T) {
	cases := map[float64]string{
		0:     "0%",
		0.001: "<0.1%",
		0.05:  "<0.1%",
		0.15:  "0.1%",
		0.5:   "0.5%",
		9.99:  "9.9%",
		10:    "10%",
		99.6:  "99%",
		100:   "100%",
	}
	for rate, want := range cases {
		got := formatLoss(rate)
		if got != want {
			t.Errorf("formatLoss(%v) = %q, want %q", rate, got, want)
		}
		if len(got) > lossW {
			t.Errorf("formatLoss(%v) = %q exceeds %d chars", rate, got, lossW)
		}
	}
}

func presetModel(t *testing.T, width, height int) model {
	t.Helper()
	data, err := os.ReadFile("../../presets/internet.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := monitor.LoadConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	return model{cfg: cfg, width: width, height: height, hostname: "h", version: "v"}
}

func press(m model, key string) model {
	var msg tea.KeyMsg
	switch key {
	case "up":
		msg = tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		msg = tea.KeyMsg{Type: tea.KeyDown}
	case "pgdown":
		msg = tea.KeyMsg{Type: tea.KeyPgDown}
	case "end":
		msg = tea.KeyMsg{Type: tea.KeyEnd}
	case "home":
		msg = tea.KeyMsg{Type: tea.KeyHome}
	case "tab":
		msg = tea.KeyMsg{Type: tea.KeyTab}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	}
	next, _ := m.Update(msg)
	return next.(model)
}

// pressTwice 連按兩次同一個鍵：會清空統計的按鍵（r、p／P、d）要按兩次才生效
func pressTwice(m model, key string) model {
	return press(press(m, key), key)
}

func TestViewFitsHeight(t *testing.T) {
	for height := 8; height <= 60; height++ {
		m := presetModel(t, 120, height)
		m.glyphs = glyphMode(height % int(glyphModes))
		for _, key := range []string{"", "pgdown", "end", "s", "end", "s", "pgdown", "s", "end", "?", "?", "d", "P", "end"} {
			if key != "" {
				m = press(m, key)
			}
			if n := strings.Count(m.View(), "\n") + 1; n > height {
				t.Fatalf("height %d after %q (sort %d help %v): %d lines", height, key, m.sort, m.help, n)
			}
		}
	}
	// 說明畫面在矮視窗也不超出高度
	for height := 1; height <= 30; height++ {
		m := presetModel(t, 120, height)
		m.help = true
		if n := strings.Count(m.View(), "\n") + 1; n > max(height, chromeRows+1) {
			t.Fatalf("help at height %d: %d lines", height, n)
		}
	}
}

func TestScrolling(t *testing.T) {
	m := presetModel(t, 120, 20)
	first, last := "Lumen-Level3", "Google-IDC-Taiwan"
	if v := m.View(); !strings.Contains(v, first) || strings.Contains(v, last) || !strings.Contains(v, fmt.Sprintf("Rows 1-%d/", 20-chromeRows)) {
		t.Fatalf("initial view wrong:\n%s", v)
	}
	m = press(m, "end")
	if v := m.View(); !strings.Contains(v, last) || strings.Contains(v, first) {
		t.Fatalf("end should show last target:\n%s", v)
	}
	if press(m, "down").offset != m.offset {
		t.Error("scrolling past the end should be clamped")
	}
	m = press(m, "home")
	if m.offset != 0 || press(m, "up").offset != 0 {
		t.Error("home/up should clamp at 0")
	}
	if press(m, "j").offset != 1 || press(press(m, "j"), "k").offset != 0 {
		t.Error("j/k should scroll by one row")
	}

	// 視窗放大到能顯示全部時，offset 歸零且不顯示 Rows 提示
	m = press(m, "end")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 80})
	if v := next.(model).View(); strings.Contains(v, "Rows ") || !strings.Contains(v, first) {
		t.Error("full-height view should not scroll")
	}
}

func TestTabCyclesColumns(t *testing.T) {
	m := testModel(t, 100)
	if v := m.View(); !strings.Contains(v, "HOSTNAME") || !strings.Contains(v, "ADDRESS") || !strings.Contains(v, "168.95.1.1") {
		t.Fatalf("default view should show both columns:\n%s", v)
	}
	both := computeLayout(100, colsBoth, lossW)

	m = press(m, "tab")
	if v := m.View(); !strings.Contains(v, "HOSTNAME") || strings.Contains(v, "ADDRESS") || strings.Contains(v, "168.95.1.1") {
		t.Fatalf("name mode should hide addresses:\n%s", v)
	}
	if l := computeLayout(100, colsName, lossW); l.addr != 0 || l.hist <= both.hist {
		t.Errorf("single column should free space for HISTORY: both=%+v name=%+v", both, l)
	}

	m = press(m, "tab")
	if v := m.View(); strings.Contains(v, "HOSTNAME") || !strings.Contains(v, "ADDRESS") || !strings.Contains(v, "168.95.1.1") || strings.Contains(v, "HiNet") {
		t.Fatalf("addr mode should show only addresses:\n%s", v)
	}

	if press(m, "tab").cols != colsBoth {
		t.Error("tab should cycle back to both columns")
	}
}

func TestViewFitsWidthAllModes(t *testing.T) {
	for g := range glyphModes {
		forEachModeView(t, g, func(m model, what string) {
			t.Helper()
			for i, line := range strings.Split(m.View(), "\n") {
				if w := lipgloss.Width(line); w > m.width {
					t.Fatalf("%s %s width %d: line %d is %d cells", g.name(), what, m.width, i, w)
				}
			}
		})
	}
}

// forEachModeView 以字元集 g 建立涵蓋每種畫面模式的 model（寬度 20–200），交給 fn 檢查：
// 每個 colMode × lossMode × 排序（兩個方向）、每種配色與群組標題、DF 大封包與 FRAG、
// 說明畫面（含捲動到中間與結尾）、等待確認的頁尾提示、等待中的目標、凍結畫面與 preset 選單
func forEachModeView(t *testing.T, g glyphMode, fn func(m model, what string)) {
	t.Helper()
	for cols := range colModes {
		for lm := range lossModes {
			for sm := range sortModes {
				for width := 20; width <= 200; width++ {
					m := testModel(t, width)
					m.glyphs = g
					m.cols, m.loss, m.sort = cols, lm, sm
					m.sortAsc = width%2 == 1
					m.pal = palette(width % int(palettes))
					m.spinFrame = width % len(spinFrames)
					fn(m, fmt.Sprintf("cols %d loss %d sort %d asc %v palette %s", cols, lm, sm, m.sortAsc, m.pal.name()))
				}
			}
		}
	}
	// 每種配色（名稱長度不同）與群組標題、狀態列；凍結時狀態列多一項
	for p := range palettes {
		for width := 20; width <= 200; width++ {
			m := statusModel(t, width)
			m.glyphs, m.pal = g, p
			fn(m, "palette "+p.name())
			m.sort = sortLoss
			fn(m, "sorted palette "+p.name())
			fn(press(m, "z"), "frozen palette "+p.name())
			m.notice = "warning: 12 unknown config keys (listed on exit)"
			fn(m, "notice palette "+p.name())
			fn(press(m, "z"), "notice frozen palette "+p.name())
		}
	}
	// DF 開啟且封包很大時頁尾最長；最近一次失敗為 FRAG 的列；fallback 的 jitter（±／+/-）也在頁尾
	for _, size := range []int{monitor.SizeSteps[len(monitor.SizeSteps)-1], monitor.MaxSize} {
		for lm := range lossModes {
			for width := 20; width <= 200; width++ {
				m := testModel(t, width, monitor.ProbeOptions{Size: size, DF: true})
				m.glyphs = g
				m.loss, m.sort = lm, sortRTT
				m.cfg.Devices[1].RecordFragNeeded(false)
				fn(m, fmt.Sprintf("size %d DF loss %d", size, lm))
			}
		}
	}
	// 說明畫面、等待中的目標（轉圈指示）與 preset 選單（方框與全螢幕清單）
	for width := 20; width <= 200; width++ {
		m := testModel(t, width)
		m.glyphs = g
		m.help = true
		fn(m, "help")
		// 24 列的說明可捲動：中間與結尾（頁尾有 Lines 與捲動提示）
		h := presetModel(t, width, 24)
		h.glyphs = g
		h = press(press(h, "?"), "j")
		fn(h, "help scrolled")
		fn(press(h, "end"), "help end")
		// 按了一次 d、p 等待確認：頁尾換成提示
		c := testModel(t, width)
		c.glyphs = g
		fn(press(c, "d"), "confirm DF")
		fn(press(c, "p"), "confirm size")
		p := presetModel(t, width, 20)
		p.glyphs = g
		p.spinFrame = 3
		fn(p, "pending")
		// 選單疊在整個 internet 儀表板上、較耗時；TestMenuFitsScreen 已逐一檢查每個寬度，這裡取樣即可
		if width%4 != 0 && (width < menuMinW-1 || width > menuMinW+1) {
			continue
		}
		for _, height := range []int{menuMinH - 1, 30} {
			mm := menuModel(t, width, height, 25, "p03")
			mm.glyphs = g
			fn(press(mm, "o"), fmt.Sprintf("menu height %d", height))
		}
	}
}

func TestLossKeyCycles(t *testing.T) {
	m := testModel(t, 120)
	// d[0]：150 筆、每 7 筆掉 1 筆 → 累計 22/150；最近 50 筆為另一個比例
	ds := m.cfg.Devices[0].Snapshot()
	want := []struct {
		header, cell string
	}{
		{"LOSS50", formatLoss(ds.WindowLossRate())},
		{"LOSS ", formatLoss(ds.LossRate)},
		{"LOST/SNT", "22/150"},
	}
	for i, w := range want {
		v := m.View()
		if !strings.Contains(v, w.header) || !strings.Contains(v, w.cell) {
			t.Fatalf("mode %d: want header %q and cell %q:\n%s", i, w.header, w.cell, v)
		}
		m = press(m, "l")
	}
	if m.loss != lossWindow {
		t.Error("l should cycle back to the window loss")
	}
	if strings.Contains(m.View(), "SNT ") {
		t.Error("separate SNT column should be gone")
	}
}

func TestLossCellNoProbes(t *testing.T) {
	for lm := range lossModes {
		if got := lm.cell(monitor.Snapshot{}); got != "-" {
			t.Errorf("mode %d with no probes = %q, want -", lm, got)
		}
	}
}

func TestCompactCount(t *testing.T) {
	for n, want := range map[int]string{0: "0", 99_999: "99999", 100_000: "100k", 9_999_999: "9999k", 10_000_000: "10M"} {
		if got := compactCount(n); got != want {
			t.Errorf("compactCount(%d) = %q, want %q", n, got, want)
		}
	}
	if w := len(compactCount(99_999) + "/" + compactCount(9_999_999)); w > lossCntW {
		t.Errorf("count cell %d exceeds %d", w, lossCntW)
	}
}

func TestFmtMs(t *testing.T) {
	cases := map[float64]string{0.0456: "0.046", 1.234: "1.23", 12.34: "12.3", 123.4: "123", 12345.678: "12346"}
	for v, want := range cases {
		if got := fmtMs(v, true); got != want || len(got) > numW {
			t.Errorf("fmtMs(%v) = %q, want %q (<= %d chars)", v, got, want, numW)
		}
	}
	if fmtMs(1, false) != "-" {
		t.Error("no RTT should be -")
	}
}

func TestLossStyle(t *testing.T) {
	if lossStyle(0) != nil || lossStyle(1) != &warnStyle || lossStyle(5) != &downStyle {
		t.Error("loss colors: 0 none, <5% yellow, otherwise red")
	}
}

func TestProbeMode(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte(`
devices:
  - ip: "192.0.2.1"
  - name: "---"
  - ip: "192.0.2.2"
`))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices
	if got := probeMode(d); got != "-" {
		t.Errorf("no probes: %q", got)
	}
	d[0].UpdateStats(1, true, true)
	if got := probeMode(d); got != "native" {
		t.Errorf("one native: %q", got)
	}
	d[2].UpdateStats(1, true, false)
	if got := probeMode(d); got != "mixed (1/2 native)" {
		t.Errorf("mixed: %q", got)
	}
	d[0].UpdateStats(1, true, false)
	if got := probeMode(d); got != "fallback" {
		t.Errorf("fallback: %q", got)
	}
}

func TestQuitKey(t *testing.T) {
	_, cmd := presetModel(t, 80, 20).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd == nil {
		t.Fatal("q should return tea.Quit")
	}
}

func TestBarLevel(t *testing.T) {
	top := len(uni.bars) - 1
	cases := map[float64]int{
		0.3:  0,   // 未滿 1ms 視為 1ms
		1:    0,   // ▁
		2.4:  1,   // ▂
		6:    2,   // ▃
		14:   3,   // ▄
		34:   4,   // ▅
		80:   5,   // ▆
		200:  top, // ▇
		5000: top, // 再高也只到 ▇，█ 留給丟包
	}
	for rtt, want := range cases {
		if got := barLevel(rtt); got != want {
			t.Errorf("barLevel(%v) = %d, want %d", rtt, got, want)
		}
	}
}

func TestRenderHistory(t *testing.T) {
	d := &monitor.Device{}
	for _, p := range []struct {
		rtt float64
		ok  bool
	}{{2.5, true}, {300, true}, {0, false}, {35, true}} {
		d.UpdateStats(p.rtt, p.ok, true)
	}
	// 最新在左：35、丟包、300、2.5
	if got, want := renderHistory(d.Snapshot(), 10, palClassic.paintFor(d.Snapshot()), uni), "▅█▇▂"; got != want {
		t.Errorf("renderHistory = %q, want %q", got, want)
	}
	if got := renderHistory(d.Snapshot(), 2, palClassic.paintFor(d.Snapshot()), uni); got != "▅█" {
		t.Errorf("width-limited history = %q", got)
	}
	if renderHistory((&monitor.Device{}).Snapshot(), 10, palClassic.paintFor((&monitor.Device{}).Snapshot()), uni) != "" {
		t.Error("empty history should render nothing")
	}
}

func TestLatencyStyle(t *testing.T) {
	if latencyTone(10).style().GetForeground() != upStyle.GetForeground() ||
		latencyTone(80).style().GetForeground() != warnStyle.GetForeground() ||
		latencyTone(150).style().GetForeground() != downStyle.GetForeground() {
		t.Error("latency color thresholds wrong")
	}
}

func TestFlashAndTitleOnStateChange(t *testing.T) {
	m := testModel(t, 120)
	now := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return now }
	d := m.cfg.Devices
	update := func(msg tea.Msg) {
		t.Helper()
		next, _ := m.Update(msg)
		m = next.(model)
	}

	// 第一次結果：d[1] 最近一次失敗、d[3] DNS 失敗 → 閃爍；d[0] 成功 → 不閃
	update(dataMsg{})
	if m.flashFor(d[1], now) != flashDown || m.flashFor(d[3], now) != flashDown || m.flashFor(d[0], now) != flashNone {
		t.Fatalf("first results: flashes = %+v", m.flashes)
	}
	if m.title != "go-deadman — 2 down" {
		t.Fatalf("title = %q", m.title)
	}

	// 沒有狀態變化時不重新閃爍
	now = now.Add(2 * flashDur)
	update(flashEndMsg{})
	if len(m.flashes) != 0 {
		t.Fatalf("expired flashes not cleared: %+v", m.flashes)
	}
	update(dataMsg{})
	if len(m.flashes) != 0 {
		t.Fatalf("unchanged states should not flash: %+v", m.flashes)
	}

	// d[1] 恢復 → 綠色閃爍，標題改為 1 down
	d[1].UpdateStats(5, true, false)
	update(dataMsg{})
	if m.flashFor(d[1], now) != flashUp || m.title != "go-deadman — 1 down" {
		t.Fatalf("recovery: flash=%v title=%q", m.flashFor(d[1], now), m.title)
	}
	if m.flashFor(d[1], now.Add(flashDur)) != flashNone {
		t.Error("flash should end after flashDur")
	}

	// 閃爍中的畫面仍不超出寬度
	for i, line := range strings.Split(m.View(), "\n") {
		if w := lipgloss.Width(line); w > m.width {
			t.Fatalf("line %d is %d cells", i, w)
		}
	}

	// 全部恢復 → 標題回到程式名稱
	d[3].DNSFail = false
	d[3].UpdateStats(5, true, false)
	update(dataMsg{})
	if m.title != "go-deadman" {
		t.Fatalf("all up: title = %q", m.title)
	}
}

func TestExpireFlashesSchedulesNext(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	a, b := &monitor.Device{}, &monitor.Device{}
	m := model{flashes: map[*monitor.Device]flash{
		a: {kind: flashDown, until: now.Add(-time.Millisecond)},
		b: {kind: flashUp, until: now.Add(300 * time.Millisecond)},
	}}
	if cmd := m.expireFlashes(now); cmd == nil {
		t.Error("a pending flash should schedule another tick")
	}
	if _, ok := m.flashes[a]; ok || len(m.flashes) != 1 {
		t.Errorf("only the expired flash should be removed: %+v", m.flashes)
	}
	if cmd := m.expireFlashes(now.Add(time.Second)); cmd != nil || len(m.flashes) != 0 {
		t.Error("no flashes left: no tick")
	}
}

func TestLossWindowDimUntilFull(t *testing.T) {
	d := &monitor.Device{}
	d.UpdateStats(0, false, true)
	d.UpdateStats(5, true, true)
	ds := d.Snapshot()
	if lossCellStyle(lossWindow, ds) != &dimStyle {
		t.Error("LOSS50 with fewer than WindowSize probes should be dim")
	}
	if lossCellStyle(lossTotal, ds) != &downStyle {
		t.Error("total loss keeps its severity color")
	}
	for range monitor.WindowSize {
		d.UpdateStats(5, true, true)
	}
	if lossCellStyle(lossWindow, d.Snapshot()) != nil {
		t.Error("full window with no loss should be uncolored")
	}
}

func TestJitterNeedsAPair(t *testing.T) {
	d := &monitor.Device{}
	d.UpdateStats(5, true, true)
	ds := d.Snapshot()
	if !ds.HasRTT || ds.HasJitter {
		t.Fatalf("one success: HasRTT=%v HasJitter=%v", ds.HasRTT, ds.HasJitter)
	}
	l := computeLayout(120, colsBoth, lossW)
	// 欄位：名稱、位址、LOSS50、RTT、AVG、JIT、HISTORY
	row := renderRow(l, ds, colsBoth, lossWindow, palClassic, flashNone, 0, uni)
	if f := strings.Fields(row); len(f) < 6 || f[3] != "5.00" || f[5] != "-" {
		t.Errorf("JIT should be - without a pair: %q", row)
	}
}

func TestFooterJitterOnlyInFallback(t *testing.T) {
	m := testModel(t, 200) // d[0] native、d[1] fallback → mixed
	if v := m.View(); !strings.Contains(v, " 1s ±10%"+sepDot) {
		t.Fatalf("mixed mode should show the fallback jitter:\n%s", v)
	}
	cfg, err := monitor.LoadConfig([]byte("devices:\n  - ip: \"192.0.2.1\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Devices[0].UpdateStats(1, true, true)
	m = model{cfg: cfg, width: 200, height: 20}
	if v := m.View(); !strings.Contains(v, " 1s"+sepDot) || strings.Contains(v, "±") {
		t.Fatalf("native-only should not show jitter:\n%s", v)
	}
}

func TestUnresolvedAddress(t *testing.T) {
	m := testModel(t, 120) // d[3] DNS 失敗、尚無 IP
	if v := m.View(); !strings.Contains(v, "unresolved") {
		t.Fatalf("DNS failure should show unresolved:\n%s", v)
	}
}

func FuzzTruncWidth(f *testing.F) {
	for _, s := range []string{"", "abc", "中華電信-HiNet-骨幹", "☺️☺️☺️☺️abc", "🏠 Router", "👨‍👩‍👧‍👦 family", "🇹🇼 Taiwan", "e\u0301clair"} {
		f.Add(s, 5)
	}
	f.Fuzz(func(t *testing.T, s string, w int) {
		// 名稱來自 YAML（解析器拒絕不合法的 UTF-8）或 DNS，不會是無效位元組
		if !utf8.ValidString(s) {
			t.Skip()
		}
		w %= 64
		if got := lipgloss.Width(truncWidth(s, w)); got > max(w, 0) {
			t.Fatalf("truncWidth(%q, %d) is %d cells", s, w, got)
		}
		if w > 0 {
			if got := lipgloss.Width(fitWidth(s, w)); got != w {
				t.Fatalf("fitWidth(%q, %d) is %d cells", s, w, got)
			}
			if got := lipgloss.Width(padLeft(s, w)); got != w {
				t.Fatalf("padLeft(%q, %d) is %d cells", s, w, got)
			}
		}
	})
}

func TestNamesCannotInjectEscapes(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte("devices:\n  - name: \"evil\\e[2J\\e]0;pwned\\a\"\n    ip: \"192.0.2.1\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Devices[0].UpdateStats(1, true, true)
	v := model{cfg: cfg, width: 120, height: 20}.View()
	if strings.ContainsAny(v, "\x1b\a") {
		t.Fatalf("control characters from a name reached the screen: %q", v)
	}
	if !strings.Contains(v, "evil?[2J?]0;pwned?") {
		t.Fatalf("name should be shown with control characters replaced:\n%s", v)
	}
}
