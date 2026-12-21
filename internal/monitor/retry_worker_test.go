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

// issue #18: after switching to the system ping, native is retried periodically. As in worker_test.go, seams are always replaced on the outer t.

// failingSession's Run returns err after after (immediately when after is 0), and nil if stopped before that;
// it sends no probes.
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

// useNumberedSessions replaces newEchoSession: the i-th session (from 0) is built by build;
// returns the creation times of the sessions created so far.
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

// checkSessionTimes checks session creation times (relative to start). A retry happens in the fallback round after it falls due,
// at most one round late each time (interval 100ms, jitter 10%), so the i-th session is at most i*200ms late in total.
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

// When native first fails transiently (e.g. the network isn't up and the first packet can't be sent), switch to the system ping,
// retry native after nativeRetryMin; on success stay on native, no SetProbe needed.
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
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, testAddr) })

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

// With repeated transient failures the retry interval doubles from nativeRetryMin to nativeRetryMax, probing with the system ping meanwhile.
func TestNativeRetryBacksOff(t *testing.T) {
	noStagger(t)
	created := useNumberedSessions(t, func(int, time.Duration, echoHandlers) echoSession {
		return &failingSession{err: errors.New("sendto: no route to host"), stop: make(chan struct{})}
	})
	useFakePing(t, "Request timed out.")

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, testAddr) })

		advance(12 * time.Minute)
		// retry intervals 30s, 60s, 120s, 120s, ...
		checkSessionTimes(t, start, created(), []time.Duration{
			0, 30 * time.Second, 90 * time.Second, 210 * time.Second,
			330 * time.Second, 450 * time.Second, 570 * time.Second, 690 * time.Second,
		})
		if s := d.Snapshot(); s.Native || s.Snt == 0 || s.Loss != s.Snt {
			t.Errorf("Native=%v Snt=%d Loss=%d, want fallback losses only", s.Native, s.Snt, s.Loss)
		}
	})
}

// If native ran normally past nativeRetryMax before stopping, backoff restarts from nativeRetryMin.
func TestNativeRetryResetsAfterLongRun(t *testing.T) {
	noStagger(t)
	created := useNumberedSessions(t, func(i int, _ time.Duration, _ echoHandlers) echoSession {
		s := &failingSession{err: errors.New("recvfrom: network is down"), stop: make(chan struct{})}
		if i == 1 {
			s.after = 3 * time.Minute // the second session ran 3 minutes before stopping
		}
		return s
	})
	useFakePing(t, "Request timed out.")

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, testAddr) })

		advance(5*time.Minute + 30*time.Second)
		// fails at 0s → retry at 30s, runs until 210s → backoff resets, retry at 240s → fails, retry again 60s later (300s).
		// Without the reset it would be 270s, 390s.
		checkSessionTimes(t, start, created(), []time.Duration{
			0, 30 * time.Second, 240 * time.Second, 300 * time.Second,
		})
	})
}

// Being unable to open a socket (no privileges) is permanent: native isn't retried and the system ping is used throughout.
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
				goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, testAddr) })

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
