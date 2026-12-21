package monitor

import (
	"context"
	"net/netip"
	"os/exec"
	"regexp"
	"runtime"
	"testing"
	"time"
)

// replyHint says whether the system ping printed a reply line (TTL= or =N ms);
// it separates a parseRTT parse error from an environment that doesn't allow ping (sandbox, no privileges).
var replyHint = regexp.MustCompile(`(?i)ttl=|[=<]\s*[0-9.,]+\s*ms`)

// Calls the real system ping (bypassing the test seams) to confirm pingArgs and parseRTT work together on this OS.
// GitHub runners block external ICMP but allow loopback; skips rather than fails if the environment disallows ping.
func TestSystemPingLoopback(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	out := systemPingOut(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize})
	rtt, ok := parseRTT(out)
	if !ok {
		if !replyHint.MatchString(out) {
			t.Skipf("loopback ping not permitted here, output:\n%s", out)
		}
		t.Fatalf("parseRTT failed on real ping output:\n%s", out)
	}
	if rtt < 0 || rtt > 1000 {
		t.Errorf("loopback rtt = %v ms, output:\n%s", rtt, out)
	}
}

// IPv6 loopback: macOS must use ping6 (issue #19); ping elsewhere supports IPv6 directly.
// Skipped if there is no IPv6 loopback or ping isn't allowed.
func TestSystemPingLoopbackIPv6(t *testing.T) {
	ip := netip.MustParseAddr("::1")
	if _, err := exec.LookPath(pingName(runtime.GOOS, ip)); err != nil {
		t.Skip("no ping executable for IPv6:", err)
	}
	out := systemPingOut(context.Background(), ip, time.Second, ProbeOptions{Size: DefaultSize})
	rtt, ok := parseRTT(out)
	if !ok {
		if !replyHint.MatchString(out) {
			t.Skipf("IPv6 loopback ping not available here, output:\n%s", out)
		}
		t.Fatalf("parseRTT failed on real IPv6 ping output:\n%s", out)
	}
	if rtt < 0 || rtt > 1000 {
		t.Errorf("IPv6 loopback rtt = %v ms, output:\n%s", rtt, out)
	}
}

// 192.0.2.1 is TEST-NET-1 and never replies: it must be judged a failure and return within about 1s after the timeout.
func TestSystemPingBlackhole(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	if _, ok := parseRTT(systemPingOut(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize})); !ok {
		t.Skip("loopback ping does not work here; blackhole result would prove nothing")
	}
	const timeout = time.Second
	start := time.Now()
	out := systemPingOut(context.Background(), testAddr, timeout, ProbeOptions{Size: DefaultSize})
	elapsed := time.Since(start)
	if rtt, ok := parseRTT(out); ok {
		t.Errorf("parseRTT = %v, true for an unreachable target, output:\n%s", rtt, out)
	}
	if elapsed > timeout+time.Second {
		t.Errorf("ping took %v, want <= %v", elapsed, timeout+time.Second)
	}
}

// On ctx cancel, a system ping stuck waiting for a reply must end at once.
func TestSystemPingCancel(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = systemPingOut(ctx, testAddr, 5*time.Second, ProbeOptions{Size: DefaultSize})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("canceled ping took %v", elapsed)
	}
}

// System ping with a given size: 1472 bytes always succeeds on loopback (loopback MTU is far above 1500).
func TestSystemPingLoopbackSize(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	opts := ProbeOptions{Size: 1472}
	out := systemPingOut(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, opts)
	res, rtt := parsePing(out, false)
	if res != resultOK {
		if !replyHint.MatchString(out) {
			t.Skipf("sized loopback ping not permitted or flag unsupported here, output:\n%s", out)
		}
		t.Fatalf("parsePing = %v on real ping output:\n%s", res, out)
	}
	if rtt < 0 || rtt > 1000 {
		t.Errorf("loopback rtt = %v ms, output:\n%s", rtt, out)
	}
}

// DF + 9000 bytes: the loopback MTU is usually large enough to succeed, but limits differ per system (e.g. unprivileged macOS
// is about 8 KB and prints Message too long), so only check there is no crash and the parse matches the output:
// a reply line must parse as success, otherwise loss or needs-fragmentation. A ping without the DF option is skipped.
func TestSystemPingLoopbackDF(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	if _, ok := parseRTT(systemPingOut(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize})); !ok {
		t.Skip("loopback ping does not work here")
	}
	opts := ProbeOptions{Size: 9000, DF: true}
	out := systemPingOut(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, opts)
	if unsupportedFlag.MatchString(out) {
		t.Skipf("this ping lacks the size/DF flags, output:\n%s", out)
	}
	res, rtt := parsePing(out, true)
	t.Logf("result=%v rtt=%v output:\n%s", res, rtt, out)
	if replyLine.MatchString(out) && res != resultOK {
		t.Errorf("reply in output but parsePing = %v", res)
	}
	if res == resultOK && (rtt < 0 || rtt > 1000) {
		t.Errorf("loopback rtt = %v ms", rtt)
	}
}

// unsupportedFlag matches common "unknown option" messages (e.g. busybox has no -M).
var unsupportedFlag = regexp.MustCompile(`(?i)invalid option|unrecognized option|illegal option|bad option|usage:`)

// replyLine says whether the output has a reply line (TTL= or hlim=), excluding the ms in the statistics line.
var replyLine = regexp.MustCompile(`(?i)ttl=|hlim=`)

// systemPingOut is systemPing without the error, for tests that only parse the output.
func systemPingOut(ctx context.Context, addr netip.Addr, timeout time.Duration, opts ProbeOptions) string {
	out, _ := systemPing(ctx, addr, timeout, opts)
	return out
}
