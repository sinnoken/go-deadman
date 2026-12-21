package monitor

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// These tests replace package-level newEchoSession / runPing / lookup*, so they must not run in parallel.
//
// Timing tests run in a synctest bubble with fake time (time.Sleep advances at once, synctest.Wait waits for other
// goroutines to go idle), so results don't depend on machine speed. Seams are always replaced on the outer t: the outer Cleanup
// runs after synctest.Test returns, when every goroutine in the bubble has ended, so restoring doesn't race with workers.

const testInterval = 100 * time.Millisecond

// testAddr is the TEST-NET-1 address most worker tests probe.
var testAddr = netip.MustParseAddr("192.0.2.1")

// newTestProbe returns default probe settings at interval, for tests that skip LoadConfig.
// In a synctest bubble, call it inside the bubble so its change channel belongs there.
func newTestProbe(interval time.Duration) *probeState {
	return newProbeState(ProbeOptions{Size: DefaultSize}, interval)
}

// fakeSession calls handlers per script, then blocks until Stop; with a non-nil runErr, Run returns that error at once.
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

// useSessionFactory replaces newEchoSession and restores it when t ends.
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
	runPing = func(ctx context.Context, _ netip.Addr, _ time.Duration, _ ProbeOptions) (string, error) {
		if ctx.Err() != nil {
			return "", nil
		}
		return out, nil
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

// goWorker runs fn in the background; at cleanup it cancels and waits for it before restoring the replaced globals
// (t.Cleanup is LIFO, so call it after useFake*).
// Inside a synctest bubble pass the bubble's t: cleanup runs in the bubble and timeouts use fake time.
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

// advance moves fake time forward by d inside the bubble and waits for the other goroutines to finish.
func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// startNative starts runNative with the default probe config inside the bubble; the returned stop cancels ctx
// and reports whether runNative ended because of the cancel.
func startNative(d *Device, interval time.Duration) (stop func() bool) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan nativeExit, 1)
	go func() { done <- worker{d: d, probe: newTestProbe(interval)}.runNative(ctx, testAddr) }()
	return func() bool {
		cancel()
		return <-done == nativeCanceled
	}
}

func TestNativeSettlesEachSequenceOnce(t *testing.T) {
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(0)
		h.onRecv(0, 10*time.Millisecond)
		h.onSend(1) // never replied → timeout, loss
		h.onSend(2)
		h.onRecv(2, 30*time.Millisecond)
		h.onRecv(2, 30*time.Millisecond) // a duplicate reply must not count again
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

// issue #17: when the network drops at run time, pro-bing resends with the same sequence every round (a failed send doesn't advance it).
// Each round must record one loss rather than stick at the last RTT; once the network recovers, the same sequence sends successfully and counts as success.
func TestNativeSendErrorsKeepRecordingLoss(t *testing.T) {
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(4)
		h.onRecv(4, 10*time.Millisecond)
		for range 5 { // t=1s..5s: offline, pro-bing's OnSendError reports seq 5 every round
			time.Sleep(time.Second)
			h.onSend(5)
		}
		time.Sleep(time.Second) // t=6s: network back, seq 5 is sent and gets a reply
		h.onSend(5)
		h.onRecv(5, 20*time.Millisecond)
	}, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		stop := startNative(d, time.Second)

		// t=5.5s: sends at t=1s..4s are already recorded as loss; the one at t=5s is still within the timeout
		advance(5500 * time.Millisecond)
		if s := d.Snapshot(); s.Snt != 5 || s.Loss != 4 || s.LastOK || !s.Native {
			t.Errorf("during outage: Snt=%d Loss=%d LastOK=%v Native=%v, want 5/4/false/true", s.Snt, s.Loss, s.LastOK, s.Native)
		}
		// t=6.5s: the one at t=5s is also loss, and the one at t=6s succeeds
		advance(time.Second)
		if s := d.Snapshot(); s.Snt != 7 || s.Loss != 5 || !s.LastOK || s.LastRTT != 20 {
			t.Errorf("after recovery: Snt=%d Loss=%d LastOK=%v LastRTT=%v, want 7/5/true/20", s.Snt, s.Loss, s.LastOK, s.LastRTT)
		}
		if !stop() {
			t.Error("runNative should report clean shutdown after cancel")
		}
	})
}

// The automatic timeout is clamp(interval, 1s, 5s): with interval 100ms a 500ms reply still counts as success,
// a reply after 1s is recorded as loss and then ignored; with interval 3s a 2.5s reply also counts as success.
func TestNativeTimeoutIsMaxIntervalOneSecond(t *testing.T) {
	t.Run("short interval", func(t *testing.T) {
		useFakeSession(t, func(h echoHandlers) {
			h.onSend(0)
			time.Sleep(500 * time.Millisecond)
			h.onRecv(0, 500*time.Millisecond) // within the timeout → success
			h.onSend(1)
			time.Sleep(1100 * time.Millisecond)
			h.onRecv(1, 1100*time.Millisecond) // past the timeout → ignored
		}, nil)

		synctest.Test(t, func(t *testing.T) {
			d := &Device{}
			stop := startNative(d, testInterval)

			// t=1.25s: seq 0 succeeded, seq 1 is still within the 1s timeout
			advance(1250 * time.Millisecond)
			if s := d.Snapshot(); s.Snt != 1 || s.Loss != 0 || s.LastRTT != 500 {
				t.Errorf("t=1.25s: Snt=%d Loss=%d LastRTT=%v, want 1/0/500", s.Snt, s.Loss, s.LastRTT)
			}
			// t=1.55s: seq 1 has timed out and is recorded as loss
			advance(300 * time.Millisecond)
			if s := d.Snapshot(); s.Snt != 2 || s.Loss != 1 || s.LastOK {
				t.Errorf("t=1.55s: Snt=%d Loss=%d LastOK=%v, want 2/1/false", s.Snt, s.Loss, s.LastOK)
			}
			// t=3s: the reply that arrived late at t=1.6s must not change the result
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
			h.onRecv(0, 2500*time.Millisecond) // below the 3s interval → success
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

// floodSession keeps calling onSend after Stop and before Run returns (beyond the events buffer),
// simulating pro-bing callbacks still firing while it stops.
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

// On cancel runNative must wait for Run to end while draining events; otherwise Run blocks on a handler and deadlocks.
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
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, testAddr) })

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
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, testAddr) })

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

// Fallback passes the system ping the same timeout as native: clamp(interval, 1s, 5s)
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
			runPing = func(_ context.Context, _ netip.Addr, timeout time.Duration, _ ProbeOptions) (string, error) {
				mu.Lock()
				got = append(got, timeout)
				mu.Unlock()
				return "Reply from 192.0.2.1: bytes=32 time=1ms TTL=64", nil
			}

			synctest.Test(t, func(t *testing.T) {
				d := &Device{}
				goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(c.interval)}.fallbackWorker(ctx, testAddr, 0) })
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
	runPing = func(ctx context.Context, _ netip.Addr, _ time.Duration, _ ProbeOptions) (string, error) {
		<-ctx.Done() // simulates a stuck ping child that only cancellation can end
		return "", nil
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		d := &Device{}
		done := make(chan struct{})
		go func() {
			worker{d, 0.1, newTestProbe(testInterval)}.fallbackWorker(ctx, testAddr, 0)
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

// The DNS backoff wait must be interruptible by ctx: after cancel runDevice returns at once rather than waiting out the 1-hour backoff.
func TestDNSBackoffStopsOnCancel(t *testing.T) {
	origMin, origMax := dnsRetryMin, dnsRetryMax
	t.Cleanup(func() { dnsRetryMin, dnsRetryMax = origMin, origMax })
	dnsRetryMin, dnsRetryMax = time.Hour, time.Hour

	useLookupIP(t, func(ctx context.Context, _ string) ([]net.IP, error) {
		if ctx.Err() != nil {
			// succeed after cancel, so a backoff that ignores ctx still ends (rather than hanging the test)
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

// When a name resolves to both IPv6 and IPv4, runDevice must pick the IPv4 via preferIPv4.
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

// Start launches workers for non-separator rows only, and after cancel wait blocks until all have ended.
func TestStartSkipsSeparatorsAndStops(t *testing.T) {
	var mu sync.Mutex
	var started []string
	useSessionFactory(t, func(ip netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		started = append(started, ip.String())
		mu.Unlock()
		return &fakeSession{h: h, stop: make(chan struct{})}, nil
	})
	// if a separator were started by mistake it would resolve "---"; make that succeed so the session count exposes it
	useLookupIP(t, func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.0.2.99")}, nil
	})

	synctest.Test(t, func(t *testing.T) {
		// load inside the bubble: the config-change channel must belong to it for the worker's select to count as durably blocked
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

// pro-bing config and callback wiring: no packets sent, OnSend / OnRecv called directly.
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

// A system ping that cannot start is reported as the path error and shown for failed results; a later run that starts clears it.
func TestFallbackPingNotFoundSetsPathErr(t *testing.T) {
	useSessionFactory(t, func(netip.Addr, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) {
		return nil, errors.New("no icmp")
	})
	var mu sync.Mutex
	var pingErr error = &exec.Error{Name: "ping", Err: exec.ErrNotFound}
	orig := runPing
	t.Cleanup(func() { runPing = orig })
	runPing = func(context.Context, netip.Addr, time.Duration, ProbeOptions) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return "", pingErr
	}

	synctest.Test(t, func(t *testing.T) {
		d := &Device{}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.deviceWorker(ctx, testAddr) })

		advance(time.Second)
		if s := d.Snapshot(); s.Snt < 1 || s.Loss != s.Snt || s.PathErr != PathPingNotFound {
			t.Errorf("Snt=%d Loss=%d PathErr=%v", s.Snt, s.Loss, s.PathErr)
		}
		mu.Lock()
		pingErr = nil
		mu.Unlock()
		advance(time.Second)
		if s := d.Snapshot(); s.PathErr != PathOK {
			t.Errorf("PathErr=%v after ping ran, want none", s.PathErr)
		}
	})
}

// Native errors are kept and classified: a socket failure is a permission problem, DF on an unsupported platform is its own cause.
func TestNativeErrorsSetPathErr(t *testing.T) {
	for _, c := range []struct {
		name string
		make func() (echoSession, error)
		want PathErr
	}{
		{"socket", func() (echoSession, error) {
			return &fakeSession{runErr: &os.SyscallError{Syscall: "socket", Err: syscall.EACCES}, stop: make(chan struct{})}, nil
		}, PathNoPermission},
		{"df", func() (echoSession, error) { return nil, errDFUnsupported }, PathDFUnsupported},
		{"other", func() (echoSession, error) { return nil, errors.New("boom") }, PathOther},
	} {
		t.Run(c.name, func(t *testing.T) {
			useSessionFactory(t, func(netip.Addr, time.Duration, ProbeOptions, echoHandlers) (echoSession, error) { return c.make() })
			synctest.Test(t, func(t *testing.T) {
				d := &Device{}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				w := worker{d, 0.1, newTestProbe(testInterval)}
				w.runNative(ctx, testAddr)
				if got := d.Snapshot().PathErr; got != c.want {
					t.Errorf("PathErr = %v, want %v", got, c.want)
				}
			})
		})
	}
}

func TestClassifyPathErr(t *testing.T) {
	for _, c := range []struct {
		err  error
		want PathErr
	}{
		{nil, PathOK},
		{exec.ErrNotFound, PathPingNotFound},
		{&exec.Error{Name: "ping", Err: exec.ErrNotFound}, PathPingNotFound},
		{fs.ErrPermission, PathNoPermission},
		{errDFUnsupported, PathDFUnsupported},
		{errors.New("x"), PathOther},
	} {
		if got := classifyPathErr(c.err); got != c.want {
			t.Errorf("classifyPathErr(%v) = %v, want %v", c.err, got, c.want)
		}
	}
	if PathOK.String() != "" || PathOther.String() == "" {
		t.Error("String: PathOK must be empty, others non-empty")
	}
}

// A ping that does not exist makes systemPing return the start error; one that exits nonzero does not.
func TestSystemPingStartError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := systemPing(context.Background(), testAddr, time.Second, ProbeOptions{Size: DefaultSize})
	if classifyPathErr(err) != PathPingNotFound {
		t.Errorf("err = %v, want ping not found", err)
	}
}
