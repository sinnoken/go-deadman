package tui

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// pendingMsg 代表在 cmdWait 內沒有回傳的 cmd（例如 flashDur 的 tick），不等它完成
type pendingMsg struct{}

const cmdWait = 200 * time.Millisecond // 足以等到 renderFPS 的 frame tick，遠短於 flashDur

// pump 只用來觸發 monitor.Updates()，讓 waitForUpdate 立即返回
var pump = &monitor.Device{}

// collect 執行 cmd 並攤平 tea.BatchMsg。等待期間持續送出資料更新通知，
// 因此 waitForUpdate 會立即回傳 dataMsg，不會遺留卡在 channel 上的 goroutine；
// 逾時未回傳的 cmd 記為 pendingMsg（其 goroutine 在 tick 到期後自行結束）。
func collect(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	res := make(chan tea.Msg, 1)
	go func() { res <- cmd() }()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(cmdWait)
	for {
		select {
		case msg := <-res:
			if batch, ok := msg.(tea.BatchMsg); ok {
				var out []tea.Msg
				for _, c := range batch {
					out = append(out, collect(c)...)
				}
				return out
			}
			if msg == nil {
				return nil
			}
			return []tea.Msg{msg}
		case <-tick.C:
			pump.UpdateStats(1, true, true)
		case <-deadline:
			return []tea.Msg{pendingMsg{}}
		}
	}
}

// titles 取出 tea.SetWindowTitle 產生的標題（訊息型別未匯出，以型別名稱辨識）
func titles(msgs []tea.Msg) []string {
	var out []string
	for _, msg := range msgs {
		if fmt.Sprintf("%T", msg) == "tea.setWindowTitleMsg" {
			out = append(out, fmt.Sprint(msg))
		}
	}
	return out
}

func count[T tea.Msg](msgs []tea.Msg) int {
	n := 0
	for _, msg := range msgs {
		if _, ok := msg.(T); ok {
			n++
		}
	}
	return n
}

func TestTitlesHelperRecognisesSetWindowTitle(t *testing.T) {
	if got := titles(collect(tea.SetWindowTitle("x"))); len(got) != 1 || got[0] != "x" {
		t.Fatalf("titles = %q", got)
	}
}

func TestQuitKeysReturnQuitMsg(t *testing.T) {
	for _, msg := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("q")},
		{Type: tea.KeyCtrlC},
	} {
		_, cmd := presetModel(t, 80, 20).Update(msg)
		if msgs := collect(cmd); len(msgs) != 1 || count[tea.QuitMsg](msgs) != 1 {
			t.Errorf("%s: msgs = %#v, want tea.QuitMsg", msg, msgs)
		}
	}
	// 其他按鍵不結束程式
	_, cmd := presetModel(t, 80, 20).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if cmd != nil {
		t.Error("unbound key should return no command")
	}
}

func TestInitRedrawsImmediately(t *testing.T) {
	msgs := collect(New(testModel(t, 80).cfg, "h", "v").Init())
	if count[dataMsg](msgs) != 1 || len(msgs) != 2 {
		t.Errorf("Init msgs = %#v, want dataMsg and a title", msgs)
	}
	if got := titles(msgs); len(got) != 1 || got[0] != appTitle {
		t.Errorf("Init title = %q, want %q", got, appTitle)
	}

	// 不送任何通知：重繪不依賴 monitor.Updates()（切換 preset 後前一個程式的等待者可能吃掉通知），
	// Init 也不直接等待通知，等待者只由 dataMsg → frameMsg 排出，同一程式只有一個
	select {
	case <-monitor.Updates():
	default:
	}
	batch, ok := New(testModel(t, 80).cfg, "h", "v").Init()().(tea.BatchMsg)
	if !ok {
		t.Fatal("Init should return a batch")
	}
	redraws := 0
	for _, c := range batch {
		res := make(chan tea.Msg, 1)
		go func() { res <- c() }()
		select {
		case msg := <-res:
			if _, ok := msg.(dataMsg); ok {
				redraws++
			}
		case <-time.After(cmdWait):
			t.Errorf("Init command blocked without a monitor update")
			// 讓卡住的 goroutine 結束
			(&monitor.Device{}).UpdateStats(1, true, true)
		}
	}
	if redraws != 1 {
		t.Errorf("Init should yield exactly one immediate dataMsg, got %d", redraws)
	}
}

func TestFrameWaitsForMonitorUpdate(t *testing.T) {
	_, cmd := presetModel(t, 80, 20).Update(frameMsg{})
	if cmd == nil {
		t.Fatal("frameMsg should wait for the next update")
	}
	// 先清掉之前遺留的通知，確認 cmd 確實在等待 monitor 更新
	select {
	case <-monitor.Updates():
	default:
	}
	res := make(chan tea.Msg, 1)
	go func() { res <- cmd() }()
	select {
	case msg := <-res:
		t.Fatalf("returned %#v before any update", msg)
	case <-time.After(30 * time.Millisecond):
	}
	d := &monitor.Device{}
	deadline := time.After(2 * time.Second)
	for {
		// 其他測試遺留的 waitForUpdate 可能搶走一次通知，所以重複觸發直到收到
		d.UpdateStats(1, true, true)
		select {
		case msg := <-res:
			if _, ok := msg.(dataMsg); !ok {
				t.Fatalf("got %#v, want dataMsg", msg)
			}
			return
		case <-time.After(5 * time.Millisecond):
		case <-deadline:
			t.Fatal("no dataMsg after a monitor update")
		}
	}
}

func TestDataMsgTitleOnlyOnChange(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte("devices:\n  - name: a\n    ip: \"192.0.2.1\"\n  - name: b\n    ip: \"192.0.2.2\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	a, b := cfg.Devices[0], cfg.Devices[1]
	var m tea.Model = model{cfg: cfg, width: 120, height: 20}
	step := func() []tea.Msg {
		t.Helper()
		var cmd tea.Cmd
		m, cmd = m.Update(dataMsg{})
		msgs := collect(cmd)
		if count[frameMsg](msgs) != 1 {
			t.Fatalf("dataMsg should always schedule a frame: %#v", msgs)
		}
		return msgs
	}

	a.UpdateStats(5, true, true)
	b.UpdateStats(0, false, true)
	msgs := step()
	if got := titles(msgs); len(got) != 1 || got[0] != "go-deadman — 1 down" {
		t.Errorf("first down: titles = %q", got)
	}
	if count[pendingMsg](msgs) != 1 {
		t.Errorf("a new flash should schedule its end tick: %#v", msgs)
	}

	b.UpdateStats(0, false, true) // 仍然失敗：標題不變、不閃爍
	if msgs := step(); len(titles(msgs)) != 0 || count[pendingMsg](msgs) != 0 {
		t.Errorf("unchanged state: %#v", msgs)
	}

	// 一個恢復、一個轉為失敗：失敗數不變，所以標題不重設，但兩者都閃爍
	b.UpdateStats(5, true, true)
	a.UpdateStats(0, false, true)
	if msgs := step(); len(titles(msgs)) != 0 || count[pendingMsg](msgs) != 1 {
		t.Errorf("swap keeps the count: %#v", msgs)
	}

	a.UpdateStats(5, true, true)
	if got := titles(step()); len(got) != 1 || got[0] != appTitle {
		t.Errorf("all up: titles = %q", got)
	}
}

func TestTrackStatesIgnoresTargetsWithoutResults(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte("devices:\n  - name: a\n    ip: \"192.0.2.1\"\n  - name: \"---\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices[0]
	if ds := d.Snapshot(); !ds.Loading || ds.Snt != 0 {
		t.Fatalf("precondition: Loading=%v Snt=%d", ds.Loading, ds.Snt)
	}
	now := time.Unix(1_000_000, 0)
	var m tea.Model = model{cfg: cfg, width: 120, height: 20, now: func() time.Time { return now }}
	var cmd tea.Cmd

	m, cmd = m.Update(dataMsg{})
	got := m.(model)
	if got.title != appTitle || len(got.flashes) != 0 || len(got.state) != 0 {
		t.Fatalf("loading target: title=%q flashes=%v state=%v", got.title, got.flashes, got.state)
	}
	if count[pendingMsg](collect(cmd)) != 0 {
		t.Error("loading target should not schedule a flash")
	}

	// 第一個結果是成功：不閃爍，標題維持不變
	d.UpdateStats(5, true, true)
	m, cmd = m.Update(dataMsg{})
	got = m.(model)
	if got.flashFor(d, now) != flashNone || got.title != appTitle {
		t.Fatalf("first OK: flash=%v title=%q", got.flashFor(d, now), got.title)
	}
	if msgs := collect(cmd); count[pendingMsg](msgs) != 0 || len(titles(msgs)) != 0 {
		t.Errorf("first OK result: %#v", msgs)
	}
	if st, ok := got.state[d]; !ok || st {
		t.Errorf("first OK result should be tracked as up: %v %v", st, ok)
	}
}

func TestScrollKeys(t *testing.T) {
	base := presetModel(t, 120, 20)
	page := base.visibleRows()
	last := len(base.cfg.Devices) - page
	const start = 5
	if last <= start+page {
		t.Fatalf("internet preset too short for this test: %d rows", len(base.cfg.Devices))
	}
	cases := []struct {
		keys []tea.KeyMsg
		want int
	}{
		{[]tea.KeyMsg{{Type: tea.KeyUp}, runes("k")}, start - 1},
		{[]tea.KeyMsg{{Type: tea.KeyDown}, runes("j")}, start + 1},
		{[]tea.KeyMsg{{Type: tea.KeyPgUp}, runes("b")}, 0},
		{[]tea.KeyMsg{{Type: tea.KeyPgDown}, runes("f"), {Type: tea.KeySpace, Runes: []rune(" ")}}, start + page},
		{[]tea.KeyMsg{{Type: tea.KeyHome}, runes("g")}, 0},
		{[]tea.KeyMsg{{Type: tea.KeyEnd}, runes("G")}, last},
	}
	for _, c := range cases {
		for _, k := range c.keys {
			m := base
			m.offset = start
			next, cmd := m.Update(k)
			if got := next.(model).offset; got != c.want {
				t.Errorf("%q from %d: offset %d, want %d", k.String(), start, got, c.want)
			}
			if cmd != nil {
				t.Errorf("%q should not return a command", k.String())
			}
		}
	}
	// 邊界：在頂端往上、在底端往下都不動
	m := base
	if next, _ := m.Update(runes("k")); next.(model).offset != 0 {
		t.Error("k at the top should stay at 0")
	}
	m.offset = last
	if next, _ := m.Update(runes("f")); next.(model).offset != last {
		t.Error("f at the bottom should stay at the last page")
	}
}

func runes(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func TestProgramQuitsHeadless(t *testing.T) {
	m := testModel(t, 80)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	p := tea.NewProgram(New(m.cfg, "h", "v"),
		tea.WithInput(strings.NewReader("q")), tea.WithOutput(&out), tea.WithContext(ctx))
	final, err := p.Run()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok := final.(model); !ok {
		t.Errorf("final model is %T", final)
	}
	if ctx.Err() != nil {
		t.Error("program should quit on q, not on the context deadline")
	}
	// frameMsg 排出的 waitForUpdate 可能仍卡在 monitor.Updates()；送一次通知讓它結束
	(&monitor.Device{}).UpdateStats(1, true, true)
}
