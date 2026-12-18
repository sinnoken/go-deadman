package monitor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// 執行中變更探測間隔（SetInterval）在 worker 中的效果。seam 一律在外層 t 替換，
// LoadConfig 在 bubble 內執行（設定變更的 channel 必須屬於 bubble）。

// cadenceSession 每個 interval 送出一個探測；rtt > 0 時立即回覆，否則一直在途。
// afterStop 在 Stop 之後、Run 回傳之前執行（模擬排空期間才到的回覆）。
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

// useStagger 替換 staggerDelay（錯開延遲）並在 t 結束時還原；f 會在多個 worker goroutine 中同時呼叫
func useStagger(t *testing.T, f func(bound time.Duration) time.Duration) {
	t.Helper()
	orig := staggerDelay
	t.Cleanup(func() { staggerDelay = orig })
	staggerDelay = f
}

// noStagger 讓重建後的 session 立即送出，發送時間才固定
func noStagger(t *testing.T) {
	t.Helper()
	useStagger(t, func(time.Duration) time.Duration { return 0 })
}

type sessionCall struct {
	interval time.Duration
	opts     ProbeOptions
}

// useCadenceSessions 替換 newEchoSession：第 i 個 session 由 make(i) 決定 rtt 與 afterStop，
// interval 一律用 worker 傳入的值；回傳目前已建立的 session 參數
func useCadenceSessions(t *testing.T, setup func(i int, s *cadenceSession)) (created func() []sessionCall) {
	t.Helper()
	var mu sync.Mutex
	var got []sessionCall
	useSessionFactory(t, func(_ string, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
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

// SetInterval 讓 native session 以新間隔重建恰好一次：統計不重設、變更前的 RTT 保留，
// 排空期間才到的回覆照常計入，仍在途的探測既不算送出也不算丟包；之後的發送節奏隨新間隔改變
func TestNativeRebuildsOnIntervalChange(t *testing.T) {
	created := useCadenceSessions(t, func(i int, s *cadenceSession) {
		if i == 0 {
			s.rtt = 10 * time.Millisecond
			s.afterStop = func(h echoHandlers, last int) {
				h.onSend(last + 1)
				h.onRecv(last+1, 20*time.Millisecond) // 排空期間才到：gen 未變，應計入
				h.onSend(last + 2)                    // 仍在途：丟棄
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
			// 與 deviceWorker 相同的重建迴圈，但不加隨機起始延遲，發送時間才固定
			exit := nativeChanged
			for exit == nativeChanged {
				exit = runNative(ctx, d, "192.0.2.1", time.Hour, cfg.probe)
			}
		}()

		advance(950 * time.Millisecond) // 0, 100, …, 900ms：10 次
		before := d.Snapshot()
		if before.Snt != 10 || before.LastRTT != 10 || before.Loss != 0 {
			t.Fatalf("before change: Snt=%d LastRTT=%v Loss=%d, want 10/10/0", before.Snt, before.LastRTT, before.Loss)
		}

		if err := cfg.SetInterval(500 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		mid := d.Snapshot()
		// 排空期間的回覆（20ms）計入，新 session 立即送出第一個探測（42ms）
		if mid.Snt != before.Snt+2 || mid.Loss != 0 || mid.LastRTT != 42 {
			t.Fatalf("right after change: Snt=%d Loss=%d LastRTT=%v, want %d/0/42", mid.Snt, mid.Loss, mid.LastRTT, before.Snt+2)
		}
		if got := mid.Recent(2); !got.Success || got.RTT != 20 {
			t.Errorf("reply drained during rebuild: %+v, want 20ms OK", got)
		}

		advance(2 * time.Second) // 新間隔 500ms：+4 次；舊 session 的在途探測早已超過逾時，不可記成丟包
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

// 重建後的逾時為 probeTimeout(新間隔) = clamp(interval, 1s, 5s)
func TestNativeIntervalChangeUpdatesTimeout(t *testing.T) {
	noStagger(t)
	useCadenceSessions(t, func(i int, s *cadenceSession) {
		if i == 0 {
			s.rtt = 5 * time.Millisecond
		}
		// 之後的 session 永不回覆，用來觀察逾時
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { deviceWorker(ctx, d, "192.0.2.1", time.Hour, 0, cfg.probe) })
		advance(time.Second)
		base := d.Snapshot().Snt

		if err := cfg.SetInterval(3 * time.Second); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // 新 session 在變更當下送出 seq 0
		advance(2900 * time.Millisecond)
		if s := d.Snapshot(); s.Snt != base {
			t.Fatalf("settled before the 3s timeout: Snt=%d, want %d", s.Snt, base)
		}
		advance(time.Second + 600*time.Millisecond) // 3s 的逾時檢查以 interval/2 為週期
		if s := d.Snapshot(); s.Snt != base+1 || s.Loss != 1 {
			t.Errorf("after the 3s timeout: Snt=%d Loss=%d, want %d/1", s.Snt, s.Loss, base+1)
		}
	})
}

// 先後呼叫 SetInterval 與 SetProbe：最後的 session 同時使用新間隔與新設定，SetProbe 重設統計；
// 之後再變更間隔不會重設
func TestIntervalAndProbeChangeTogether(t *testing.T) {
	noStagger(t)
	created := useCadenceSessions(t, func(i int, s *cadenceSession) {
		s.rtt = time.Duration(i+1) * time.Millisecond
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 100ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { deviceWorker(ctx, d, "192.0.2.1", time.Hour, 0, cfg.probe) })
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

// useTimedPing 替換 runPing：記錄每次的時間與逾時；每次 ping 花 took，之後回覆 7ms
func useTimedPing(t *testing.T, took time.Duration) (calls func() []timedPing) {
	t.Helper()
	var mu sync.Mutex
	var got []timedPing
	orig := runPing
	t.Cleanup(func() { runPing = orig })
	runPing = func(ctx context.Context, _ string, timeout time.Duration, _ ProbeOptions) string {
		mu.Lock()
		got = append(got, timedPing{time.Now(), timeout})
		mu.Unlock()
		if took > 0 && !sleepCtx(ctx, took) {
			return ""
		}
		return "Reply from 192.0.2.1: bytes=56 time=7ms TTL=64"
	}
	return func() []timedPing {
		mu.Lock()
		defer mu.Unlock()
		return append([]timedPing(nil), got...)
	}
}

// fallback 從下一輪起使用新間隔與逾時；等待中的長間隔不必等完，也不會回頭重試 native。
// 調短後本輪已逾期時，先錯開 staggerDelay(min(新間隔, 1s)) 才送出，不在變更當下一起送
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
	useSessionFactory(t, func(string, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) {
		sessions++ // 只在 worker goroutine 中呼叫
		return nil, errors.New("no icmp")
	})
	calls := useTimedPing(t, 0)
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 10s\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		t0 := time.Now()
		goWorker(t, func(ctx context.Context) { fallbackWorker(ctx, d, "192.0.2.1", time.Hour, 0, cfg.probe, 0) })
		advance(time.Second)
		if got := calls(); len(got) != 1 || got[0].timeout != 5*time.Second { // clamp(10s, 1s, 5s)
			t.Fatalf("before change: %+v, want one ping with a 5s timeout", got)
		}

		if err := cfg.SetInterval(200 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // 新間隔從本輪開始算早已過了：錯開 200ms/4 後送出下一個
		if n := len(calls()); n != 1 {
			t.Fatalf("overdue ping sent at the instant of the change: %d calls", n)
		}
		advance(time.Second)
		got := calls()
		if len(got) != 6 { // 1.05s、1.25s、…、1.85s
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

		// 調長：等待改以新間隔從本輪（1.85s）開始重新計算，未逾期所以不錯開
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

// 間隔在系統 ping 途中變更時不取消它，結果照常計入；SetProbe 則仍會取消並回到 deviceWorker
func TestFallbackInFlightPingSurvivesIntervalChange(t *testing.T) {
	useTimedPing(t, 300*time.Millisecond)
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 1s\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		changed := make(chan fallbackExit, 1)
		goWorker(t, func(ctx context.Context) { changed <- fallbackWorker(ctx, d, "192.0.2.1", time.Hour, 0, cfg.probe, 0) })

		advance(100 * time.Millisecond)
		if err := cfg.SetInterval(2 * time.Second); err != nil {
			t.Fatal(err)
		}
		advance(250 * time.Millisecond)
		if s := d.Snapshot(); s.Snt != 1 || s.LastRTT != 7 {
			t.Fatalf("in-flight ping across SetInterval: Snt=%d LastRTT=%v, want 1/7", s.Snt, s.LastRTT)
		}

		advance(1800 * time.Millisecond) // 第二個 ping 在 2s 送出、2.3s 完成；此時正在途中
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

// probe 為 nil（未經 LoadConfig）時使用傳入的間隔
func TestSnapshotNilProbeUsesFallback(t *testing.T) {
	var p *probeState
	s := p.snapshot(3 * time.Second)
	if s.interval != 3*time.Second || s.opts.Size != DefaultSize || s.changed != nil || s.gen != 0 {
		t.Errorf("nil snapshot = %+v", s)
	}
}

// fallback：系統 ping 回報的 RTT 超過明確設定的逾時，與 native 一樣記為丟包
func TestFallbackLateReplyBeyondTimeoutIsLoss(t *testing.T) {
	useSessionFactory(t, func(string, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) {
		return nil, errors.New("no icmp")
	})
	useFakePing(t, "64 bytes from 192.0.2.1: icmp_seq=1 ttl=64 time=600 ms")
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, "interval: 1s\ntimeout: 300ms\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")
		d := cfg.Devices[0]
		goWorker(t, func(ctx context.Context) { fallbackWorker(ctx, d, "192.0.2.1", time.Second, 0, cfg.probe, 0) })
		advance(1500 * time.Millisecond)
		if s := d.Snapshot(); s.Snt == 0 || s.Loss != s.Snt || s.HasRTT {
			t.Fatalf("a 600 ms reply with a 300 ms timeout must count as loss: %+v", s)
		}
	})
}

// 回歸測試：未經 LoadConfig 直接建立的 probeState 沒有間隔，應退回呼叫端給的值；
// 先前 runNative 會以 0 呼叫 NewTicker 而 panic（Windows 測試在 CI 上踩到）
func TestProbeStateWithoutIntervalUsesFallback(t *testing.T) {
	p := newProbeState(ProbeOptions{Size: DefaultSize})
	if got := p.currentInterval(200 * time.Millisecond); got != 200*time.Millisecond {
		t.Errorf("currentInterval = %s, want the fallback", got)
	}
	if got := p.snapshot(300 * time.Millisecond).interval; got != 300*time.Millisecond {
		t.Errorf("snapshot interval = %s, want the fallback", got)
	}
	synctest.Test(t, func(t *testing.T) {
		useSessionFactory(t, func(_ string, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
			return &scriptedSession{h: h, start: func(h echoHandlers) { h.onSend(0); h.onRecv(0, time.Millisecond) }, stop: make(chan struct{})}, nil
		})
		d := &Device{Name: "a"}
		probe := newProbeState(ProbeOptions{Size: DefaultSize})
		goWorker(t, func(ctx context.Context) { runNative(ctx, d, "192.0.2.1", 100*time.Millisecond, probe) })
		advance(500 * time.Millisecond)
		if d.Snapshot().Snt == 0 {
			t.Fatal("runNative with an unset probe interval must still probe")
		}
	})
}

// stampedSession 記錄建立時間與 worker 傳入的設定；Run 開始即送出第一個探測（與 cadenceSession 相同）
type stampedSession struct {
	at       time.Time
	ip       string
	interval time.Duration
	opts     ProbeOptions
}

// useStampedSessions 以 cadenceSession（立即回覆 1ms）替換 newEchoSession，並記錄每個 session 的建立時間
func useStampedSessions(t *testing.T) (created func() []stampedSession) {
	t.Helper()
	var mu sync.Mutex
	var got []stampedSession
	useSessionFactory(t, func(ip string, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		got = append(got, stampedSession{time.Now(), ip, interval, opts})
		mu.Unlock()
		return &cadenceSession{h: h, interval: interval, rtt: time.Millisecond, stop: make(chan struct{})}, nil
	})
	return func() []stampedSession {
		mu.Lock()
		defer mu.Unlock()
		return append([]stampedSession(nil), got...)
	}
}

// cyclingStagger 依呼叫順序回傳 0、bound/n、2·bound/n、…（循環），並記錄每次的上限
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

// SetInterval 後各目標的 native session 不在同一刻重建：每個都先錯開 [0, min(新間隔, 1s))，
// 新 session 的第一個探測分散在這段時間內，而不是一起在變更當下送出
func TestIntervalChangeStaggersNativeRebuild(t *testing.T) {
	created := useStampedSessions(t)
	bounds := cyclingStagger(t, 4)
	synctest.Test(t, func(t *testing.T) {
		cfg := loadProbeConfig(t, fourDevices)
		for _, d := range cfg.Devices {
			goWorker(t, func(ctx context.Context) { deviceWorker(ctx, d, d.IP, time.Hour, 0, cfg.probe) })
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
		if n := len(created()) - 4; n != 1 { // 只有抽到 0 的那一個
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

// 錯開等待中 ctx 被取消時 worker 立即結束，不建立新 session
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
			deviceWorker(ctx, d, d.IP, time.Hour, 0, cfg.probe)
		}()
		advance(time.Second)
		if err := cfg.SetInterval(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		advance(100 * time.Millisecond) // 錯開 1s 中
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

// 錯開等待中再次變更間隔：以最新的間隔重新錯開，只重建一次且用最新的間隔（連按 i 不會每按一次就多送一個探測）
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
		goWorker(t, func(ctx context.Context) { deviceWorker(ctx, d, d.IP, time.Hour, 0, cfg.probe) })
		advance(time.Second)

		if err := cfg.SetInterval(2 * time.Second); err != nil { // 錯開 1s/2 = 500ms
			t.Fatal(err)
		}
		advance(200 * time.Millisecond)
		second := time.Now()
		if err := cfg.SetInterval(600 * time.Millisecond); err != nil { // 重新錯開 600ms/2 = 300ms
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
