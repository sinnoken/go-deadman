package monitor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// issue #18：改走系統 ping 之後定期重試 native。與 worker_test.go 相同，seam 一律在外層 t 替換。

// failingSession 的 Run 在 after 之後回傳 err（after 為 0 時立即回傳），在那之前被 Stop 則回傳 nil；
// 不送出任何探測
type failingSession struct {
	after time.Duration
	err   error
	stop  chan struct{}
	once  sync.Once
}

func (f *failingSession) Run() error {
	if f.after <= 0 {
		return f.err
	}
	t := time.NewTimer(f.after)
	defer t.Stop()
	select {
	case <-f.stop:
		return nil
	case <-t.C:
		return f.err
	}
}

func (f *failingSession) Stop() { f.once.Do(func() { close(f.stop) }) }

// useNumberedSessions 替換 newEchoSession：第 i 個（從 0 起算）session 由 build 建立；
// 回傳目前已建立的各 session 的建立時間
func useNumberedSessions(t *testing.T, build func(i int, interval time.Duration, h echoHandlers) echoSession) (created func() []time.Time) {
	t.Helper()
	var mu sync.Mutex
	var got []time.Time
	useSessionFactory(t, func(_ netip.Addr, interval time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		i := len(got)
		got = append(got, time.Now())
		mu.Unlock()
		return build(i, interval, h), nil
	})
	return func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), got...)
	}
}

// checkSessionTimes 檢查各 session 的建立時間（相對於 start）。重試在到期後的下一輪 fallback 才進行，
// 每次最多晚一輪（間隔 100ms、jitter 10%），所以第 i 個 session 最多累計晚 i×200ms
func checkSessionTimes(t *testing.T, start time.Time, got []time.Time, want []time.Duration) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d sessions created, want %d", len(got), len(want))
	}
	for i, at := range got {
		late := at.Sub(start) - want[i]
		if late < 0 || late > time.Duration(i)*200*time.Millisecond {
			t.Errorf("session %d created at %v, want %v (+ at most %v)", i, at.Sub(start), want[i], time.Duration(i)*200*time.Millisecond)
		}
	}
}

func TestPermanentNativeError(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{os.NewSyscallError("socket", errors.New("permission denied")), true},
		{fmt.Errorf("wrapped: %w", os.NewSyscallError("socket", errors.New("permission denied"))), true},
		{&net.OpError{Op: "listen", Net: "ip6:ipv6-icmp", Err: errors.New("access denied")}, true},
		{&net.OpError{Op: "write", Net: "udp4", Err: errors.New("network is unreachable")}, false},
		{os.NewSyscallError("sendto", errors.New("no route to host")), false},
		{errors.New("socket: permission denied"), false},
		{nil, false},
	} {
		if got := permanentNativeError(c.err); got != c.want {
			t.Errorf("permanentNativeError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestNextNativeRetry(t *testing.T) {
	for cur, want := range map[time.Duration]time.Duration{
		0:                  nativeRetryMin,
		nativeRetryMin:     2 * nativeRetryMin,
		2 * nativeRetryMin: nativeRetryMax,
		nativeRetryMax:     nativeRetryMax,
	} {
		if got := nextNativeRetry(cur); got != want {
			t.Errorf("nextNativeRetry(%v) = %v, want %v", cur, got, want)
		}
	}
}

// native 第一次暫時失敗（例如網路還沒好，第一個封包就送不出去）時先改走系統 ping，
// nativeRetryMin 之後重試 native；成功就留在 native，不需要 SetProbe
func TestNativeRetriedAfterTransientFailure(t *testing.T) {
	noStagger(t)
	unreachable := &net.OpError{Op: "write", Net: "udp4", Err: errors.New("network is unreachable")}
	created := useNumberedSessions(t, func(i int, interval time.Duration, h echoHandlers) echoSession {
		if i == 0 {
			return &failingSession{err: unreachable, stop: make(chan struct{})}
		}
		return &cadenceSession{h: h, interval: interval, rtt: 5 * time.Millisecond, stop: make(chan struct{})}
	})
	useFakePing(t, "Reply from 192.0.2.1: bytes=32 time=7ms TTL=64")

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, netip.MustParseAddr("192.0.2.1")) })

		advance(nativeRetryMin - time.Second)
		if s := d.Snapshot(); s.Native || s.LastRTT != 7 || len(created()) != 1 {
			t.Fatalf("before the retry: Native=%v LastRTT=%v sessions=%d, want fallback with 1 session",
				s.Native, s.LastRTT, len(created()))
		}
		advance(2 * time.Second)
		if s := d.Snapshot(); !s.Native || s.LastRTT != 5 || len(created()) != 2 {
			t.Fatalf("after the retry: Native=%v LastRTT=%v sessions=%d, want native with 2 sessions",
				s.Native, s.LastRTT, len(created()))
		}
		advance(2 * nativeRetryMax)
		if n := len(created()); n != 2 {
			t.Errorf("a working native session was rebuilt: %d sessions, want 2", n)
		}
	})
}

// 暫時失敗一再發生時，重試間隔從 nativeRetryMin 倍增到 nativeRetryMax，其間持續以系統 ping 探測
func TestNativeRetryBacksOff(t *testing.T) {
	noStagger(t)
	created := useNumberedSessions(t, func(int, time.Duration, echoHandlers) echoSession {
		return &failingSession{err: errors.New("sendto: no route to host"), stop: make(chan struct{})}
	})
	useFakePing(t, "Request timed out.")

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, netip.MustParseAddr("192.0.2.1")) })

		advance(12 * time.Minute)
		// 重試間隔 30s、60s、120s、120s……
		checkSessionTimes(t, start, created(), []time.Duration{
			0, 30 * time.Second, 90 * time.Second, 210 * time.Second,
			330 * time.Second, 450 * time.Second, 570 * time.Second, 690 * time.Second,
		})
		if s := d.Snapshot(); s.Native || s.Snt == 0 || s.Loss != s.Snt {
			t.Errorf("Native=%v Snt=%d Loss=%d, want fallback losses only", s.Native, s.Snt, s.Loss)
		}
	})
}

// native 正常運作超過 nativeRetryMax 才停止時，退避從 nativeRetryMin 重新開始
func TestNativeRetryResetsAfterLongRun(t *testing.T) {
	noStagger(t)
	created := useNumberedSessions(t, func(i int, _ time.Duration, _ echoHandlers) echoSession {
		s := &failingSession{err: errors.New("recvfrom: network is down"), stop: make(chan struct{})}
		if i == 1 {
			s.after = 3 * time.Minute // 第二個 session 跑了 3 分鐘才停
		}
		return s
	})
	useFakePing(t, "Request timed out.")

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, netip.MustParseAddr("192.0.2.1")) })

		advance(5*time.Minute + 30*time.Second)
		// 0s 失敗 → 30s 重試、跑到 210s 才停 → 退避重設，240s 重試 → 失敗，60s 後（300s）再試。
		// 沒有重設的話會是 270s、390s
		checkSessionTimes(t, start, created(), []time.Duration{
			0, 30 * time.Second, 240 * time.Second, 300 * time.Second,
		})
	})
}

// 開不了 socket（沒有權限）是長期的，不重試 native，一直用系統 ping
func TestNativePermanentFailureNotRetried(t *testing.T) {
	for name, err := range map[string]error{
		"datagram socket": os.NewSyscallError("socket", errors.New("permission denied")),
		"raw socket":      &net.OpError{Op: "listen", Net: "ip6:ipv6-icmp", Err: errors.New("access denied")},
	} {
		t.Run(name, func(t *testing.T) {
			noStagger(t)
			created := useNumberedSessions(t, func(int, time.Duration, echoHandlers) echoSession {
				return &failingSession{err: err, stop: make(chan struct{})}
			})
			useFakePing(t, "Reply from 192.0.2.1: bytes=32 time=7ms TTL=64")

			synctest.Test(t, func(t *testing.T) {
				d := &Device{}
				goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, netip.MustParseAddr("192.0.2.1")) })

				advance(5 * time.Minute)
				if n := len(created()); n != 1 {
					t.Errorf("%d sessions created, want 1 (no retry)", n)
				}
				if s := d.Snapshot(); s.Native || s.Snt == 0 || s.LastRTT != 7 {
					t.Errorf("Native=%v Snt=%d LastRTT=%v, want fallback", s.Native, s.Snt, s.LastRTT)
				}
			})
		})
	}
}
