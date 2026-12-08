package monitor

import (
	"context"
	"os/exec"
	"regexp"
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
	out := systemPing(context.Background(), "127.0.0.1", time.Second)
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

// 192.0.2.1 是 TEST-NET-1，不會有回覆：必須判定失敗，且在逾時後約 1 秒內返回
func TestSystemPingBlackhole(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("no ping executable:", err)
	}
	if _, ok := parseRTT(systemPing(context.Background(), "127.0.0.1", time.Second)); !ok {
		t.Skip("loopback ping does not work here; blackhole result would prove nothing")
	}
	const timeout = time.Second
	start := time.Now()
	out := systemPing(context.Background(), "192.0.2.1", timeout)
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
	_ = systemPing(ctx, "192.0.2.1", 5*time.Second)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("canceled ping took %v", elapsed)
	}
}
