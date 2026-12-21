//go:build darwin

package monitor

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// These tests really send ICMP to 127.0.0.1 on macOS (an unprivileged datagram socket) and use real time,
// so they don't run in synctest. Skipped when the sandbox forbids ICMP sockets.

type recordedEvents struct {
	mu   sync.Mutex
	sent []int
	recv []int
	rtts []time.Duration
	frag []int
}

func (r *recordedEvents) handlers() echoHandlers {
	return echoHandlers{
		onSend: func(seq int) { r.mu.Lock(); r.sent = append(r.sent, seq); r.mu.Unlock() },
		onRecv: func(seq int, rtt time.Duration) {
			r.mu.Lock()
			r.recv = append(r.recv, seq)
			r.rtts = append(r.rtts, rtt)
			r.mu.Unlock()
		},
		onFragNeeded: func(seq int) { r.mu.Lock(); r.frag = append(r.frag, seq); r.mu.Unlock() },
	}
}

// waitFor polls until cond holds or 3 seconds pass (no fixed sleep, so it's stable on busy machines)
func (r *recordedEvents) waitFor(cond func(r *recordedEvents) bool) {
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		r.mu.Lock()
		ok := cond(r)
		r.mu.Unlock()
		if ok {
			return
		}
	}
}

func newTestDFSession(t *testing.T, size int, df bool, h echoHandlers) *dfSession {
	t.Helper()
	s, err := newDFSession(netip.MustParseAddr("127.0.0.1"), 50*time.Millisecond, ProbeOptions{Size: size, DF: df}, df, h)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPROTONOSUPPORT) {
		t.Skipf("ICMP datagram socket not permitted here: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// runSession runs Run in the background and returns a function that stops it and checks Run returns in time
func runSession(t *testing.T, s *dfSession) func() {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	return func() {
		t.Helper()
		s.Stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v after Stop", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Run did not return after Stop")
		}
	}
}

func TestDarwinSessionSelection(t *testing.T) {
	h := (&recordedEvents{}).handlers()
	sess, err := newDarwinSession(netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize}, h)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sess.(*probing.Pinger); !ok {
		t.Errorf("IPv4 without DF should use pro-bing, got %T", sess)
	}
	sess, err = newDarwinSession(netip.MustParseAddr("::1"), time.Second, ProbeOptions{Size: DefaultSize, DF: true}, h)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sess.(*probing.Pinger); !ok {
		t.Errorf("IPv6 ignores DF and should use pro-bing, got %T", sess)
	}
	sess, err = newDarwinSession(netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize, DF: true}, h)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("ICMP datagram socket not permitted here: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	s, ok := sess.(*dfSession)
	if !ok {
		t.Fatalf("IPv4 with DF should use the darwin DF session, got %T", sess)
	}
	s.Stop()
	if _, err := newDFSession(netip.MustParseAddr("::1"), time.Second, ProbeOptions{Size: DefaultSize}, true, h); err == nil {
		t.Error("newDFSession should reject IPv6")
	}
}

// With DF on, packets up to the lo0 MTU (16384) get replies: 56, 1472, and 9000, which exceeds the macOS default
// socket buffer (8 KB)
func TestDarwinDFSessionLoopback(t *testing.T) {
	for _, size := range []int{DefaultSize, 1472, 9000} {
		var r recordedEvents
		s := newTestDFSession(t, size, true, r.handlers())
		stop := runSession(t, s)
		r.waitFor(func(r *recordedEvents) bool { return len(r.recv) >= 3 })
		stop()

		r.mu.Lock()
		if len(r.sent) < 3 || len(r.recv) < 3 || len(r.frag) != 0 {
			t.Errorf("size %d: sent=%v recv=%v frag=%v", size, r.sent, r.recv, r.frag)
		}
		for i, seq := range r.sent {
			if seq != i {
				t.Errorf("size %d: sequence not consecutive: %v", size, r.sent)
				break
			}
		}
		for i, seq := range r.recv {
			if seq != i {
				t.Errorf("size %d: replies out of order or foreign: %v", size, r.recv)
				break
			}
		}
		for _, rtt := range r.rtts {
			if rtt <= 0 || rtt > 500*time.Millisecond { // shared CI machines can be busy, so the loopback upper bound is relaxed
				t.Errorf("size %d: loopback rtt out of range: %v", size, rtt)
			}
		}
		r.mu.Unlock()
	}
}

// A packet above the lo0 MTU: with DF set, sendto returns EMSGSIZE and every sequence settles at once as needs-fragmentation;
// without DF it is fragmented and sent as usual and gets a reply (proving EMSGSIZE comes from DF, not the socket buffer limit)
func TestDarwinDFSessionFragNeeded(t *testing.T) {
	const size = 20000
	var r recordedEvents
	s := newTestDFSession(t, size, true, r.handlers())
	stop := runSession(t, s)
	r.waitFor(func(r *recordedEvents) bool { return len(r.frag) >= 2 })
	stop()
	r.mu.Lock()
	if len(r.frag) < 2 || len(r.recv) != 0 || r.frag[0] != 0 || r.frag[1] != 1 {
		t.Errorf("DF %d bytes: sent=%v recv=%v frag=%v, want every probe frag-needed", size, r.sent, r.recv, r.frag)
	}
	r.mu.Unlock()

	var nodf recordedEvents
	s = newTestDFSession(t, size, false, nodf.handlers())
	stop = runSession(t, s)
	nodf.waitFor(func(r *recordedEvents) bool { return len(r.recv) >= 2 })
	stop()
	nodf.mu.Lock()
	if len(nodf.recv) < 2 || len(nodf.frag) != 0 {
		t.Errorf("no DF %d bytes: sent=%v recv=%v frag=%v, want fragmented replies", size, nodf.sent, nodf.recv, nodf.frag)
	}
	nodf.mu.Unlock()
}

// Stop must make Run return at once (even with a long interval and a blocked read), and no handler may be called afterwards
func TestDarwinDFSessionStopLatency(t *testing.T) {
	var r recordedEvents
	var mu sync.Mutex
	stopped := false
	h := r.handlers()
	inner := h.onSend
	h.onSend = func(seq int) {
		mu.Lock()
		late := stopped
		mu.Unlock()
		if late {
			t.Errorf("onSend(%d) after Run returned", seq)
		}
		inner(seq)
	}
	s, err := newDFSession(netip.MustParseAddr("127.0.0.1"), 10*time.Second, ProbeOptions{Size: DefaultSize, DF: true}, true, h)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("ICMP datagram socket not permitted here: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	r.waitFor(func(r *recordedEvents) bool { return len(r.recv) >= 1 })

	start := time.Now()
	s.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return within 1s of Stop")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("Stop took %v", d)
	}
	mu.Lock()
	stopped = true
	mu.Unlock()
	s.Stop() // repeated calls are harmless

	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) != 1 || len(r.recv) != 1 {
		t.Errorf("10s interval: sent=%v recv=%v, want exactly one probe", r.sent, r.recv)
	}
}

// If the socket closes for a reason other than Stop, Run returns an error and the worker switches to the system ping
func TestDarwinDFSessionReadErrorEndsRun(t *testing.T) {
	var r recordedEvents
	s := newTestDFSession(t, DefaultSize, true, r.handlers())
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	r.waitFor(func(r *recordedEvents) bool { return len(r.sent) >= 1 })
	_ = s.conn.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Run should report the read error")
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after the socket closed")
	}
}

// The full runNative path: a DF-enabled IPv4 target uses native on macOS, not the system ping
func TestDarwinDFNativeEndToEnd(t *testing.T) {
	calls := useRecordingPing(t, func(_ context.Context, _ ProbeOptions) string { return "" })
	cfg := loadProbeConfig(t, "interval: 100ms\nsize: 1472\ndf: true\ndevices:\n  - name: lo\n    ip: 127.0.0.1\n")
	d := cfg.Devices[0]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker{d, 0, cfg.probe}.deviceWorker(ctx, netip.MustParseAddr("127.0.0.1"))
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && d.Snapshot().Snt < 3 {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop")
	}
	s := d.Snapshot()
	if len(calls()) != 0 {
		t.Skip("native DF session unavailable here (system ping used)")
	}
	if s.Snt < 3 || s.Loss != 0 || !s.Native || s.FragNeeded {
		t.Errorf("Snt=%d Loss=%d Native=%v FragNeeded=%v", s.Snt, s.Loss, s.Native, s.FragNeeded)
	}
}
