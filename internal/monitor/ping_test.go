package monitor

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseRTT(t *testing.T) {
	cases := []struct {
		out  string
		rtt  float64
		want bool
	}{
		{"64 bytes from 8.8.8.8: icmp_seq=1 ttl=117 time=12.3 ms", 12.3, true},
		{"Reply from 8.8.8.8: bytes=32 time=15ms TTL=117", 15, true},
		{"Reply from 192.168.1.1: bytes=32 time<1ms TTL=64", 1, true},
		{"回覆自 8.8.8.8: 位元組=32 時間=12ms TTL=117", 12, true},
		{"回覆自 192.168.1.1: 位元組=32 時間<1ms TTL=64", 1, true},
		{"Request timed out.", 0, false},
		{"要求等候逾時。", 0, false},
		{"time=abc ms", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		rtt, ok := parseRTT(c.out)
		if ok != c.want || rtt != c.rtt {
			t.Errorf("parseRTT(%q) = %v, %v; want %v, %v", c.out, rtt, ok, c.rtt, c.want)
		}
	}
}

func TestProbeTracker(t *testing.T) {
	tr := newProbeTracker(500 * time.Millisecond)
	t0 := time.Unix(0, 0)
	timeout := time.Second

	tr.sent(0, t0)
	tr.sent(1, t0)
	tr.sent(2, t0.Add(500*time.Millisecond))

	if !tr.recv(1) {
		t.Fatal("in-flight reply should count")
	}
	if tr.recv(1) {
		t.Error("duplicate reply must not count twice")
	}
	if tr.recv(7) {
		t.Error("reply for unknown seq must not count")
	}
	if n := tr.expire(t0.Add(900*time.Millisecond), timeout); n != 0 {
		t.Errorf("expired %d before timeout", n)
	}
	if n := tr.expire(t0.Add(timeout), timeout); n != 1 {
		t.Errorf("expired %d, want 1 (seq 0)", n)
	}
	if tr.recv(0) {
		t.Error("late reply after timeout must not count")
	}
	if !tr.recv(2) {
		t.Error("seq 2 still in flight")
	}
	if n := tr.expire(t0.Add(time.Hour), timeout); n != 0 {
		t.Errorf("nothing should remain, expired %d", n)
	}
}

func TestProbeTrackerSeqWrap(t *testing.T) {
	tr := newProbeTracker(500 * time.Millisecond)
	now := time.Now()
	tr.sent(65535, now)
	tr.sent(0, now)
	if !tr.recv(0) || !tr.recv(65535) {
		t.Error("wrapped sequence numbers should be tracked independently")
	}
}

// issue #17：pro-bing 送出失敗時不遞增序號、下一輪以同一序號重送。前一次若仍在途，
// 重送時記為一次丟包並重新計時；同一輪內的立即重試（ENOBUFS）或先失敗後成功不重複計算
func TestProbeTrackerResendSameSeq(t *testing.T) {
	tr := newProbeTracker(500 * time.Millisecond)
	t0 := time.Unix(0, 0)
	timeout := time.Second

	losses := 0
	for i := range 3 {
		if tr.sent(5, t0.Add(time.Duration(i)*time.Second)) {
			losses++
		}
	}
	if losses != 2 {
		t.Errorf("re-sending seq 5 three times: %d losses, want 2", losses)
	}
	// 最後一次在 t0+2s 重新計時：逾時從那時起算
	if n := tr.expire(t0.Add(2900*time.Millisecond), timeout); n != 0 {
		t.Errorf("expired %d before the re-armed timeout", n)
	}
	if n := tr.expire(t0.Add(3*time.Second), timeout); n != 1 {
		t.Errorf("expired %d, want 1", n)
	}

	// 同一輪內的重試保留原本的送出時間，之後的回覆照常結算一次
	tr.sent(7, t0)
	if tr.sent(7, t0.Add(time.Millisecond)) {
		t.Error("an immediate retry of the same probe must not count as a loss")
	}
	if n := tr.expire(t0.Add(timeout), timeout); n != 1 {
		t.Errorf("immediate retry re-armed the probe: expired %d, want 1", n)
	}
	tr.sent(8, t0)
	tr.sent(8, t0.Add(time.Millisecond))
	if !tr.recv(8) || tr.recv(8) {
		t.Error("a retried probe must settle exactly once")
	}
}

func TestProbeTimeout(t *testing.T) {
	for interval, want := range map[time.Duration]time.Duration{
		200 * time.Millisecond: time.Second,
		3 * time.Second:        3 * time.Second,
		time.Minute:            5 * time.Second,
		5 * time.Minute:        5 * time.Second,
	} {
		if got := probeTimeout(interval); got != want {
			t.Errorf("probeTimeout(%s) = %s, want clamp(interval, 1s, 5s) = %s", interval, got, want)
		}
	}
	// 明確設定的 timeout 固定，與間隔無關
	fixed := ProbeOptions{Size: DefaultSize, Timeout: 2 * time.Second}
	if fixed.timeoutFor(time.Minute) != 2*time.Second || fixed.timeoutFor(500*time.Millisecond) != 2*time.Second {
		t.Error("an explicit timeout must not follow the interval")
	}
	if (ProbeOptions{Size: DefaultSize}).timeoutFor(time.Minute) != 5*time.Second {
		t.Error("timeout 0 means automatic")
	}
}

func TestLoadConfigTimeout(t *testing.T) {
	cfg, err := LoadConfig([]byte("interval: 60s\ntimeout: 2s\ndevices:\n  - {name: a, ip: 192.0.2.1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Probe().Timeout != 2*time.Second {
		t.Fatalf("timeout = %s", cfg.Probe().Timeout)
	}
	for _, bad := range []string{"abc", "50ms", "61s"} {
		if _, err := LoadConfig([]byte("timeout: " + bad + "\ndevices:\n  - {name: a, ip: 192.0.2.1}\n")); err == nil || !strings.Contains(err.Error(), "timeout") {
			t.Errorf("timeout %s: want a timeout error, got %v", bad, err)
		}
	}
}

func TestPingArgs(t *testing.T) {
	ip := "192.0.2.1"
	def := ProbeOptions{Size: DefaultSize}
	cases := map[string][]string{
		"windows": {"-n", "1", "-w", "1500", "-l", "56", ip},
		"darwin":  {"-c", "1", "-W", "1500", "-t", "2", "-s", "56", ip},
		"linux":   {"-c", "1", "-W", "2", "-s", "56", ip},
	}
	for goos, want := range cases {
		if got := pingArgs(goos, ip, 1500*time.Millisecond, def); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", goos, got, want)
		}
	}
}

// macOS 的 ping 只支援 IPv4，IPv6 要用 ping6（issue #19）；其他系統一律用 ping
func TestPingName(t *testing.T) {
	cases := []struct {
		goos, ip, want string
	}{
		{"darwin", "192.0.2.1", "ping"},
		{"darwin", "::ffff:192.0.2.1", "ping"},
		{"darwin", "::1", "ping6"},
		{"darwin", "2001:db8::1", "ping6"},
		{"linux", "2001:db8::1", "ping"},
		{"windows", "::1", "ping"},
		{"freebsd", "192.0.2.1", "ping"},
	}
	for _, c := range cases {
		if got := pingName(c.goos, c.ip); got != c.want {
			t.Errorf("pingName(%q, %q) = %q, want %q", c.goos, c.ip, got, c.want)
		}
	}
}

func TestPingArgsSizeAndDF(t *testing.T) {
	v4, v6 := "192.0.2.1", "2001:db8::1"
	big := ProbeOptions{Size: 1472, DF: true}
	cases := []struct {
		goos, ip string
		opts     ProbeOptions
		want     []string
	}{
		{"windows", v4, big, []string{"-n", "1", "-w", "1000", "-l", "1472", "-f", v4}},
		{"darwin", v4, big, []string{"-c", "1", "-W", "1000", "-t", "1", "-s", "1472", "-D", v4}},
		{"linux", v4, big, []string{"-c", "1", "-W", "1", "-s", "1472", "-M", "do", v4}},
		{"freebsd", v4, big, []string{"-c", "1", "-W", "1", "-s", "1472", "-M", "do", v4}},
		// 沒設 DF：只帶大小
		{"windows", v4, ProbeOptions{Size: 512}, []string{"-n", "1", "-w", "1000", "-l", "512", v4}},
		{"linux", v4, ProbeOptions{Size: 512}, []string{"-c", "1", "-W", "1", "-s", "512", v4}},
		// IPv6 忽略 DF（-f／-D 只支援 IPv4）
		{"windows", v6, big, []string{"-n", "1", "-w", "1000", "-l", "1472", v6}},
		// macOS 的 IPv6 走 ping6：沒有逾時參數（-W／-t 在 ping6 是節點資訊查詢），也不帶 -D
		{"darwin", v6, big, []string{"-c", "1", "-s", "1472", v6}},
		{"darwin", "::1", ProbeOptions{Size: DefaultSize}, []string{"-c", "1", "-s", "56", "::1"}},
		// IPv4-mapped IPv6 視為 IPv4，仍走 ping
		{"darwin", "::ffff:192.0.2.1", ProbeOptions{Size: DefaultSize}, []string{"-c", "1", "-W", "1000", "-t", "1", "-s", "56", "::ffff:192.0.2.1"}},
		{"linux", v6, big, []string{"-c", "1", "-W", "1", "-s", "1472", v6}},
	}
	for _, c := range cases {
		if got := pingArgs(c.goos, c.ip, time.Second, c.opts); !slices.Equal(got, c.want) {
			t.Errorf("%s %s %+v: %v, want %v", c.goos, c.ip, c.opts, got, c.want)
		}
	}
}
