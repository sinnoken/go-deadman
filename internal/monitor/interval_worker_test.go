package monitor

import (
	"context"
	"errors"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Effect of changing the probe interval at run time (SetInterval) in the worker. Seams are always replaced on the outer t,
// and LoadConfig runs inside the bubble (the config-change channel must belong to the bubble).

// cadenceSession sends one probe per interval; with rtt > 0 it replies at once, otherwise the probe stays in flight.
// afterStop runs after Stop and before Run returns (simulating replies that arrive while draining).
type cadenceSession struct {
	h         echoHandlers
	interval  time.Duration
	rtt       time.Duration
	afterStop func(h echoHandlers, lastSeq int)
	stop      chan struct{}
	once      sync.Once
}

func (c *cadenceSession) Run() error {
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for seq := 0; ; seq++ {
		c.h.onSend(seq)
		if c.rtt > 0 {
			c.h.onRecv(seq, c.rtt)
		}
		select {
		case <-c.stop:
			if c.afterStop != nil {
				c.afterStop(c.h, seq)
			}
			return nil
		case <-t.C:
		}
	}
}

func (c *cadenceSession) Stop() { c.once.Do(func() { close(c.stop) }) }

// useStagger replaces staggerDelay and restores it when t ends; f is called concurrently from several worker goroutines.
func useStagger(t *testing.T, f func(bound time.Duration) time.Duration) {
	t.Helper()
	orig := staggerDelay
	t.Cleanup(func() { staggerDelay = orig })
	staggerDelay = f
}

// noStagger makes a rebuilt session send immediately, so send times are fixed.
func noStagger(t *testing.T) {
	t.Helper()
	useStagger(t, func(time.Duration) time.Duration { return 0 })
}

type sessionCall struct {
	interval time.Duration
	opts     ProbeOptions
}

// useCadenceSessions replaces newEchoSession: the i-th session gets rtt and afterStop from make(i),
// interval is always the value the worker passes; returns the parameters of the sessions created so far.
func useCadenceSessions(t *testing.T, setup func(i int, s *cadenceSession)) (created func() []sessionCall) {
	t.Helper()
	var mu sync.Mutex
	var got []sessionCall
	useSessionFactory(t, func(_ netip.Addr, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		i := len(got)
		got = append(got, sessionCall{interval, opts})
		mu.Unlock()
		s := &cadenceSession{h: h, interval: interval, stop: make(chan struct{})}
		setup(i, s)
		return s, nil
	})
	return func() []sessionCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]sessionCall(nil), got...)
	}
}

// SetInterval rebuilds the native session with the new interval exactly once: stats are not reset, RTTs from before the change are kept,
// replies arriving while draining are counted, probes still in flight are neither sent nor lost; the send cadence then follows the new interval.
func TestNativeRebuildsOnIntervalChange(t *testing.T) {
	created := useCadenceSessions(t, func(i int, s *cadenceSession) {
		if i == 0 {
			s.rtt = 10 * time.Millisecond
			s.afterStop = func(h echoHandlers, last int) {
				h.onSend(last + 1)
				h.onRecv(last+1, 20*time.Millisecond) // arrives while draining: gen unchanged, so it counts
				h.onSend(last + 2)                    // still in flight: dropped
			}
			return
		}
		s.rtt = 42 * time.Millisecond
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			// same rebuild loop as deviceWorker but without the random start delay, so send times are fixed
			exit := nativeChanged
			for exit == nativeChanged {
				exit = worker{d: d, probe: cfg.probe}.runNative(ctx, testAddr)
			}
		}()

		advance(950 * time.Millisecond) // 0, 100, ..., 900ms: 10 sends
		before := d.Snapshot()
		if before.Snt != 10 || before.LastRTT != 10 || before.Loss != 0 {
			t.Fatalf("before change: Snt=%d LastRTT=%v Loss=%d, want 10/10/0", before.Snt, before.LastRTT, before.Loss)
		}

		if err := cfg.SetInterval(500 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		mid := d.Snapshot()
		// the reply during draining (20ms) is counted and the new session sends its first probe at once (42ms)
		if mid.Snt != before.Snt+2 || mid.Loss != 0 || mid.LastRTT != 42 {
			t.Fatalf("right after change: Snt=%d Loss=%d LastRTT=%v, want %d/0/42", mid.Snt, mid.Loss, mid.LastRTT, before.Snt+2)
		}
		if got := mid.Recent(2); !got.Success || got.RTT != 20 {
			t.Errorf("reply drained during rebuild: %+v, want 20ms OK", got)
		}

		advance(2 * time.Second) // new interval 500ms: +4 sends; in-flight probes of the old session are long past the timeout and must not be recorded as loss
		after := d.Snapshot()
		if after.Snt != mid.Snt+4 || after.Loss != 0 {
			t.Errorf("after change: Snt=%d Loss=%d, want %d/0", after.Snt, after.Loss, mid.Snt+4)
		}
		if got := after.Recent(after.Snt); !got.Success || got.RTT != 10 {
			t.Errorf("results before the change were lost: oldest=%+v", got)
		}

		cancel()
		<-done
	})

	got := created()
	want := []sessionCall{{100 * time.Millisecond, ProbeOptions{Size: DefaultSize}}, {500 * time.Millisecond, ProbeOptions{Size: DefaultSize}}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("sessions %+v, want exactly %+v", got, want)
	}
}

// After a rebuild the timeout is probeTimeout(new interval) = clamp(interval, 1s, 5s).
func TestNativeIntervalChangeUpdatesTimeout(t *testing.T) {
	noStagger(t)
	useCadenceSessions(t, func(i int, s *cadenceSession) {
		if i == 0 {
			s.rtt = 5 * time.Millisecond
		}
		// later sessions never reply, to observe the timeout
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0, cfg.probe}.deviceWorker(ctx, testAddr) })
		advance(time.Second)
		base := d.Snapshot().Snt

		if err := cfg.SetInterval(3 * time.Second); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the new session sends seq 0 at the moment of the change
		advance(2900 * time.Millisecond)
		if s := d.Snapshot(); s.Snt != base {
			t.Fatalf("settled before the 3s timeout: Snt=%d, want %d", s.Snt, base)
		}
		advance(time.Second + 600*time.Millisecond) // the 3s timeout check runs every interval/2
		if s := d.Snapshot(); s.Snt != base+1 || s.Loss != 1 {
			t.Errorf("after the 3s timeout: Snt=%d Loss=%d, want %d/1", s.Snt, s.Loss, base+1)
		}
	})
}

// SetInterval then SetProbe: the final session uses both the new interval and the new config, and SetProbe resets stats;
// changing the interval afterwards doesn't reset.
func TestIntervalAndProbeChangeTogether(t *testing.T) {
	noStagger(t)
	created := useCadenceSessions(t, func(i int, s *cadenceSession) {
		s.rtt = time.Duration(i+1) * time.Millisecond
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0, cfg.probe}.deviceWorker(ctx, testAddr) })
		advance(time.Second)

		if err := cfg.SetInterval(200 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if err := cfg.SetProbe(ProbeOptions{Size: 1472}); err != nil {
			t.Fatal(err)
		}
		advance(time.Second)
		s := d.Snapshot()
		if s.Snt < 5 || s.Snt > 6 || s.Loss != 0 {
			t.Fatalf("after both changes: Snt=%d Loss=%d, want 5–6 probes at 200ms since the reset", s.Snt, s.Loss)
		}
		sessions := created()
		last := sessions[len(sessions)-1]
		if last != (sessionCall{200 * time.Millisecond, ProbeOptions{Size: 1472}}) {
			t.Fatalf("last session %+v, want 200ms/1472", last)
		}
		if s.LastRTT != float64(len(sessions)) {
			t.Errorf("LastRTT=%v, want the last session's %d ms", s.LastRTT, len(sessions))
		}

		if err := cfg.SetInterval(time.Second); err != nil {
			t.Fatal(err)
		}
		advance(1500 * time.Millisecond)
		if s2 := d.Snapshot(); s2.Snt < s.Snt+2 {
			t.Errorf("interval change after SetProbe reset stats: Snt %d -> %d", s.Snt, s2.Snt)
		}
		if got := created(); got[len(got)-1] != (sessionCall{time.Second, ProbeOptions{Size: 1472}}) {
			t.Errorf("last session %+v, want 1s/1472", got[len(got)-1])
		}
	})
}

type timedPing struct {
	at      time.Time
	timeout time.Duration
}

// useTimedPing replaces runPing: records each call's time and timeout; each ping takes took, then replies 7ms.
func useTimedPing(t *testing.T, took time.Duration) (calls func() []timedPing) {
	t.Helper()
	var mu sync.Mutex
	var got []timedPing
	orig := runPing
	t.Cleanup(func() { runPing = orig })
	runPing = func(ctx context.Context, _ netip.Addr, timeout time.Duration, _ ProbeOptions) (string, error) {
		mu.Lock()
		got = append(got, timedPing{time.Now(), timeout})
		mu.Unlock()
		if took > 0 && !sleepCtx(ctx, took) {
			return "", nil
		}
		return "Reply from 192.0.2.1: bytes=56 time=7ms TTL=64", nil
	}
	return func() []timedPing {
		mu.Lock()
		defer mu.Unlock()
		return append([]timedPing(nil), got...)
	}
}

// fallback uses the new interval and timeout from the next round; a long wait in progress needn't finish, and native isn't retried.
// If shortening leaves this round overdue, it first staggers by staggerDelay(min(new interval, 1s)) before sending, rather than all sending at the moment of change.
func TestFallbackPicksUpNewInterval(t *testing.T) {
	var mu sync.Mutex
	var bounds []time.Duration
	useStagger(t, func(bound time.Duration) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		bounds = append(bounds, bound)
		return bound / 4
	})
	gotBounds := func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), bounds...)
	}
	sessions := 0
	useSessionFactory(t, func(netip.Addr, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) {
		sessions++ // called only on the worker goroutine
		return nil, errors.New("no icmp")
	})
	calls := useTimedPing(t, 0)
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 10s\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		t0 := time.Now()
		goWorker(t, func(ctx context.Context) { worker{d, 0, cfg.probe}.fallbackWorker(ctx, testAddr, 0) })
		advance(time.Second)
		if got := calls(); len(got) != 1 || got[0].timeout != 5*time.Second { // clamp(10s, 1s, 5s)
			t.Fatalf("before change: %+v, want one ping with a 5s timeout", got)
		}

		if err := cfg.SetInterval(200 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the new interval is long overdue from this round's start: send the next after a stagger of 200ms/4
		if n := len(calls()); n != 1 {
			t.Fatalf("overdue ping sent at the instant of the change: %d calls", n)
		}
		advance(time.Second)
		got := calls()
		if len(got) != 6 { // 1.05s, 1.25s, ..., 1.85s
			t.Fatalf("pings after change: %d, want 6 (%+v)", len(got), got)
		}
		if got[1].at.Sub(t0) != time.Second+50*time.Millisecond {
			t.Errorf("first ping after change at %s, want 1.05s", got[1].at.Sub(t0))
		}
		if b := gotBounds(); len(b) != 1 || b[0] != 200*time.Millisecond {
			t.Errorf("stagger bounds %v, want [min(200ms, 1s)]", b)
		}
		for _, c := range got[1:] {
			if c.timeout != time.Second {
				t.Errorf("timeout after change = %s, want probeTimeout(200ms)=1s", c.timeout)
			}
		}

		// lengthening: the wait is recomputed from this round's start (1.85s) with the new interval; not overdue, so no stagger
		if err := cfg.SetInterval(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		advance(4 * time.Second)
		if n := len(calls()); n != 6 {
			t.Errorf("pinged before the new 5s interval elapsed: %d calls", n)
		}
		advance(time.Second)
		last := calls()
		if len(last) != 7 || last[6].timeout != 5*time.Second || last[6].at.Sub(t0) != 6850*time.Millisecond {
			t.Errorf("after 5s: %+v, want a 7th ping at 6.85s with a 5s timeout", last)
		}
		if s := d.Snapshot(); s.Snt != 7 || s.Loss != 0 || s.LastRTT != 7 {
			t.Errorf("Snt=%d Loss=%d LastRTT=%v, want 7/0/7", s.Snt, s.Loss, s.LastRTT)
		}
		if b := gotBounds(); len(b) != 1 {
			t.Errorf("stagger bounds %v, want only the overdue one", b)
		}
	})
	if sessions != 0 {
		t.Errorf("fallbackWorker created %d native sessions, want 0", sessions)
	}
}

// An interval change during a system ping doesn't cancel it and the result is counted as usual; SetProbe still cancels and returns to deviceWorker.
func TestFallbackInFlightPingSurvivesIntervalChange(t *testing.T) {
	useTimedPing(t, 300*time.Millisecond)
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 1s\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		changed := make(chan fallbackExit, 1)
		goWorker(t, func(ctx context.Context) { changed <- worker{d, 0, cfg.probe}.fallbackWorker(ctx, testAddr, 0) })

		advance(100 * time.Millisecond)
		if err := cfg.SetInterval(2 * time.Second); err != nil {
			t.Fatal(err)
		}
		advance(250 * time.Millisecond)
		if s := d.Snapshot(); s.Snt != 1 || s.LastRTT != 7 {
			t.Fatalf("in-flight ping across SetInterval: Snt=%d LastRTT=%v, want 1/7", s.Snt, s.LastRTT)
		}

		advance(1800 * time.Millisecond) // the second ping is sent at 2s and finishes at 2.3s; it is in flight now
		if err := cfg.SetProbe(ProbeOptions{Size: 512}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case c := <-changed:
			if c != fallbackChanged {
				t.Errorf("fallbackWorker = %v, want fallbackChanged", c)
			}
		default:
			t.Fatal("fallbackWorker kept running after SetProbe")
		}
		if s := d.Snapshot(); s.Snt != 0 {
			t.Errorf("canceled ping was recorded after SetProbe: Snt=%d", s.Snt)
		}
	})
}

// A fallback ping watches for SetProbe with context.AfterFunc, not a goroutine of its own,
// and SetProbe still cancels it.
func TestFallbackPingStartsNoWatcherGoroutine(t *testing.T) {
	useTimedPing(t, 300*time.Millisecond)
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 1s\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		exit := make(chan fallbackExit, 1)
		goWorker(t, func(ctx context.Context) { exit <- worker{d, 0, cfg.probe}.fallbackWorker(ctx, testAddr, 0) })

		advance(100 * time.Millisecond) // the first ping is in flight
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		n := 0
		for g := range strings.SplitSeq(string(buf), "\n\n") {
			if strings.Contains(g, "pingUntilChanged") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d goroutines in pingUntilChanged during a ping, want only the worker:\n%s", n, buf)
		}

		if err := cfg.SetProbe(ProbeOptions{Size: 512}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case c := <-exit:
			if c != fallbackChanged {
				t.Errorf("fallbackWorker = %v, want fallbackChanged", c)
			}
		default:
			t.Fatal("SetProbe did not cancel the in-flight ping")
		}
		if s := d.Snapshot(); s.Snt != 0 {
			t.Errorf("canceled ping was recorded: Snt=%d", s.Snt)
		}
	})
}

// fallback: an RTT reported by the system ping above the explicit timeout is recorded as loss, like native.
func TestFallbackLateReplyBeyondTimeoutIsLoss(t *testing.T) {
	useSessionFactory(t, func(netip.Addr, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) {
		return nil, errors.New("no icmp")
	})
	useFakePing(t, "64 bytes from 192.0.2.1: icmp_seq=1 ttl=64 time=600 ms")
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 1s\ntimeout: 300ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0, cfg.probe}.fallbackWorker(ctx, testAddr, 0) })
		advance(1500 * time.Millisecond)
		if s := d.Snapshot(); s.Snt == 0 || s.Loss != s.Snt || s.HasRTT {
			t.Fatalf("a 600 ms reply with a 300 ms timeout must count as loss: %+v", s)
		}
	})
}

// stampedSession records its creation time and the config the worker passed; Run sends its first probe at once (like cadenceSession).
type stampedSession struct {
	at       time.Time
	ip       string
	interval time.Duration
	opts     ProbeOptions
}

// useStampedSessions replaces newEchoSession with cadenceSession (replies at once with 1ms) and records each session's creation time.
func useStampedSessions(t *testing.T) (created func() []stampedSession) {
	t.Helper()
	var mu sync.Mutex
	var got []stampedSession
	useSessionFactory(t, func(ip netip.Addr, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		got = append(got, stampedSession{time.Now(), ip.String(), interval, opts})
		mu.Unlock()
		return &cadenceSession{h: h, interval: interval, rtt: time.Millisecond, stop: make(chan struct{})}, nil
	})
	return func() []stampedSession {
		mu.Lock()
		defer mu.Unlock()
		return append([]stampedSession(nil), got...)
	}
}

// cyclingStagger returns 0, bound/n, 2*bound/n, ... in call order (cycling) and records each bound.
func cyclingStagger(t *testing.T, n int) (bounds func() []time.Duration) {
	t.Helper()
	var mu sync.Mutex
	var got []time.Duration
	useStagger(t, func(bound time.Duration) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		k := len(got) % n
		got = append(got, bound)
		return bound * time.Duration(k) / time.Duration(n)
	})
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), got...)
	}
}

const fourDevices = "interval: 100ms\ndevices:\n" +
	"  - {name: a, ip: 192.0.2.1}\n  - {name: b, ip: 192.0.2.2}\n" +
	"  - {name: c, ip: 192.0.2.3}\n  - {name: d, ip: 192.0.2.4}\n"

// After SetInterval the targets' native sessions aren't rebuilt at the same instant: each first staggers over [0, min(new interval, 1s)),
// so the new sessions' first probes spread over that period instead of all sending at the moment of change.
func TestIntervalChangeStaggersNativeRebuild(t *testing.T) {
	created := useStampedSessions(t)
	bounds := cyclingStagger(t, 4)
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, fourDevices)
		for _, d := range cfg.Devices {
			goWorker(t, func(ctx context.Context) { worker{d, 0, cfg.probe}.deviceWorker(ctx, netip.MustParseAddr(d.IP)) })
		}
		advance(time.Second)
		if n := len(created()); n != 4 {
			t.Fatalf("sessions at start: %d, want 4", n)
		}

		changeAt := time.Now()
		if err := cfg.SetInterval(2 * time.Second); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := len(created()) - 4; n != 1 { // only the one that drew 0
			t.Errorf("%d sessions rebuilt at the instant of the change, want only the one with offset 0", n)
		}
		advance(time.Second)

		rebuilt := created()[4:]
		if len(rebuilt) != 4 {
			t.Fatalf("rebuilt sessions: %d, want 4", len(rebuilt))
		}
		at := map[time.Duration]string{}
		ips := map[string]bool{}
		for _, s := range rebuilt {
			off := s.at.Sub(changeAt)
			if off < 0 || off >= time.Second || s.interval != 2*time.Second {
				t.Errorf("%s rebuilt %s after the change with %s, want within [0, 1s) at 2s", s.ip, off, s.interval)
			}
			at[off] = s.ip
			ips[s.ip] = true
		}
		if len(at) != 4 || len(ips) != 4 {
			t.Errorf("rebuilds not spread out: offsets %v", at)
		}
		for i, b := range bounds()[4:] {
			if b != time.Second { // min(2s, 1s)
				t.Errorf("stagger bound %d after the change = %s, want 1s", i, b)
			}
		}
		for _, d := range cfg.Devices {
			if s := d.Snapshot(); s.Loss != 0 {
				t.Errorf("%s: Loss=%d after the staggered rebuild", d.Name, s.Loss)
			}
		}
	})
}

// If ctx is cancelled during the stagger wait, the worker exits at once without creating a new session.
func TestStaggerWaitCanceled(t *testing.T) {
	created := useStampedSessions(t)
	useStagger(t, func(bound time.Duration) time.Duration { return bound - 1 })
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker{d, 0, cfg.probe}.deviceWorker(ctx, netip.MustParseAddr(d.IP))
		}()
		advance(time.Second)
		if err := cfg.SetInterval(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		advance(100 * time.Millisecond) // in the middle of the 1s stagger
		start := time.Now()
		cancel()
		<-done
		if waited := time.Since(start); waited != 0 {
			t.Errorf("worker took %s to stop during the stagger", waited)
		}
		if n := len(created()); n != 1 {
			t.Errorf("sessions: %d, want only the initial one", n)
		}
	})
}

// If the interval changes again during the stagger wait: re-stagger with the latest interval, rebuild only once with it (holding i doesn't send an extra probe per keypress).
func TestStaggerWaitFollowsLatestInterval(t *testing.T) {
	created := useStampedSessions(t)
	var mu sync.Mutex
	var bounds []time.Duration
	useStagger(t, func(bound time.Duration) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		bounds = append(bounds, bound)
		return bound / 2
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0, cfg.probe}.deviceWorker(ctx, netip.MustParseAddr(d.IP)) })
		advance(time.Second)

		if err := cfg.SetInterval(2 * time.Second); err != nil { // stagger 1s/2 = 500ms
			t.Fatal(err)
		}
		advance(200 * time.Millisecond)
		second := time.Now()
		if err := cfg.SetInterval(600 * time.Millisecond); err != nil { // re-stagger 600ms/2 = 300ms
			t.Fatal(err)
		}
		advance(250 * time.Millisecond)
		if n := len(created()); n != 1 {
			t.Fatalf("rebuilt before the new stagger elapsed: %d sessions", n)
		}
		advance(100 * time.Millisecond)
		got := created()
		if len(got) != 2 || got[1].interval != 600*time.Millisecond || got[1].at.Sub(second) != 300*time.Millisecond {
			t.Fatalf("sessions %+v, want one rebuild at 600ms, 300ms after the second change", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bounds) != 3 || bounds[1] != time.Second || bounds[2] != 600*time.Millisecond {
			t.Errorf("stagger bounds %v, want [100ms 1s 600ms]", bounds)
		}
	})
}
