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

// pendingMsg stands for a cmd that did not return within cmdWait (e.g. flashDur's tick); it is not awaited.
type pendingMsg struct{}

const cmdWait = 200 * time.Millisecond // long enough for renderFPS's frame tick, far shorter than flashDur

// pump only triggers monitor.Updates() so waitForUpdate returns at once.
var pump = &monitor.Device{}

// collect runs a cmd and flattens tea.BatchMsg. It keeps sending data update notices while waiting,
// so waitForUpdate returns a dataMsg immediately and no goroutine is left stuck on the channel;
// a cmd that times out is recorded as pendingMsg (its goroutine ends by itself when the tick expires).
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

// titles extracts the titles produced by tea.SetWindowTitle (the message type is unexported, so it is matched by type name).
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
	// other keys do not quit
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

	// Send no notice: redraw must not depend on monitor.Updates() (after a preset switch the previous program's waiter may swallow a notice);
	// Init does not wait for a notice directly either; the waiter is scheduled only via dataMsg -> frameMsg, so one program has a single waiter.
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
			// let the stuck goroutine finish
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
	// first drain leftover notices, to confirm the cmd is really waiting for a monitor update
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
		// a waitForUpdate left by another test may steal a notice, so retrigger until one arrives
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

	b.UpdateStats(0, false, true) // still failing: title unchanged, no flash
	if msgs := step(); len(titles(msgs)) != 0 || count[pendingMsg](msgs) != 0 {
		t.Errorf("unchanged state: %#v", msgs)
	}

	// one recovers, one goes down: the down count is unchanged so the title is not reset, but both flash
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

	// the first result is a success: no flash, title unchanged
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
	base := presetModel(t, 120, 15)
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
	// boundary: up at the top and down at the bottom do nothing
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
	// a waitForUpdate scheduled by frameMsg may still be stuck on monitor.Updates(); send one notice to end it
	(&monitor.Device{}).UpdateStats(1, true, true)
}
