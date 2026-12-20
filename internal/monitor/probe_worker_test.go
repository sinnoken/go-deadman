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

// 探測設定（大小、DF）在 worker 中的傳遞與變更。與 worker_test.go 相同，seam 一律在外層 t 替換。

func loadProbeConfig(t *testing.T, yaml string) Config {
	t.Helper()
	cfg, err := LoadConfig([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// scriptedSession 在 Run 開始時執行 start，Stop 之後、Run 回傳之前執行 afterStop
// （模擬 Stop 途中才到的晚到回覆）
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

// 執行中 SetProbe：native session 以新設定重建恰好一次，舊 session 的結果（含 Stop 途中
// 才到的晚到回覆與尚在途中的探測）都不計入重設後的統計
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
					h.onSend(1) // 變更前仍在途中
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
		// 在 bubble 內載入：設定變更的 channel 必須屬於 bubble，worker 的 select 才算 durable 阻塞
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
		advance(3 * time.Second) // 遠超過逾時：舊 session 的 seq 1 若還被追蹤就會記成丟包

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

// 結算時 epoch 不符（SetProbe 已重設）的結果一律丟棄；ResetStats 不影響 epoch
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

// issue #40：兩次 SetProbe 交錯、較舊版本的重設晚到時，epoch 不可倒退，
// 也不可清掉新版本已記下的結果；否則新 session 的結果全被丟棄，目標停在 SNT 0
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

// native 的需要分段：與回覆一樣每個序號只結算一次，計為丟包並標記 FragNeeded
func TestNativeFragNeededSettlesOnce(t *testing.T) {
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(0)
		h.onRecv(0, 5*time.Millisecond)
		h.onSend(1)
		h.onFragNeeded(1)
		h.onFragNeeded(1)               // 重複不可再計
		h.onRecv(1, 5*time.Millisecond) // 已結算，忽略
		h.onFragNeeded(9)               // 沒送出過的序號，忽略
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

// useRecordingPing 替換 runPing：記錄每次的設定，回傳 reply(opts)
func useRecordingPing(t *testing.T, reply func(ctx context.Context, opts ProbeOptions) string) (calls func() []pingCall) {
	t.Helper()
	var mu sync.Mutex
	var got []pingCall
	orig := runPing
	t.Cleanup(func() { runPing = orig })
	runPing = func(ctx context.Context, _ netip.Addr, _ time.Duration, opts ProbeOptions) string {
		mu.Lock()
		got = append(got, pingCall{opts})
		mu.Unlock()
		return reply(ctx, opts)
	}
	return func() []pingCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]pingCall(nil), got...)
	}
}

// fallback 在設定變更後的下一次探測就使用新的大小；在途的系統 ping 被取消且不計入，
// 並會先以新設定重試 native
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
			<-ctx.Done() // 卡住的 ping：只能靠設定變更（或結束）取消
			return "Reply from 192.0.2.1: bytes=512 time=99ms TTL=64"
		}
		return "Reply from 192.0.2.1: bytes=1472 time=9ms TTL=64"
	})
	synctest.Test(t, func(t *testing.T) {
		// 在 bubble 內載入：設定變更的 channel 必須屬於 bubble，worker 的 select 才算 durable 阻塞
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
		advance(5 * time.Second) // 512 的 ping 一直卡住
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

// fallback 的需要分段：只有設了 DF 才把「Message too long」等訊息當成需要分段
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

// pro-bing 無法設定 DF、也沒有自有 session 的平台（FreeBSD 等）：設了 DF 的 IPv4 目標不建立 native session，
// 改用支援 DF 的系統 ping，而不是送出可被分段的封包。建立 session 前就回傳錯誤，不會開 socket。
func TestDFUnsupportedUsesSystemPing(t *testing.T) {
	origDF := proBingDF
	t.Cleanup(func() { proBingDF = origDF })
	proBingDF = false
	useSessionFactory(t, newProBingSession) // Windows 上預設是 IcmpSendEcho，這裡要測 pro-bing
	calls := useRecordingPing(t, func(context.Context, ProbeOptions) string {
		return "64 bytes from 192.0.2.1: icmp_seq=0 ttl=64 time=3.5 ms"
	})
	synctest.Test(t, func(t *testing.T) {
		// 在 bubble 內載入：設定變更的 channel 必須屬於 bubble，worker 的 select 才算 durable 阻塞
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
	// IPv6 不受 DF 影響（effectiveDF），照常建立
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

	// 沒設 DF 時 EMSGSIZE 不是需要分段（只記為已送出，之後逾時算丟包）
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

// Start 把 Config 的探測設定交給 worker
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
		// 在 bubble 內載入：設定變更的 channel 必須屬於 bubble，worker 的 select 才算 durable 阻塞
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

// 設定在讀取之後、session 建立之前就變更時，不以舊設定建立 session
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

// 回歸測試：SetProbe 關閉 changed 之後、重設該目標之前，worker 已用新設定重建 session。
// 舊做法讓 worker 另外讀 Device 的 epoch，拿到舊值，之後所有結果被丟棄，目標停在 Snt=0。
func TestRebuildBeforeResetStillRecords(t *testing.T) {
	noStagger(t) // 重建必須發生在 resetForProbe 之前，才重現原本的競態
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
		synctest.Wait() // worker 先醒來，以新設定重建 session
		d.resetForProbe(gen)
		advance(5 * time.Second)

		if s := d.Snapshot(); s.Snt == 0 {
			t.Fatalf("target stuck after a probe change: epoch=%d Snt=%d", d.epoch(), s.Snt)
		}
	})
}
