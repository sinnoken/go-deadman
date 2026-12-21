package monitor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// Passing and changing the probe config (size, DF) in the worker. As in worker_test.go, seams are always replaced on the outer t.

func loadProbeConfig(t *testing.T, yaml string) Config {
	t.Helper()
	cfg, err := LoadConfig([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// scriptedSession runs start when Run begins and afterStop after Stop and before Run returns
// (simulating a late reply that arrives during Stop).
type scriptedSession struct {
	h                echoHandlers
	start, afterStop func(h echoHandlers)
	stop             chan struct{}
	once             sync.Once
}

func (s *scriptedSession) Run() error {
	if s.start != nil {
		s.start(s.h)
	}
	<-s.stop
	if s.afterStop != nil {
		s.afterStop(s.h)
	}
	return nil
}

func (s *scriptedSession) Stop() { s.once.Do(func() { close(s.stop) }) }

// SetProbe at run time: the native session is rebuilt with the new config exactly once, and results of the old session (including late replies
// arriving during Stop and probes still in flight) are not counted in the stats after the reset.
func TestNativeRebuildsSessionOnProbeChange(t *testing.T) {
	var mu sync.Mutex
	var created []ProbeOptions
	useSessionFactory(t, func(_ netip.Addr, _ time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		created = append(created, opts)
		n := len(created)
		mu.Unlock()
		if n == 1 {
			return &scriptedSession{
				h: h,
				start: func(h echoHandlers) {
					h.onSend(0)
					h.onRecv(0, 10*time.Millisecond)
					h.onSend(1) // still in flight before the change
				},
				afterStop: func(h echoHandlers) { h.onRecv(1, 20*time.Millisecond) },
				stop:      make(chan struct{}),
			}, nil
		}
		return &scriptedSession{
			h: h,
			start: func(h echoHandlers) {
				h.onSend(0)
				h.onRecv(0, 42*time.Millisecond)
			},
			stop: make(chan struct{}),
		}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		// load inside the bubble: the config-change channel must belong to it for the worker's select to count as durably blocked
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - ip: 192.0.2.1\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, cfg.probe}.deviceWorker(ctx, testAddr) })

		advance(300 * time.Millisecond)
		if s := d.Snapshot(); s.Snt != 1 || s.LastRTT != 10 {
			t.Fatalf("before change: Snt=%d LastRTT=%v, want 1/10", s.Snt, s.LastRTT)
		}

		want := ProbeOptions{Size: 1472, DF: true}
		if err := cfg.SetProbe(want); err != nil {
			t.Fatal(err)
		}
		advance(3 * time.Second) // far beyond the timeout: if the old session's seq 1 were still tracked it would be recorded as loss

		s := d.Snapshot()
		if s.Snt != 1 || s.Loss != 0 || s.LastRTT != 42 || !s.Native {
			t.Errorf("after change: Snt=%d Loss=%d LastRTT=%v Native=%v, want 1/0/42/true", s.Snt, s.Loss, s.LastRTT, s.Native)
		}
	})

	mu.Lock()
	defer mu.Unlock()
	if len(created) != 2 || created[0] != (ProbeOptions{Size: DefaultSize}) || created[1] != (ProbeOptions{Size: 1472, DF: true}) {
		t.Errorf("sessions created with %+v, want exactly [default, 1472+DF]", created)
	}
}

// A result whose epoch doesn't match when settled (SetProbe reset it) is always dropped; ResetStats doesn't affect the epoch.
func TestRecordDropsStaleEpoch(t *testing.T) {
	d := &Device{}
	old := d.epoch()
	if !d.record(old, resultOK, 5, true) {
		t.Fatal("current epoch must be recorded")
	}
	d.ResetStats()
	if !d.record(old, resultOK, 5, true) {
		t.Fatal("ResetStats must not invalidate in-flight results")
	}
	d.resetForProbe(old + 1)
	if s := d.Snapshot(); s.Snt != 0 {
		t.Fatalf("resetForProbe must clear stats: Snt=%d", s.Snt)
	}
	for _, res := range []probeResult{resultOK, resultLoss, resultFragNeeded} {
		if d.record(old, res, 5, true) {
			t.Errorf("stale result %v was recorded", res)
		}
	}
	if s := d.Snapshot(); s.Snt != 0 {
		t.Errorf("stale results changed stats: Snt=%d", s.Snt)
	}
	if !d.record(d.epoch(), resultFragNeeded, 0, false) {
		t.Fatal("new epoch must be recorded")
	}
	if s := d.Snapshot(); !s.FragNeeded || s.Loss != 1 || s.Native {
		t.Errorf("frag-needed result: %+v", s)
	}
}

// issue #40: when two SetProbe calls interleave and the reset for the older version arrives late, the epoch must not go backwards
// nor wipe results the newer version already recorded; otherwise every result of the new session is dropped and the target sticks at SNT 0.
func TestResetForProbeOutOfOrder(t *testing.T) {
	d := &Device{}
	if !d.resetForProbe(2) {
		t.Fatal("newer generation must be applied")
	}
	if !d.record(2, resultOK, 5, true) {
		t.Fatal("result of generation 2 must be recorded")
	}
	if d.resetForProbe(1) {
		t.Error("older generation arriving late must be ignored")
	}
	if d.resetForProbe(2) {
		t.Error("the same generation must not reset twice")
	}
	if got := d.epoch(); got != 2 {
		t.Errorf("epoch = %d, want 2", got)
	}
	if s := d.Snapshot(); s.Snt != 1 {
		t.Errorf("late reset cleared the new generation's stats: Snt=%d", s.Snt)
	}
	if !d.record(2, resultOK, 6, true) {
		t.Error("generation 2 must still be recorded after the late reset")
	}
	if d.record(1, resultOK, 6, true) {
		t.Error("generation 1 must stay stale")
	}
}

// native needs-fragmentation: like a reply, settled once per sequence, counted as loss and flagged FragNeeded.
func TestNativeFragNeededSettlesOnce(t *testing.T) {
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(0)
		h.onRecv(0, 5*time.Millisecond)
		h.onSend(1)
		h.onFragNeeded(1)
		h.onFragNeeded(1)               // a duplicate must not count again
		h.onRecv(1, 5*time.Millisecond) // already settled, ignored
		h.onFragNeeded(9)               // a sequence never sent, ignored
	}, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		stop := startNative(d, testInterval)
		advance(2 * time.Second)
		s := d.Snapshot()
		if s.Snt != 2 || s.Loss != 1 || s.LastOK || !s.FragNeeded || !s.Native {
			t.Errorf("Snt=%d Loss=%d LastOK=%v FragNeeded=%v Native=%v, want 2/1/false/true/true",
				s.Snt, s.Loss, s.LastOK, s.FragNeeded, s.Native)
		}
		if !stop() {
			t.Error("runNative should report clean shutdown after cancel")
		}
	})
}

type pingCall struct {
	opts ProbeOptions
}

// useRecordingPing replaces runPing: records the config of each call and returns reply(opts).
func useRecordingPing(t *testing.T, reply func(ctx context.Context, opts ProbeOptions) string) (calls func() []pingCall) {
	t.Helper()
	var mu sync.Mutex
	var got []pingCall
	orig := runPing
	t.Cleanup(func() { runPing = orig })
	runPing = func(ctx context.Context, _ netip.Addr, _ time.Duration, opts ProbeOptions) (string, error) {
		mu.Lock()
		got = append(got, pingCall{opts})
		mu.Unlock()
		return reply(ctx, opts), nil
	}
	return func() []pingCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]pingCall(nil), got...)
	}
}

// fallback uses the new size on the first probe after a config change; the in-flight system ping is cancelled and not counted,
// and native is retried first with the new config.
func TestFallbackPicksUpNewOptions(t *testing.T) {
	var mu sync.Mutex
	var sessions []ProbeOptions
	useSessionFactory(t, func(_ netip.Addr, _ time.Duration, opts ProbeOptions, _ echoHandlers) (echoSession, error) {
		mu.Lock()
		sessions = append(sessions, opts)
		mu.Unlock()
		return nil, errors.New("no icmp")
	})
	calls := useRecordingPing(t, func(ctx context.Context, opts ProbeOptions) string {
		if opts.Size == DefaultSize && ctx.Err() == nil {
			return "Reply from 192.0.2.1: bytes=56 time=7ms TTL=64"
		}
		if opts.Size == 512 {
			<-ctx.Done() // a stuck ping: only a config change (or shutdown) can cancel it
			return "Reply from 192.0.2.1: bytes=512 time=99ms TTL=64"
		}
		return "Reply from 192.0.2.1: bytes=1472 time=9ms TTL=64"
	})
	synctest.Test(t, func(t *testing.T) {
		// load inside the bubble: the config-change channel must belong to it for the worker's select to count as durably blocked
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - ip: 192.0.2.1\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, cfg.probe}.deviceWorker(ctx, testAddr) })

		advance(time.Second)
		if s := d.Snapshot(); s.Snt < 2 || s.LastRTT != 7 || s.Native {
			t.Fatalf("default size: Snt=%d LastRTT=%v Native=%v", s.Snt, s.LastRTT, s.Native)
		}

		if err := cfg.SetProbe(ProbeOptions{Size: 512}); err != nil {
			t.Fatal(err)
		}
		advance(5 * time.Second) // the 512 ping stays stuck
		if s := d.Snapshot(); s.Snt != 0 {
			t.Fatalf("hung ping recorded something: Snt=%d", s.Snt)
		}
		n512 := len(calls())

		if err := cfg.SetProbe(ProbeOptions{Size: 1472}); err != nil {
			t.Fatal(err)
		}
		advance(time.Second)
		s := d.Snapshot()
		if s.Snt < 2 || s.Loss != 0 || s.LastRTT != 9 {
			t.Errorf("after change: Snt=%d Loss=%d LastRTT=%v, want >=2/0/9 (canceled 99ms reply must not count)", s.Snt, s.Loss, s.LastRTT)
		}
		got := calls()
		if got[n512-1].opts.Size != 512 || got[n512].opts.Size != 1472 {
			t.Errorf("ping sizes around the change: %v", got)
		}
		for _, c := range got[n512:] {
			if c.opts.Size != 1472 {
				t.Errorf("ping after change used %+v", c.opts)
			}
		}
	})

	mu.Lock()
	defer mu.Unlock()
	if len(sessions) != 3 || sessions[1].Size != 512 || sessions[2].Size != 1472 {
		t.Errorf("native retried with %+v, want once per setting", sessions)
	}
}

// fallback needs-fragmentation: messages like "Message too long" count as needs-fragmentation only when DF is set.
func TestFallbackFragNeeded(t *testing.T) {
	for _, df := range []bool{true, false} {
		t.Run(map[bool]string{true: "df", false: "no df"}[df], func(t *testing.T) {
			useRecordingPing(t, func(context.Context, ProbeOptions) string {
				return "PING 192.0.2.1 (192.0.2.1) 1472(1500) bytes of data.\nping: local error: message too long, mtu=1400\n"
			})
			yaml := "interval: 100ms\nsize: 1472\ndevices:\n  - ip: 192.0.2.1\n"
			if df {
				yaml = "df: true\n" + yaml
			}
			synctest.Test(t, func(t *testing.T) {
				cfg := loadProbeConfig(t, yaml)
				d := cfg.Devices[0]
				goWorker(t, func(ctx context.Context) {
					worker{d, 0.1, cfg.probe}.fallbackWorker(ctx, testAddr, 0)
				})
				advance(time.Second)
				s := d.Snapshot()
				if s.Snt < 1 || s.Loss != s.Snt || s.FragNeeded != df || s.Native {
					t.Errorf("Snt=%d Loss=%d FragNeeded=%v Native=%v, want FragNeeded=%v", s.Snt, s.Loss, s.FragNeeded, s.Native, df)
				}
			})
		})
	}
}

// On platforms where pro-bing can't set DF and there's no own session (FreeBSD etc.): an IPv4 target with DF creates no native session
// and uses the DF-capable system ping instead of sending fragmentable packets. The error is returned before a session is created, so no socket is opened.
func TestDFUnsupportedUsesSystemPing(t *testing.T) {
	origDF := proBingDF
	t.Cleanup(func() { proBingDF = origDF })
	proBingDF = false
	useSessionFactory(t, newProBingSession) // on Windows the default is IcmpSendEcho; this test needs pro-bing
	calls := useRecordingPing(t, func(context.Context, ProbeOptions) string {
		return "64 bytes from 192.0.2.1: icmp_seq=0 ttl=64 time=3.5 ms"
	})
	synctest.Test(t, func(t *testing.T) {
		// load inside the bubble: the config-change channel must belong to it for the worker's select to count as durably blocked
		cfg := loadProbeConfig(t, "interval: 100ms\nsize: 1472\ndf: true\ndevices:\n  - ip: 192.0.2.1\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, cfg.probe}.deviceWorker(ctx, testAddr) })
		advance(time.Second)
		if s := d.Snapshot(); s.Snt < 1 || s.Native || s.LastRTT != 3.5 {
			t.Errorf("Snt=%d Native=%v LastRTT=%v", s.Snt, s.Native, s.LastRTT)
		}
	})
	got := calls()
	if len(got) == 0 || got[0].opts != (ProbeOptions{Size: 1472, DF: true}) {
		t.Errorf("system ping options: %v", got)
	}
}

func TestNewProBingSessionOptions(t *testing.T) {
	origDF := proBingDF
	t.Cleanup(func() { proBingDF = origDF })
	df := ProbeOptions{Size: 1000, DF: true}

	proBingDF = false
	if _, err := newProBingSession(netip.MustParseAddr("192.0.2.1"), time.Second, df, echoHandlers{}); !errors.Is(err, errDFUnsupported) {
		t.Errorf("IPv4 with DF on an unsupported platform: err=%v, want errDFUnsupported", err)
	}
	// IPv6 is unaffected by DF (effectiveDF) and is created as usual
	sess, err := newProBingSession(netip.MustParseAddr("2001:db8::1"), time.Second, df, echoHandlers{})
	if err != nil {
		t.Fatalf("IPv6 ignores DF: %v", err)
	}
	if p := sess.(*probing.Pinger); p.Size != 1000 {
		t.Errorf("Size=%d, want 1000", p.Size)
	}

	proBingDF = true
	var sent, frag []int
	h := echoHandlers{
		onSend:       func(seq int) { sent = append(sent, seq) },
		onRecv:       func(int, time.Duration) {},
		onFragNeeded: func(seq int) { frag = append(frag, seq) },
	}
	sess, err = newProBingSession(netip.MustParseAddr("192.0.2.1"), time.Second, df, h)
	if err != nil {
		t.Fatal(err)
	}
	p := sess.(*probing.Pinger)
	emsgsize := &net.OpError{Op: "write", Err: os.NewSyscallError("sendto", syscall.EMSGSIZE)}
	p.OnSendError(&probing.Packet{Seq: 3}, emsgsize)
	p.OnSendError(&probing.Packet{Seq: 4}, errors.New("network is unreachable"))
	if len(sent) != 2 || sent[0] != 3 || sent[1] != 4 || len(frag) != 1 || frag[0] != 3 {
		t.Errorf("send errors: sent=%v frag=%v, want [3 4]/[3]", sent, frag)
	}

	// without DF, EMSGSIZE isn't needs-fragmentation (only recorded as sent, then loss on timeout)
	sent, frag = nil, nil
	sess, err = newProBingSession(netip.MustParseAddr("192.0.2.1"), time.Second, ProbeOptions{Size: 9000}, h)
	if err != nil {
		t.Fatal(err)
	}
	sess.(*probing.Pinger).OnSendError(&probing.Packet{Seq: 5}, emsgsize)
	if len(sent) != 1 || len(frag) != 0 {
		t.Errorf("EMSGSIZE without DF: sent=%v frag=%v", sent, frag)
	}
}

// Start hands the Config's probe settings to the worker.
func TestStartPassesProbeOptions(t *testing.T) {
	var mu sync.Mutex
	var got []ProbeOptions
	useSessionFactory(t, func(_ netip.Addr, _ time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		got = append(got, opts)
		mu.Unlock()
		return &fakeSession{h: h, stop: make(chan struct{})}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		// load inside the bubble: the config-change channel must belong to it for the worker's select to count as durably blocked
		cfg := loadProbeConfig(t, "interval: 100ms\nsize: 256\ndf: true\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		ctx, cancel := context.WithCancel(context.Background())
		wait := cfg.Start(ctx)
		advance(time.Second)
		cancel()
		wait()
	})
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != (ProbeOptions{Size: 256, DF: true}) {
		t.Errorf("session options %+v", got)
	}
}

// If the config changes after it is read but before the session is created, don't create the session with the old config.
func TestWorkersRestartWhenChangedBeforeStart(t *testing.T) {
	useSessionFactory(t, func(netip.Addr, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) {
		t.Error("session must not be created with stale options")
		return nil, errors.New("unreachable")
	})
	// Simulate a stale snapshot: its generation context or interval signal has already fired.
	for name, makeStale := range map[string]func(p *probeState){
		"probe":    func(p *probeState) { p.genCancel() },
		"interval": func(p *probeState) { close(p.intervalChanged) },
	} {
		stale := newTestProbe(testInterval)
		makeStale(stale)
		if got := (worker{d: &Device{}, probe: stale}).runNative(context.Background(), testAddr); got != nativeChanged {
			t.Errorf("%s: runNative = %v, want nativeChanged", name, got)
		}
		if got := (worker{&Device{}, 0.1, stale}).fallbackWorker(context.Background(), testAddr, 0); got != fallbackChanged {
			t.Errorf("%s: fallbackWorker = %v, want fallbackChanged", name, got)
		}
	}
}

// Regression test: after SetProbe closes changed but before it resets the target, the worker has already rebuilt the session with the new config.
// The old approach had the worker read the Device epoch separately, got the old value, and then every result was dropped, leaving the target at Snt=0.
func TestRebuildBeforeResetStillRecords(t *testing.T) {
	noStagger(t) // the rebuild must happen before resetForProbe to reproduce the original race
	useSessionFactory(t, func(_ netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		return &scriptedSession{h: h, start: func(h echoHandlers) {
			h.onSend(0)
			h.onRecv(0, 5*time.Millisecond)
			h.onSend(1)
		}, stop: make(chan struct{})}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - name: a\n    ip: 192.0.2.1\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, cfg.probe}.deviceWorker(ctx, testAddr) })
		advance(300 * time.Millisecond)

		gen, _ := cfg.probe.set(ProbeOptions{Size: 1472})
		synctest.Wait() // the worker wakes first and rebuilds the session with the new config
		d.resetForProbe(gen)
		advance(5 * time.Second)

		if s := d.Snapshot(); s.Snt == 0 {
			t.Fatalf("target stuck after a probe change: epoch=%d Snt=%d", d.epoch(), s.Snt)
		}
	})
}
