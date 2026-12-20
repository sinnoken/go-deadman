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

// replyHint 判斷系統 ping 是否印出了回覆行（有 TTL= 或 =N ms）；
// 用來區分「parseRTT 解析錯誤」與「環境不允許 ping（沙箱、無權限）」
var replyHint = regexp.MustCompile(`(?i)ttl=|[=<]\s*[0-9.,]+\s*ms`)

// 呼叫真正的系統 ping（不經測試替換點），確認 pingArgs 與 parseRTT 在目前的作業系統上
// 搭配正確。GitHub runner 擋外部 ICMP，但 loopback 可以；環境不允許 ping 時略過而不是失敗。
func TestSystemPingLoopback(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	out := systemPing(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize})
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

// IPv6 loopback：macOS 要改用 ping6（issue #19），其他系統的 ping 直接支援 IPv6。
// 環境沒有 IPv6 loopback 或不允許 ping 時略過。
func TestSystemPingLoopbackIPv6(t *testing.T) {
	ip := netip.MustParseAddr("::1")
	if _, err := exec.LookPath(pingName(runtime.GOOS, ip)); err != nil {
		t.Skip("no ping executable for IPv6:", err)
	}
	out := systemPing(context.Background(), ip, time.Second, ProbeOptions{Size: DefaultSize})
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

// 192.0.2.1 是 TEST-NET-1，不會有回覆：必須判定失敗，且在逾時後約 1 秒內返回
func TestSystemPingBlackhole(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	if _, ok := parseRTT(systemPing(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize})); !ok {
		t.Skip("loopback ping does not work here; blackhole result would prove nothing")
	}
	const timeout = time.Second
	start := time.Now()
	out := systemPing(context.Background(), netip.MustParseAddr("192.0.2.1"), timeout, ProbeOptions{Size: DefaultSize})
	elapsed := time.Since(start)
	if rtt, ok := parseRTT(out); ok {
		t.Errorf("parseRTT = %v, true for an unreachable target, output:\n%s", rtt, out)
	}
	if elapsed > timeout+time.Second {
		t.Errorf("ping took %v, want <= %v", elapsed, timeout+time.Second)
	}
}

// 取消 ctx 時，卡在等待回覆的系統 ping 要立即結束
func TestSystemPingCancel(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = systemPing(ctx, netip.MustParseAddr("192.0.2.1"), 5*time.Second, ProbeOptions{Size: DefaultSize})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("canceled ping took %v", elapsed)
	}
}

// 指定大小的系統 ping：1472 bytes 在 loopback 上必定成功（loopback MTU 遠大於 1500）
func TestSystemPingLoopbackSize(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	opts := ProbeOptions{Size: 1472}
	out := systemPing(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, opts)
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

// DF + 9000 bytes：loopback 的 MTU 通常夠大而成功，但各系統的上限不同（例如 macOS 一般權限
// 約 8 KB，會印 Message too long），所以只確認不當機、且解析結果與輸出一致：
// 有回覆行就必須解析成成功，否則是丟包或需要分段。不支援 DF 參數的 ping 會略過。
func TestSystemPingLoopbackDF(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	if _, ok := parseRTT(systemPing(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, ProbeOptions{Size: DefaultSize})); !ok {
		t.Skip("loopback ping does not work here")
	}
	opts := ProbeOptions{Size: 9000, DF: true}
	out := systemPing(context.Background(), netip.MustParseAddr("127.0.0.1"), time.Second, opts)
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

// unsupportedFlag 比對「不認得參數」的常見訊息（例如 busybox 沒有 -M）
var unsupportedFlag = regexp.MustCompile(`(?i)invalid option|unrecognized option|illegal option|bad option|usage:`)

// replyLine 判斷輸出是否有回覆行（含 TTL= 或 hlim=），排除統計列的 ms
var replyLine = regexp.MustCompile(`(?i)ttl=|hlim=`)
