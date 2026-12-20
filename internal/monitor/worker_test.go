package monitor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// 這些測試會替換套件層級的 newEchoSession / runPing / lookup*，因此不可平行執行。
//
// 計時相關的測試都在 synctest bubble 中以假時間執行（time.Sleep 立即推進、synctest.Wait 等其他
// goroutine 靜止），結果與機器快慢無關。seam 一律用「外層」t 替換：外層的 Cleanup 在
// synctest.Test 回傳後才執行，此時 bubble 內所有 goroutine 都已結束，還原時不會與 worker 競爭。

const testInterval = 100 * time.Millisecond

// newTestProbe returns default probe settings at interval, for tests that skip LoadConfig.
// In a synctest bubble, call it inside the bubble so its change channel belongs there.
func newTestProbe(interval time.Duration) *probeState {
	return newProbeState(ProbeOptions{Size: DefaultSize}, interval)
}

// fakeSession 依 script 呼叫 handler，之後阻塞到 Stop；runErr 非 nil 時 Run 立即回傳該錯誤
type fakeSession struct {
	h       echoHandlers
	script  func(h echoHandlers)
	runErr  error
	stop    chan struct{}
	stopped sync.Once
}

func (f *fakeSession) Run() error {
	if f.runErr != nil {
		return f.runErr
	}
	if f.script != nil {
		f.script(f.h)
	}
	<-f.stop
	return nil
}

func (f *fakeSession) Stop() { f.stopped.Do(func() { close(f.stop) }) }

// useSessionFactory 替換 newEchoSession，並在 t 結束時還原
func useSessionFactory(t *testing.T, f func(ip netip.Addr, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error)) {
	t.Helper()
	orig := newEchoSession
	t.Cleanup(func() { newEchoSession = orig })
	newEchoSession = f
}

func useFakeSession(t *testing.T, script func(h echoHandlers), runErr error) {
	t.Helper()
	useSessionFactory(t, func(_ netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		return &fakeSession{h: h, script: script, runErr: runErr, stop: make(chan struct{})}, nil
	})
}

func useFakePing(t *testing.T, out string) {
	t.Helper()
	orig := runPing
	t.Cleanup(func() { runPing = orig })
	runPing = func(ctx context.Context, _ netip.Addr, _ time.Duration, _ ProbeOptions) string {
		if ctx.Err() != nil {
			return ""
		}
		return out
	}
}

func useLookupIP(t *testing.T, f func(ctx context.Context, host string) ([]net.IP, error)) {
	t.Helper()
	orig := lookupIP
	t.Cleanup(func() { lookupIP = orig })
	lookupIP = f
}

func useLookupAddr(t *testing.T, f func(ctx context.Context, addr string) ([]string, error)) {
	t.Helper()
	orig := lookupAddr
	t.Cleanup(func() { lookupAddr = orig })
	lookupAddr = f
}

// goWorker 在背景執行 fn；cleanup 時先取消並等它結束，之後才還原被替換的全域函式
// （t.Cleanup 為後進先出，所以必須在 useFake* 之後呼叫）。
// 在 synctest bubble 中傳入 bubble 的 t 即可：cleanup 在 bubble 內執行，逾時用的是假時間。
func goWorker(t *testing.T, fn func(ctx context.Context)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		fn(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("worker did not stop after cancel")
		}
	})
}

// advance 在 bubble 內推進假時間 d，並等其他 goroutine 處理完畢
func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// startNative 在 bubble 內以預設探測設定啟動 runNative；回傳的 stop 取消 ctx，
// 並回報 runNative 是否因取消而結束
func startNative(d *Device, interval time.Duration) (stop func() bool) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan nativeExit, 1)
	go func() { done <- worker{d: d, probe: newTestProbe(interval)}.runNative(ctx, netip.MustParseAddr("192.0.2.1")) }()
	return func() bool {
		cancel()
		return <-done == nativeCanceled
	}
}

func TestNativeSettlesEachSequenceOnce(t *testing.T) {
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(0)
		h.onRecv(0, 10*time.Millisecond)
		h.onSend(1) // 永遠沒有回覆 → 逾時丟包
		h.onSend(2)
		h.onRecv(2, 30*time.Millisecond)
		h.onRecv(2, 30*time.Millisecond) // 重複回覆不可再計
	}, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		stop := startNative(d, testInterval)

		advance(probeTimeout(testInterval) + 100*time.Millisecond)
		s := d.Snapshot()
		if s.Snt != 3 || s.Loss != 1 || !s.Native || s.AvgRTT != 20 {
			t.Errorf("Snt=%d Loss=%d Native=%v AvgRTT=%v", s.Snt, s.Loss, s.Native, s.AvgRTT)
		}
		if !stop() {
			t.Error("runNative should report clean shutdown after cancel")
		}
	})
}

// issue #17：網路在執行中斷線時，pro-bing 每一輪都以同一個序號重送（送出失敗不遞增序號）。
// 每一輪都要記一次丟包，而不是停在最後一次的 RTT；網路恢復後同一序號送出成功、照常記成功。
func TestNativeSendErrorsKeepRecordingLoss(t *testing.T) {
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(4)
		h.onRecv(4, 10*time.Millisecond)
		for range 5 { // t=1s…5s：斷線，pro-bing 的 OnSendError 每一輪都回報 seq 5
			time.Sleep(time.Second)
			h.onSend(5)
		}
		time.Sleep(time.Second) // t=6s：網路恢復，seq 5 送出成功並收到回覆
		h.onSend(5)
		h.onRecv(5, 20*time.Millisecond)
	}, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		stop := startNative(d, time.Second)

		// t=5.5s：t=1s…4s 的送出都已記為丟包，t=5s 的還在逾時內
		advance(5500 * time.Millisecond)
		if s := d.Snapshot(); s.Snt != 5 || s.Loss != 4 || s.LastOK || !s.Native {
			t.Errorf("during outage: Snt=%d Loss=%d LastOK=%v Native=%v, want 5/4/false/true", s.Snt, s.Loss, s.LastOK, s.Native)
		}
		// t=6.5s：t=5s 的也記為丟包，t=6s 的成功
		advance(time.Second)
		if s := d.Snapshot(); s.Snt != 7 || s.Loss != 5 || !s.LastOK || s.LastRTT != 20 {
			t.Errorf("after recovery: Snt=%d Loss=%d LastOK=%v LastRTT=%v, want 7/5/true/20", s.Snt, s.Loss, s.LastOK, s.LastRTT)
		}
		if !stop() {
			t.Error("runNative should report clean shutdown after cancel")
		}
	})
}

// 自動逾時為 clamp(interval, 1s, 5s)：interval 100ms 時 500ms 的回覆仍算成功，
// 超過 1s 才到的回覆記為丟包且之後被忽略；interval 3s 時 2.5s 的回覆也算成功。
func TestNativeTimeoutIsMaxIntervalOneSecond(t *testing.T) {
	t.Run("short interval", func(t *testing.T) {
		useFakeSession(t, func(h echoHandlers) {
			h.onSend(0)
			time.Sleep(500 * time.Millisecond)
			h.onRecv(0, 500*time.Millisecond) // 未逾時 → 成功
			h.onSend(1)
			time.Sleep(1100 * time.Millisecond)
			h.onRecv(1, 1100*time.Millisecond) // 已逾時 → 忽略
		}, nil)

		synctest.Test(t, func(t *testing.T) {
			d := &Device{}
			stop := startNative(d, testInterval)

			// t=1.25s：seq 0 已成功，seq 1 尚在 1s 逾時內
			advance(1250 * time.Millisecond)
			if s := d.Snapshot(); s.Snt != 1 || s.Loss != 0 || s.LastRTT != 500 {
				t.Errorf("t=1.25s: Snt=%d Loss=%d LastRTT=%v, want 1/0/500", s.Snt, s.Loss, s.LastRTT)
			}
			// t=1.55s：seq 1 已逾時記為丟包
			advance(300 * time.Millisecond)
			if s := d.Snapshot(); s.Snt != 2 || s.Loss != 1 || s.LastOK {
				t.Errorf("t=1.55s: Snt=%d Loss=%d LastOK=%v, want 2/1/false", s.Snt, s.Loss, s.LastOK)
			}
			// t=3s：t=1.6s 晚到的回覆不可改變結果
			advance(1450 * time.Millisecond)
			if s := d.Snapshot(); s.Snt != 2 || s.Loss != 1 || s.LastOK || s.LastRTT != 500 {
				t.Errorf("late reply counted: Snt=%d Loss=%d LastOK=%v LastRTT=%v", s.Snt, s.Loss, s.LastOK, s.LastRTT)
			}
			if !stop() {
				t.Error("runNative should report clean shutdown after cancel")
			}
		})
	})

	t.Run("long interval", func(t *testing.T) {
		useFakeSession(t, func(h echoHandlers) {
			h.onSend(0)
			time.Sleep(2500 * time.Millisecond)
			h.onRecv(0, 2500*time.Millisecond) // 小於 interval 3s → 成功
		}, nil)

		synctest.Test(t, func(t *testing.T) {
			d := &Device{}
			stop := startNative(d, 3*time.Second)
			advance(5 * time.Second)
			if s := d.Snapshot(); s.Snt != 1 || s.Loss != 0 || s.LastRTT != 2500 {
				t.Errorf("Snt=%d Loss=%d LastRTT=%v, want 1/0/2500", s.Snt, s.Loss, s.LastRTT)
			}
			if !stop() {
				t.Error("runNative should report clean shutdown after cancel")
			}
		})
	})
}

// floodSession 在 Stop 之後、Run 回傳之前仍持續呼叫 onSend（超過 events 緩衝），
// 模擬 pro-bing 在停止途中還有 callback 的情況
type floodSession struct {
	h    echoHandlers
	stop chan struct{}
	once sync.Once
}

func (f *floodSession) Run() error {
	<-f.stop
	for i := range 500 {
		f.h.onSend(i)
	}
	return nil
}

func (f *floodSession) Stop() { f.once.Do(func() { close(f.stop) }) }

// 取消時 runNative 必須一邊等 Run 結束一邊排空 events，否則 Run 卡在 handler 上而死結
func TestNativeShutdownDrainsEvents(t *testing.T) {
	useSessionFactory(t, func(_ netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		return &floodSession{h: h, stop: make(chan struct{})}, nil
	})

	synctest.Test(t, func(t *testing.T) {
		stop := startNative(&Device{}, testInterval)
		synctest.Wait()

		done := make(chan bool, 1)
		go func() { done <- stop() }()
		select {
		case ok := <-done:
			if !ok {
				t.Error("runNative should report clean shutdown after cancel")
			}
		case <-time.After(time.Minute):
			t.Fatal("runNative deadlocked on shutdown")
		}
	})
}

func TestNativeFailureFallsBackToSystemPing(t *testing.T) {
	useFakeSession(t, nil, errors.New("socket: permission denied"))
	useFakePing(t, "Reply from 192.0.2.1: bytes=32 time=7ms TTL=64")

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, netip.MustParseAddr("192.0.2.1")) })

		advance(time.Second)
		s := d.Snapshot()
		if s.Snt < 2 || s.Native || s.LastRTT != 7 || s.Loss != 0 {
			t.Errorf("Snt=%d Native=%v LastRTT=%v Loss=%d", s.Snt, s.Native, s.LastRTT, s.Loss)
		}
	})
}

func TestSessionCreateErrorFallsBack(t *testing.T) {
	useSessionFactory(t, func(netip.Addr, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) {
		return nil, errors.New("no icmp")
	})
	useFakePing(t, "Request timed out.")

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, netip.MustParseAddr("192.0.2.1")) })

		advance(time.Second)
		if s := d.Snapshot(); s.Snt < 1 || s.Loss != s.Snt || s.Native {
			t.Errorf("Snt=%d Loss=%d Native=%v", s.Snt, s.Loss, s.Native)
		}
	})
}

// LoadConfig rejects an unparsable ip; a hand-built Device with one ends the worker without probing.
func TestRunDeviceInvalidIPReturns(t *testing.T) {
	d := &Device{Name: "bad", IP: "not-an-ip"}
	worker{d: d, probe: newTestProbe(testInterval)}.runDevice(context.Background())
	if s := d.Snapshot(); s.Snt != 0 {
		t.Errorf("Snt=%d, want 0", s.Snt)
	}
}

// fallback 交給系統 ping 的逾時與 native 相同，都是 clamp(interval, 1s, 5s)
func TestFallbackPingTimeout(t *testing.T) {
	for _, c := range []struct {
		interval, want time.Duration
	}{
		{testInterval, time.Second},
		{3 * time.Second, 3 * time.Second},
	} {
		t.Run(c.interval.String(), func(t *testing.T) {
			var mu sync.Mutex
			var got []time.Duration
			orig := runPing
			t.Cleanup(func() { runPing = orig })
			runPing = func(_ context.Context, _ netip.Addr, timeout time.Duration, _ ProbeOptions) string {
				mu.Lock()
				got = append(got, timeout)
				mu.Unlock()
				return "Reply from 192.0.2.1: bytes=32 time=1ms TTL=64"
			}

			synctest.Test(t, func(t *testing.T) {
				d := &Device{}
				goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(c.interval)}.fallbackWorker(ctx, netip.MustParseAddr("192.0.2.1"), 0) })
				advance(2 * c.interval)
			})

			mu.Lock()
			defer mu.Unlock()
			if len(got) == 0 {
				t.Fatal("runPing never called")
			}
			for _, tm := range got {
				if tm != c.want {
					t.Errorf("runPing timeout = %v, want %v", tm, c.want)
				}
			}
		})
	}
}

func TestFallbackStopsOnCancel(t *testing.T) {
	orig := runPing
	t.Cleanup(func() { runPing = orig })
	runPing = func(ctx context.Context, _ netip.Addr, _ time.Duration, _ ProbeOptions) string {
		<-ctx.Done() // 模擬卡住的 ping 子行程，只能靠取消結束
		return ""
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		d := &Device{}
		done := make(chan struct{})
		go func() {
			worker{d, 0.1, newTestProbe(testInterval)}.fallbackWorker(ctx, netip.MustParseAddr("192.0.2.1"), 0)
			close(done)
		}()
		synctest.Wait()
		cancel()
		<-done
		if s := d.Snapshot(); s.Snt != 0 {
			t.Errorf("canceled ping must not be recorded: Snt=%d", s.Snt)
		}
	})
}

func TestDNSRetryUntilResolved(t *testing.T) {
	origMin, origMax := dnsRetryMin, dnsRetryMax
	t.Cleanup(func() { dnsRetryMin, dnsRetryMax = origMin, origMax })
	dnsRetryMin, dnsRetryMax = 20*time.Millisecond, 40*time.Millisecond

	var mu sync.Mutex
	calls := 0
	useLookupIP(t, func(context.Context, string) ([]net.IP, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls < 3 {
			return nil, errors.New("no such host")
		}
		return []net.IP{net.ParseIP("192.0.2.9")}, nil
	})
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(0)
		h.onRecv(0, time.Millisecond)
	}, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{Name: "nas.lan"}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })

		synctest.Wait()
		if s := d.Snapshot(); !s.DNSFail || s.IP != "" || s.Name != "nas.lan" {
			t.Errorf("first failure: DNSFail=%v IP=%q Name=%q", s.DNSFail, s.IP, s.Name)
		}
		advance(time.Second)
		if s := d.Snapshot(); s.DNSFail || s.IP != "192.0.2.9" || s.Snt != 1 {
			t.Errorf("after retry: DNSFail=%v IP=%q Snt=%d", s.DNSFail, s.IP, s.Snt)
		}
	})
}

// DNS 退避等待必須能被 ctx 中斷：取消後 runDevice 要立刻返回，不可等完 1 小時的退避
func TestDNSBackoffStopsOnCancel(t *testing.T) {
	origMin, origMax := dnsRetryMin, dnsRetryMax
	t.Cleanup(func() { dnsRetryMin, dnsRetryMax = origMin, origMax })
	dnsRetryMin, dnsRetryMax = time.Hour, time.Hour

	useLookupIP(t, func(ctx context.Context, _ string) ([]net.IP, error) {
		if ctx.Err() != nil {
			// 取消後改為成功，讓不理會 ctx 的退避實作仍會結束（而不是讓測試卡住）
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		}
		return nil, errors.New("no such host")
	})
	useFakeSession(t, nil, nil)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		d := &Device{Name: "nas.lan"}
		done := make(chan struct{})
		go func() {
			worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx)
			close(done)
		}()
		synctest.Wait()
		if s := d.Snapshot(); !s.DNSFail {
			t.Fatalf("lookup should have failed: %+v", s)
		}

		start := time.Now()
		cancel()
		<-done
		if waited := time.Since(start); waited != 0 {
			t.Errorf("runDevice returned %v after cancel, want immediately", waited)
		}
	})
}

// 名稱解析同時有 IPv6 與 IPv4 時，runDevice 要經 preferIPv4 取 IPv4
func TestResolvePrefersIPv4(t *testing.T) {
	useLookupIP(t, func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("2001:db8::1"), net.ParseIP("192.0.2.5")}, nil
	})
	var mu sync.Mutex
	var sessIP string
	useSessionFactory(t, func(ip netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		sessIP = ip.String()
		mu.Unlock()
		return &fakeSession{h: h, stop: make(chan struct{})}, nil
	})

	synctest.Test(t, func(t *testing.T) {
		d := &Device{Name: "dual.example.com"}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })
		advance(time.Second)
		if s := d.Snapshot(); s.IP != "192.0.2.5" {
			t.Errorf("IP = %q, want 192.0.2.5", s.IP)
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if sessIP != "192.0.2.5" {
		t.Errorf("session started for %q, want 192.0.2.5", sessIP)
	}
}

func TestReverseLookupFillsName(t *testing.T) {
	useLookupAddr(t, func(context.Context, string) ([]string, error) { return []string{"router.lan."}, nil })
	useFakeSession(t, nil, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{IP: "192.0.2.1"}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })
		synctest.Wait()
		if s := d.Snapshot(); s.Name != "router.lan" || !s.Loading {
			t.Errorf("Name=%q Loading=%v", s.Name, s.Loading)
		}
	})
}

func TestReverseLookupFailureUsesIP(t *testing.T) {
	useLookupAddr(t, func(context.Context, string) ([]string, error) { return nil, errors.New("nxdomain") })
	useFakeSession(t, nil, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{IP: "192.0.2.2"}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })
		synctest.Wait()
		if s := d.Snapshot(); s.Name != "192.0.2.2" {
			t.Errorf("Name=%q, want the IP", s.Name)
		}
	})
}

func TestHostResolvedKeepsDisplayName(t *testing.T) {
	var mu sync.Mutex
	var asked string
	useLookupIP(t, func(_ context.Context, host string) ([]net.IP, error) {
		mu.Lock()
		asked = host
		mu.Unlock()
		return []net.IP{net.ParseIP("192.0.2.7")}, nil
	})
	useFakeSession(t, nil, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{Name: "Steam store", Host: "store.example.com"}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })
		synctest.Wait()
		if s := d.Snapshot(); s.IP != "192.0.2.7" || s.Name != "Steam store" {
			t.Errorf("IP=%q Name=%q", s.IP, s.Name)
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if asked != "store.example.com" {
		t.Errorf("resolved %q, want the host", asked)
	}
}

// Start 只為非分隔列啟動 worker，取消後 wait 要等到全部結束
func TestStartSkipsSeparatorsAndStops(t *testing.T) {
	var mu sync.Mutex
	var started []string
	useSessionFactory(t, func(ip netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		started = append(started, ip.String())
		mu.Unlock()
		return &fakeSession{h: h, stop: make(chan struct{})}, nil
	})
	// 分隔列若被誤啟動，會拿 "---" 去解析；讓它解析成功，好由 session 次數抓出來
	useLookupIP(t, func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.0.2.99")}, nil
	})

	synctest.Test(t, func(t *testing.T) {
		// 在 bubble 內載入：設定變更的 channel 必須屬於 bubble，worker 的 select 才算 durable 阻塞
		cfg, err := LoadConfig([]byte(`
interval: 100ms
devices:
  - {name: a, ip: 192.0.2.1}
  - name: "---"
  - {name: b, ip: 192.0.2.2}
`))
		if err != nil {
			t.Fatal(err)
		}
		sep := cfg.Devices[1]
		if !sep.IsSeparator() {
			t.Fatal("second device should be a separator")
		}

		ctx, cancel := context.WithCancel(context.Background())
		wait := cfg.Start(ctx)
		advance(time.Second)

		mu.Lock()
		n := len(started)
		mu.Unlock()
		if n != 2 {
			t.Errorf("started %d sessions (%v), want 2", n, started)
		}
		if s := sep.Snapshot(); s != (Snapshot{Name: separatorName}) {
			t.Errorf("separator was touched by a worker: IP=%q Loading=%v DNSFail=%v Snt=%d", s.IP, s.Loading, s.DNSFail, s.Snt)
		}

		cancel()
		done := make(chan struct{})
		go func() {
			wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("workers did not stop after cancel")
		}
	})
}

func TestBackoffAndSleep(t *testing.T) {
	if nextBackoff(0) != dnsRetryMin || nextBackoff(dnsRetryMin) != 2*dnsRetryMin || nextBackoff(dnsRetryMax) != dnsRetryMax {
		t.Error("backoff sequence wrong")
	}
	ctx, cancel := context.WithCancel(context.Background())
	if !sleepCtx(ctx, time.Millisecond) {
		t.Error("sleepCtx should complete")
	}
	cancel()
	if sleepCtx(ctx, time.Hour) {
		t.Error("sleepCtx should abort on cancel")
	}
	if off := randOffset(time.Second); off < 0 || off >= time.Second {
		t.Errorf("randOffset = %v", off)
	}
}

// The zero Addr prints as "invalid IP", which pro-bing cannot resolve.
func TestNewProBingSessionRejectsBadAddress(t *testing.T) {
	if _, err := newProBingSession(netip.Addr{}, time.Second, ProbeOptions{Size: DefaultSize}, echoHandlers{}); err == nil {
		t.Error("expected error for unresolvable address")
	}
}

// pro-bing 的設定與 callback 接線：不實際送封包，只直接呼叫 OnSend / OnRecv
func TestNewProBingSessionWiring(t *testing.T) {
	var sentSeq, recvSeq = -1, -1
	var recvRTT time.Duration
	sess, err := newProBingSession(netip.MustParseAddr("127.0.0.1"), 250*time.Millisecond, ProbeOptions{Size: 1472}, echoHandlers{
		onSend: func(seq int) { sentSeq = seq },
		onRecv: func(seq int, rtt time.Duration) { recvSeq, recvRTT = seq, rtt },
	})
	if err != nil {
		t.Fatal(err)
	}
	p, ok := sess.(*probing.Pinger)
	if !ok {
		t.Fatalf("session is %T, want *probing.Pinger", sess)
	}
	if p.Count != -1 || p.Interval != 250*time.Millisecond || p.RecordRtts || p.Size != 1472 {
		t.Errorf("Count=%d Interval=%v RecordRtts=%v Size=%d, want -1/250ms/false/1472", p.Count, p.Interval, p.RecordRtts, p.Size)
	}
	if p.Privileged() != (runtime.GOOS == "windows") {
		t.Errorf("Privileged=%v on %s", p.Privileged(), runtime.GOOS)
	}

	p.OnSend(&probing.Packet{Seq: 7})
	if sentSeq != 7 || recvSeq != -1 {
		t.Errorf("after OnSend: sent=%d recv=%d, want 7/-1", sentSeq, recvSeq)
	}
	p.OnRecv(&probing.Packet{Seq: 8, Rtt: 3 * time.Millisecond})
	if recvSeq != 8 || recvRTT != 3*time.Millisecond || sentSeq != 7 {
		t.Errorf("after OnRecv: recv=%d rtt=%v sent=%d, want 8/3ms/7", recvSeq, recvRTT, sentSeq)
	}
}

func TestPreferIPv4(t *testing.T) {
	v6, v4 := net.ParseIP("2001:db8::1"), net.ParseIP("192.0.2.1")
	if got := preferIPv4([]net.IP{v6, v4}); !got.Equal(v4) {
		t.Errorf("mixed result should pick IPv4, got %v", got)
	}
	if got := preferIPv4([]net.IP{v6}); !got.Equal(v6) {
		t.Errorf("IPv6-only result should keep IPv6, got %v", got)
	}
}
