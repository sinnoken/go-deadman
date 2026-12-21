package monitor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Name resolution behaviour in the worker (issue #22). As in worker_test.go, seams are always replaced on the outer t.

// useDNSRefresh replaces the re-resolution interval and restores it when t ends.
func useDNSRefresh(t *testing.T, d time.Duration) {
	t.Helper()
	orig := dnsRefresh
	t.Cleanup(func() { dnsRefresh = orig })
	dnsRefresh = d
}

// blockingLookupAddr simulates a network that doesn't answer PTR queries: it waits until ctx ends.
func blockingLookupAddr(ctx context.Context, _ string) ([]string, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// An ip-only target: when the reverse lookup doesn't answer, the first probe must not be delayed; after the lookup times out the name falls back to the IP.
func TestReverseLookupDoesNotDelayFirstProbe(t *testing.T) {
	noStagger(t)
	useLookupAddr(t, blockingLookupAddr)
	useFakeSession(t, func(h echoHandlers) {
		h.onSend(0)
		h.onRecv(0, time.Millisecond)
	}, nil)

	synctest.Test(t, func(t *testing.T) {
		d := &Device{IP: "192.0.2.1", Loading: true}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })

		advance(testInterval)
		if s := d.Snapshot(); s.Snt != 1 || s.Name != "" || s.IP != "192.0.2.1" {
			t.Errorf("within one interval: Snt=%d Name=%q IP=%q, want 1, still resolving, 192.0.2.1", s.Snt, s.Name, s.IP)
		}

		advance(reverseLookupTimeout)
		if s := d.Snapshot(); s.Name != "192.0.2.1" || s.Snt != 1 {
			t.Errorf("after the reverse-lookup timeout: Name=%q Snt=%d, want the IP and 1", s.Name, s.Snt)
		}
	})
}

// Cancelling during a reverse lookup: runDevice must return at once (and the lookup goroutine ends with it).
func TestReverseLookupStopsOnCancel(t *testing.T) {
	useLookupAddr(t, blockingLookupAddr)
	useFakeSession(t, nil, nil)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		d := &Device{IP: "192.0.2.3"}
		done := make(chan struct{})
		go func() {
			worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx)
			close(done)
		}()
		advance(500 * time.Millisecond)

		start := time.Now()
		cancel()
		<-done
		if waited := time.Since(start); waited != 0 {
			t.Errorf("runDevice returned %v after cancel, want immediately", waited)
		}
	})
}

// A host target re-resolves every dnsRefresh: if the answer is unchanged or resolution fails, keep probing the old address;
// when the preferred address changes, rebuild the session on the new one and update ADDRESS, with stats continuing to accumulate.
func TestHostReResolvedOnAddressChange(t *testing.T) {
	noStagger(t)
	useDNSRefresh(t, time.Second)

	var mu sync.Mutex
	answer, failing := []string{"2001:db8::1", "192.0.2.10"}, false
	var asked []string
	useLookupIP(t, func(_ context.Context, host string) ([]net.IP, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, host)
		if failing {
			return nil, errors.New("i/o timeout")
		}
		var ips []net.IP
		for _, a := range answer {
			ips = append(ips, net.ParseIP(a))
		}
		return ips, nil
	})
	var sessions []string
	useSessionFactory(t, func(ip netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		sessions = append(sessions, ip.String())
		mu.Unlock()
		return &fakeSession{h: h, script: func(h echoHandlers) {
			h.onSend(0)
			h.onRecv(0, time.Millisecond)
		}, stop: make(chan struct{})}, nil
	})
	setAnswer := func(fail bool, ips ...string) {
		mu.Lock()
		answer, failing = ips, fail
		mu.Unlock()
	}
	created := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sessions)
	}

	synctest.Test(t, func(t *testing.T) {
		d := &Device{Name: "Store", Host: "store.example.com"}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })

		advance(500 * time.Millisecond)
		if got := created(); !slices.Equal(got, []string{"192.0.2.10"}) {
			t.Fatalf("sessions = %v, want one for 192.0.2.10", got)
		}

		advance(time.Second) // re-resolve at 1s, answer unchanged
		if got := created(); len(got) != 1 {
			t.Errorf("unchanged answer rebuilt the session: %v", got)
		}

		setAnswer(true)
		advance(time.Second) // re-resolve at 2s fails
		if s := d.Snapshot(); s.IP != "192.0.2.10" || s.DNSFail {
			t.Errorf("failed re-resolve: IP=%q DNSFail=%v, want to keep 192.0.2.10", s.IP, s.DNSFail)
		}
		if got := created(); len(got) != 1 {
			t.Errorf("failed re-resolve rebuilt the session: %v", got)
		}

		setAnswer(false, "2001:db8::1", "192.0.2.20")
		advance(time.Second) // re-resolve at 3s, address changes
		if got := created(); !slices.Equal(got, []string{"192.0.2.10", "192.0.2.20"}) {
			t.Errorf("sessions = %v, want a rebuild on 192.0.2.20 (old address gone)", got)
		}
		if s := d.Snapshot(); s.IP != "192.0.2.20" || s.Name != "Store" || s.Snt != 2 {
			t.Errorf("after the change: IP=%q Name=%q Snt=%d, want 192.0.2.20, Store, 2 (stats continue)", s.IP, s.Name, s.Snt)
		}

		// rotation: the old address is still in the answer (just later), so no rebuild
		setAnswer(false, "192.0.2.30", "192.0.2.20")
		advance(time.Second)
		if got := created(); len(got) != 2 {
			t.Errorf("rotated answer rebuilt the session: %v", got)
		}

		// the answer gains an IPv6 address while the old IPv4 remains: no rebuild
		setAnswer(false, "2001:db8::2", "2001:db8::3", "192.0.2.20")
		advance(time.Second)
		if got := created(); len(got) != 2 {
			t.Errorf("added IPv6 rebuilt the session: %v", got)
		}

		// switch to the preferred IPv4 only once the old address is gone
		setAnswer(false, "2001:db8::2", "192.0.2.40")
		advance(time.Second)
		if got := created(); !slices.Equal(got, []string{"192.0.2.10", "192.0.2.20", "192.0.2.40"}) {
			t.Errorf("sessions = %v, want a rebuild on 192.0.2.40", got)
		}
	})

	mu.Lock()
	defer mu.Unlock()
	for _, h := range asked {
		if h != "store.example.com" {
			t.Errorf("resolved %q, want the host", h)
		}
	}
	if len(asked) != 7 {
		t.Errorf("lookups = %d, want 7 (start + 6 refreshes)", len(asked))
	}
}

// A name-only target also re-resolves (the name itself is the hostname); ip targets don't.
func TestNameOnlyReResolvedIPNot(t *testing.T) {
	noStagger(t)
	useDNSRefresh(t, time.Second)

	var mu sync.Mutex
	lookups := 0
	useLookupIP(t, func(context.Context, string) ([]net.IP, error) {
		mu.Lock()
		defer mu.Unlock()
		lookups++
		return []net.IP{net.ParseIP("192.0.2.30")}, nil
	})
	useFakeSession(t, nil, nil)

	synctest.Test(t, func(t *testing.T) {
		named := &Device{Name: "nas.lan"}
		fixed := &Device{Name: "router", IP: "192.0.2.1"}
		goWorker(t, func(ctx context.Context) { worker{named, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })
		goWorker(t, func(ctx context.Context) { worker{fixed, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })
		advance(2500 * time.Millisecond)
	})

	mu.Lock()
	defer mu.Unlock()
	if lookups != 3 {
		t.Errorf("lookups = %d, want 3 (start + 2 refreshes for nas.lan only)", lookups)
	}
}

// An IPv4-mapped ip: must reach the probe paths unmapped; the system ping cannot resolve "::ffff:192.0.2.1".
func TestMappedIPUnmappedBeforeProbe(t *testing.T) {
	noStagger(t)
	var mu sync.Mutex
	var sessions []string
	useSessionFactory(t, func(ip netip.Addr, _ time.Duration, _ ProbeOptions, h echoHandlers) (echoSession, error) {
		mu.Lock()
		sessions = append(sessions, ip.String())
		mu.Unlock()
		return &fakeSession{h: h, script: func(h echoHandlers) {
			h.onSend(0)
			h.onRecv(0, time.Millisecond)
		}, stop: make(chan struct{})}, nil
	})
	useLookupAddr(t, func(context.Context, string) ([]string, error) { return nil, errors.New("no PTR") })

	synctest.Test(t, func(t *testing.T) {
		d := &Device{Name: "Mapped", IP: "::ffff:192.0.2.1"}
		goWorker(t, func(ctx context.Context) { worker{d, 0.1, newTestProbe(testInterval)}.runDevice(ctx) })
		advance(500 * time.Millisecond)
	})
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(sessions, []string{"192.0.2.1"}) {
		t.Errorf("sessions = %v, want [192.0.2.1]", sessions)
	}
}

// A malformed resolver answer is skipped; it must not end the follow loop as if ctx were cancelled.
func TestWaitAddressChangeSkipsInvalidAnswer(t *testing.T) {
	useDNSRefresh(t, time.Second)
	calls := 0
	useLookupIP(t, func(context.Context, string) ([]net.IP, error) {
		calls++
		if calls == 1 {
			return []net.IP{{1, 2, 3}}, nil // neither 4 nor 16 bytes
		}
		return []net.IP{net.ParseIP("192.0.2.10")}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		got := waitAddressChange(context.Background(), "store.example.com", netip.MustParseAddr("192.0.2.1"))
		if got != netip.MustParseAddr("192.0.2.10") {
			t.Errorf("waitAddressChange = %v, want 192.0.2.10", got)
		}
	})
}
