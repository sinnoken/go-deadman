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

// fallback 從下一輪起使用新間隔與逾時；等待中的長間隔不必等完，也不會回頭重試 native
func TestFallbackPicksUpNewInterval(t *testing.T) {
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
		goWorker(t, func(ctx context.Context) { fallbackWorker(ctx, d, "192.0.2.1", time.Hour, 0, cfg.probe) })
		advance(time.Second)
		if got := calls(); len(got) != 1 || got[0].timeout != 5*time.Second { // clamp(10s, 1s, 5s)
			t.Fatalf("before change: %+v, want one ping with a 5s timeout", got)
		}

		if err := cfg.SetInterval(200 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // 新間隔從本輪開始算早已過了：立刻送出下一個
		advance(time.Second)
		got := calls()
		if len(got) != 7 { // 1s、1.2s、…、2s
			t.Fatalf("pings after change: %d, want 7 (%+v)", len(got), got)
		}
		if got[1].at.Sub(t0) != time.Second {
			t.Errorf("first ping after change at %s, want 1s", got[1].at.Sub(t0))
		}
		for _, c := range got[1:] {
			if c.timeout != time.Second {
				t.Errorf("timeout after change = %s, want probeTimeout(200ms)=1s", c.timeout)
			}
		}

		// 調長：等待改以新間隔從本輪開始重新計算
		if err := cfg.SetInterval(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		advance(4 * time.Second)
		if n := len(calls()); n != 7 {
			t.Errorf("pinged before the new 5s interval elapsed: %d calls", n)
		}
		advance(time.Second)
		last := calls()
		if len(last) != 8 || last[7].timeout != 5*time.Second {
			t.Errorf("after 5s: %+v, want an 8th ping with a 5s timeout", last)
		}
		if s := d.Snapshot(); s.Snt != 8 || s.Loss != 0 || s.LastRTT != 7 {
			t.Errorf("Snt=%d Loss=%d LastRTT=%v, want 8/0/7", s.Snt, s.Loss, s.LastRTT)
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
		changed := make(chan bool, 1)
		goWorker(t, func(ctx context.Context) { changed <- fallbackWorker(ctx, d, "192.0.2.1", time.Hour, 0, cfg.probe) })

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
			if !c {
				t.Error("fallbackWorker should report the probe change")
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
		goWorker(t, func(ctx context.Context) { fallbackWorker(ctx, d, "192.0.2.1", time.Second, 0, cfg.probe) })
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
