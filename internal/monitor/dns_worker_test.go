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

// 名稱解析在 worker 中的行為（issue #22）。與 worker_test.go 相同，seam 一律在外層 t 替換。

// useDNSRefresh 替換重新解析的間隔，並在 t 結束時還原
func useDNSRefresh(t *testing.T, d time.Duration) {
	t.Helper()
	orig := dnsRefresh
	t.Cleanup(func() { dnsRefresh = orig })
	dnsRefresh = d
}

// blockingLookupAddr 模擬不回應 PTR 查詢的網路：一直等到 ctx 結束
func blockingLookupAddr(ctx context.Context, _ string) ([]string, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// 只寫 ip 的目標：反解不回應時，第一個探測不可被延遲；反解逾時後名稱改用 IP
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

// 反解進行中取消：runDevice 要立刻返回（反解的 goroutine 也跟著結束）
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

// host 目標每 dnsRefresh 重新解析：答案不變或解析失敗時繼續探測原位址，
// 優先位址改變時以新位址重建 session、更新 ADDRESS，統計接續累計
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

		advance(time.Second) // 第 1 秒重新解析，答案不變
		if got := created(); len(got) != 1 {
			t.Errorf("unchanged answer rebuilt the session: %v", got)
		}

		setAnswer(true)
		advance(time.Second) // 第 2 秒重新解析失敗
		if s := d.Snapshot(); s.IP != "192.0.2.10" || s.DNSFail {
			t.Errorf("failed re-resolve: IP=%q DNSFail=%v, want to keep 192.0.2.10", s.IP, s.DNSFail)
		}
		if got := created(); len(got) != 1 {
			t.Errorf("failed re-resolve rebuilt the session: %v", got)
		}

		setAnswer(false, "2001:db8::1", "192.0.2.20")
		advance(time.Second) // 第 3 秒重新解析，位址改變
		if got := created(); !slices.Equal(got, []string{"192.0.2.10", "192.0.2.20"}) {
			t.Errorf("sessions = %v, want a rebuild on 192.0.2.20 (old address gone)", got)
		}
		if s := d.Snapshot(); s.IP != "192.0.2.20" || s.Name != "Store" || s.Snt != 2 {
			t.Errorf("after the change: IP=%q Name=%q Snt=%d, want 192.0.2.20, Store, 2 (stats continue)", s.IP, s.Name, s.Snt)
		}

		// 輪替：舊位址仍在答案中（排到後面）就不重建
		setAnswer(false, "192.0.2.30", "192.0.2.20")
		advance(time.Second)
		if got := created(); len(got) != 2 {
			t.Errorf("rotated answer rebuilt the session: %v", got)
		}

		// 答案多了 IPv6 位址、舊 IPv4 仍在：不重建
		setAnswer(false, "2001:db8::2", "2001:db8::3", "192.0.2.20")
		advance(time.Second)
		if got := created(); len(got) != 2 {
			t.Errorf("added IPv6 rebuilt the session: %v", got)
		}

		// 舊位址消失才切換到優先的 IPv4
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

// 只寫 name 的目標同樣會重新解析（name 本身就是主機名稱）；ip 目標不重新解析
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
