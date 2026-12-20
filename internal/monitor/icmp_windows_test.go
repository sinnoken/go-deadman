//go:build windows

package monitor

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestWindowsSessionLoopback(t *testing.T) {
	var mu sync.Mutex
	var sent, recv []int
	var rtts []time.Duration
	sess, err := newWindowsSession(netip.MustParseAddr("127.0.0.1"), 100*time.Millisecond, ProbeOptions{Size: DefaultSize}, echoHandlers{
		onSend: func(seq int) { mu.Lock(); sent = append(sent, seq); mu.Unlock() },
		onRecv: func(seq int, rtt time.Duration) {
			mu.Lock()
			recv = append(recv, seq)
			rtts = append(rtts, rtt)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sess.(*icmpSession); !ok {
		t.Fatalf("IPv4 should use IcmpSendEcho, got %T", sess)
	}

	done := make(chan error, 1)
	go func() { done <- sess.Run() }()
	// 輪詢到收滿 3 個回覆或 3 秒期限，而不是固定等待（CI 機器忙時固定時間不夠）
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		mu.Lock()
		n := len(recv)
		mu.Unlock()
		if n >= 3 {
			break
		}
	}
	sess.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after Stop")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sent) < 3 || len(recv) < 3 {
		t.Fatalf("sent=%v recv=%v", sent, recv)
	}
	for i, seq := range sent {
		if seq != i {
			t.Fatalf("sequence not consecutive: %v", sent)
		}
	}
	for _, r := range rtts {
		if r <= 0 || r > 100*time.Millisecond {
			t.Errorf("loopback rtt out of range: %v", r)
		}
	}
}

func TestWindowsSessionIPv6UsesProBing(t *testing.T) {
	sess, err := newWindowsSession(netip.MustParseAddr("::1"), time.Second, ProbeOptions{Size: DefaultSize}, echoHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sess.(*icmpSession); ok {
		t.Error("IPv6 should not use the IPv4 IcmpSendEcho session")
	}
}

func TestWindowsNativeWorkerEndToEnd(t *testing.T) {
	d := &Device{}
	goWorker(t, func(ctx context.Context) { worker{d: d, probe: newTestProbe(100*time.Millisecond)}.runNative(ctx, netip.MustParseAddr("127.0.0.1")) })
	waitFor(t, d, 3*time.Second, func(d *Device) bool { return d.Snt >= 3 && d.Native && d.Loss == 0 })
}

// 192.0.2.1（TEST-NET-1）不會回覆：仍持續發送、不呼叫 onRecv
func TestWindowsSessionBlackhole(t *testing.T) {
	var mu sync.Mutex
	var sent, recv int
	sess, err := newWindowsSession(netip.MustParseAddr("192.0.2.1"), 100*time.Millisecond, ProbeOptions{Size: DefaultSize}, echoHandlers{
		onSend: func(int) { mu.Lock(); sent++; mu.Unlock() },
		onRecv: func(int, time.Duration) { mu.Lock(); recv++; mu.Unlock() },
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run() }()
	// 每次呼叫最多阻塞 probeTimeout（1 秒），輪詢到送出 2 次為止
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		mu.Lock()
		n := sent
		mu.Unlock()
		if n >= 2 {
			break
		}
	}
	sess.Stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if sent < 2 || recv != 0 {
		t.Fatalf("sent=%d recv=%d", sent, recv)
	}
}

func TestWindowsNativeWorkerBlackhole(t *testing.T) {
	d := &Device{}
	goWorker(t, func(ctx context.Context) { worker{d: d, probe: newTestProbe(100*time.Millisecond)}.runNative(ctx, netip.MustParseAddr("192.0.2.1")) })
	waitFor(t, d, 5*time.Second, func(d *Device) bool {
		return d.Snt >= 2 && d.Loss == d.Snt && !d.LastOK && d.Native
	})
}

// IcmpSendEcho 會阻塞到逾時（interval 3 秒時為 3 秒），超過 main 結束時的 2 秒等待；
// Stop 必須不等在途的呼叫，立即讓 Run 返回
func TestWindowsSessionStopDuringEcho(t *testing.T) {
	sentCh := make(chan struct{}, 1)
	sess, err := newWindowsSession(netip.MustParseAddr("192.0.2.1"), 3*time.Second, ProbeOptions{Size: DefaultSize}, echoHandlers{
		onSend: func(int) {
			select {
			case sentCh <- struct{}{}:
			default:
			}
		},
		onRecv: func(int, time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run() }()
	<-sentCh
	time.Sleep(50 * time.Millisecond) // 讓呼叫進入 IcmpSendEcho
	start := time.Now()
	sess.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Errorf("Run returned %v after Stop, want <= 200ms", elapsed)
		}
	case <-time.After(probeTimeout(3*time.Second) + 200*time.Millisecond):
		t.Fatal("Run did not return after Stop")
	}
}

// waitFor 輪詢直到 cond 成立或逾時；只給無法用假時間的 Windows 真實 loopback 測試使用；放在 windows 專屬檔案，否則 Linux 的 lint 會判定為未使用
func waitFor(t *testing.T, d *Device, timeout time.Duration, cond func(*Device) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		d.mu.RLock()
		ok := cond(d)
		d.mu.RUnlock()
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	t.Fatalf("condition not met: Snt=%d Loss=%d LastOK=%v Native=%v DNSFail=%v Name=%q IP=%q",
		d.Snt, d.Loss, d.LastOK, d.Native, d.DNSFail, d.Name, d.IP)
}

// 指定大小與 DF 的 loopback：1472 bytes + DF 在 loopback 上必定成功（不會需要分段）
func TestWindowsSessionSizeAndDF(t *testing.T) {
	d := &Device{}
	probe := newProbeState(ProbeOptions{Size: 1472, DF: true}, 100*time.Millisecond)
	goWorker(t, func(ctx context.Context) { worker{d: d, probe: probe}.runNative(ctx, netip.MustParseAddr("127.0.0.1")) })
	waitFor(t, d, 3*time.Second, func(d *Device) bool { return d.Snt >= 3 && d.Native && d.Loss == 0 && !d.FragNeeded })
}

func TestWindowsSessionOptions(t *testing.T) {
	sess, err := newWindowsSession(netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: 1400, DF: true}, echoHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := sess.(*icmpSession)
	if !ok {
		t.Fatalf("IPv4 should use IcmpSendEcho, got %T", sess)
	}
	defer s.closeHandle()
	if s.size != 1400 || !s.df {
		t.Errorf("size=%d df=%v, want 1400/true", s.size, s.df)
	}
}

func TestIcmpReplySize(t *testing.T) {
	for _, size := range []int{MinSize, DefaultSize, 1472, MaxSize} {
		// ICMP_ECHO_REPLY（64 位元 40 bytes）+ payload + 8 bytes ICMP 錯誤 + IO_STATUS_BLOCK（16）
		if got, need := icmpReplySize(size), 40+size+8+16; got < need {
			t.Errorf("icmpReplySize(%d) = %d, need at least %d", size, got, need)
		}
	}
}

// IP_OPTION_INFORMATION 的記憶體排列必須與 Win32 相同：Ttl、Tos、Flags、OptionsSize 各 1 byte，
// 之後是指標（對齊到指標大小）
func TestIPOptionInformationLayout(t *testing.T) {
	var o ipOptionInformation
	ptr := unsafe.Sizeof(uintptr(0))
	if unsafe.Sizeof(o) != 2*ptr {
		t.Errorf("sizeof = %d, want %d", unsafe.Sizeof(o), 2*ptr)
	}
	if unsafe.Offsetof(o.Flags) != 2 || unsafe.Offsetof(o.OptionsData) != ptr {
		t.Errorf("offsets: Flags=%d OptionsData=%d", unsafe.Offsetof(o.Flags), unsafe.Offsetof(o.OptionsData))
	}
	if echoOptions(false) != nil {
		t.Error("without DF RequestOptions must be nil (system defaults)")
	}
	if got := echoOptions(true); got == nil || got.Flags != ipFlagDF || got.TTL != icmpDefaultTTL {
		t.Errorf("DF options = %+v", got)
	}
}

func TestEchoStatus(t *testing.T) {
	reply := func(status uint32) []byte {
		b := make([]byte, icmpReplySize(DefaultSize))
		binary.LittleEndian.PutUint32(b[4:8], status)
		return b
	}
	cases := []struct {
		name  string
		n     uintptr
		reply []byte
		err   error
		want  probeResult
	}{
		{"success", 1, reply(ipSuccess), syscall.Errno(0), resultOK},
		{"too big reply", 1, reply(ipPacketTooBig), syscall.Errno(0), resultFragNeeded},
		{"unreachable", 1, reply(11003), syscall.Errno(0), resultLoss}, // IP_DEST_HOST_UNREACHABLE
		{"too big last error", 0, reply(0), syscall.Errno(ipPacketTooBig), resultFragNeeded},
		{"timeout", 0, reply(0), syscall.Errno(11010), resultLoss}, // IP_REQ_TIMED_OUT
		{"nil error", 0, reply(0), nil, resultLoss},
	}
	for _, c := range cases {
		if got := echoStatus(c.n, c.reply, c.err); got != c.want {
			t.Errorf("%s: echoStatus = %v, want %v", c.name, got, c.want)
		}
	}
}
