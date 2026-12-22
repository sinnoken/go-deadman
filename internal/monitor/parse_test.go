package monitor

import (
	"os/exec"
	"testing"
	"unicode/utf8"
)

// Windows ping in each locale and Linux/macOS output. Non-English formats are compiled from known Windows output per locale,
// not yet verified on real machines one by one; the English and Traditional Chinese formats are also in TestParseRTT.
func TestParseRTTLocales(t *testing.T) {
	cases := []struct {
		name, out string
		rtt       float64
		want      bool
	}{
		{"linux", "64 bytes from 127.0.0.1: icmp_seq=1 ttl=64 time=0.045 ms", 0.045, true},
		{"macos", "64 bytes from 127.0.0.1: icmp_seq=0 ttl=64 time=0.061 ms", 0.061, true},
		{"zh-CN", "来自 8.8.8.8 的回复: 字节=32 时间=15ms TTL=117", 15, true},
		{"zh-CN <1ms", "来自 192.168.1.1 的回复: 字节=32 时间<1ms TTL=64", 1, true},
		{"ja", "8.8.8.8 からの応答: バイト数 =32 時間 =15ms TTL=117", 15, true},
		{"ja <1ms", "192.168.1.1 からの応答: バイト数 =32 時間 <1ms TTL=64", 1, true},
		{"ko", "8.8.8.8의 응답: 바이트=32 시간=15ms TTL=117", 15, true},
		{"de", "Antwort von 8.8.8.8: Bytes=32 Zeit=15ms TTL=117", 15, true},
		{"fr", "Réponse de 8.8.8.8 : octets=32 temps=15 ms TTL=117", 15, true},
		{"es", "Respuesta desde 8.8.8.8: bytes=32 tiempo=15ms TTL=117", 15, true},
		{"pt", "Resposta de 8.8.8.8: bytes=32 tempo=15ms TTL=117", 15, true},
		{"decimal comma", "Antwort von 8.8.8.8: Zeit=1,5ms", 1.5, true},

		// for destination unreachable Windows still prints Reply from but without an RTT; it must count as failure
		{"win unreachable", "Reply from 192.168.1.5: Destination host unreachable.", 0, false},
		{"zh-TW unreachable", "回覆自 192.168.1.5: 目的地主機無法連線。", 0, false},
		{"linux unreachable", "From 192.168.1.5 icmp_seq=1 Destination Host Unreachable", 0, false},
		// the "time 0ms" in the Linux statistics line is not an RTT
		{"linux summary", "1 packets transmitted, 0 received, 100% packet loss, time 0ms", 0, false},
		{"no unit", "Reply from 8.8.8.8: time=12", 0, false},
		{"ttl expired", "Reply from 10.0.0.1: TTL expired in transit.", 0, false},
		{"linux ttl exceeded", "From 10.0.0.1 icmp_seq=1 Time to live exceeded", 0, false},

		// IPv6 replies have no TTL: Windows prints only time, macOS prints hlim
		{"win ipv6", "Reply from ::1: time<1ms", 1, true},
		{"win ipv6 15ms", "Reply from 2001:4860:4860::8888: time=15ms", 15, true},
		{"macos ipv6", "16 bytes from ::1, icmp_seq=0 hlim=64 time=0.067 ms", 0.067, true},
		{"linux ipv6", "64 bytes from ::1: icmp_seq=1 ttl=64 time=0.030 ms", 0.03, true},

		// a statistics line is never an RTT
		{"win stats", "    Minimum = 0ms, Maximum = 0ms, Average = 0ms", 0, false},
		{"win stats one value", "    Minimum = 0ms", 0, false},
		{"linux rtt summary", "rtt min/avg/max/mdev = 0.045/0.045/0.045/0.000 ms", 0, false},
		{"macos round-trip", "round-trip min/avg/max/stddev = 0.061/0.061/0.061/0.000 ms", 0, false},
	}
	for _, c := range cases {
		rtt, ok := parseRTT(c.out)
		if ok != c.want || rtt != c.rtt {
			t.Errorf("%s: parseRTT(%q) = %v, %v; want %v, %v", c.name, c.out, rtt, ok, c.rtt, c.want)
		}
	}
}

// Windows ping.exe writes in the console code page, not UTF-8. These are the raw bytes per locale
// (produced with Python str.encode('cp950'/'gbk'/'shift_jis'/'cp949')),
// and parseRTT must extract the RTT without decoding.
func TestParseRTTCodePages(t *testing.T) {
	cases := []struct {
		name, out string
		rtt       float64
		want      bool
	}{
		// 回覆自 8.8.8.8: 位元組=32 時間=12ms TTL=117
		{"cp950", "\xa6^\xc2\xd0\xa6\xdb 8.8.8.8: \xa6\xec\xa4\xb8\xb2\xd5=32 \xae\xc9\xb6\xa1=12ms TTL=117", 12, true},
		// 回覆自 192.168.1.1: 位元組=32 時間<1ms TTL=64
		{"cp950 <1ms", "\xa6^\xc2\xd0\xa6\xdb 192.168.1.1: \xa6\xec\xa4\xb8\xb2\xd5=32 \xae\xc9\xb6\xa1<1ms TTL=64", 1, true},
		// 回覆自 ::1: 時間<1ms（IPv6，沒有 TTL）
		{"cp950 ipv6", "\xa6^\xc2\xd0\xa6\xdb ::1: \xae\xc9\xb6\xa1<1ms", 1, true},
		// 回覆自 192.168.1.5: 目的地主機無法連線。
		{"cp950 unreachable", "\xa6^\xc2\xd0\xa6\xdb 192.168.1.5: \xa5\xd8\xaa\xba\xa6a\xa5D\xbe\xf7\xb5L\xaak\xb3s\xbdu\xa1C", 0, false},
		// 要求等候逾時。
		{"cp950 timeout", "\xadn\xa8D\xb5\xa5\xad\xd4\xb9O\xae\xc9\xa1C", 0, false}, //nolint:misspell // CP950 byte escapes, not English
		// 最小值 = 0ms，最大值 = 0ms，平均 = 0ms
		{"cp950 stats", "    \xb3\xcc\xa4p\xad\xc8 = 0ms\xa1A\xb3\xcc\xa4j\xad\xc8 = 0ms\xa1A\xa5\xad\xa7\xa1 = 0ms", 0, false},
		// 来自 8.8.8.8 的回复: 字节=32 时间=15ms TTL=117
		{"gbk", "\xc0\xb4\xd7\xd4 8.8.8.8 \xb5\xc4\xbb\xd8\xb8\xb4: \xd7\xd6\xbd\xda=32 \xca\xb1\xbc\xe4=15ms TTL=117", 15, true},
		// 请求超时。
		{"gbk timeout", "\xc7\xeb\xc7\xf3\xb3\xac\xca\xb1\xa1\xa3", 0, false},
		// 8.8.8.8 からの応答: バイト数 =32 時間 =15ms TTL=117
		{"shift_jis", "8.8.8.8 \x82\xa9\x82\xe7\x82\xcc\x89\x9e\x93\x9a: \x83o\x83C\x83g\x90\x94 =32 \x8e\x9e\x8a\xd4 =15ms TTL=117", 15, true},
		// 192.168.1.1 からの応答: バイト数 =32 時間 <1ms TTL=64
		{"shift_jis <1ms", "192.168.1.1 \x82\xa9\x82\xe7\x82\xcc\x89\x9e\x93\x9a: \x83o\x83C\x83g\x90\x94 =32 \x8e\x9e\x8a\xd4 <1ms TTL=64", 1, true},
		// 8.8.8.8의 응답: 바이트=32 시간=15ms TTL=117
		{"cp949", "8.8.8.8\xc0\xc7 \xc0\xc0\xb4\xe4: \xb9\xd9\xc0\xcc\xc6\xae=32 \xbd\xc3\xb0\xa3=15ms TTL=117", 15, true},
	}
	for _, c := range cases {
		if utf8.ValidString(c.out) {
			t.Errorf("%s: test input must be raw code-page bytes, not valid UTF-8", c.name)
		}
		rtt, ok := parseRTT(c.out)
		if ok != c.want || rtt != c.rtt {
			t.Errorf("%s: parseRTT(%q) = %v, %v; want %v, %v", c.name, c.out, rtt, ok, c.rtt, c.want)
		}
	}
}

// Full Windows ping.exe output (CRLF line endings), including the header and statistics block
func TestParseRTTWindowsFullOutput(t *testing.T) {
	cases := []struct {
		name, out string
		rtt       float64
		want      bool
	}{
		{"success", "\r\nPinging 8.8.8.8 with 32 bytes of data:\r\n" +
			"Reply from 8.8.8.8: bytes=32 time=15ms TTL=117\r\n\r\n" +
			"Ping statistics for 8.8.8.8:\r\n" +
			"    Packets: Sent = 1, Received = 1, Lost = 0 (0% loss),\r\n" +
			"Approximate round trip times in milli-seconds:\r\n" +
			"    Minimum = 15ms, Maximum = 15ms, Average = 15ms\r\n", 15, true},
		{"timeout", "\r\nPinging 192.0.2.1 with 32 bytes of data:\r\n" +
			"Request timed out.\r\n\r\n" +
			"Ping statistics for 192.0.2.1:\r\n" +
			"    Packets: Sent = 1, Received = 0, Lost = 1 (100% loss),\r\n", 0, false},
		// destination unreachable counts as Received = 1, and the statistics block still prints Minimum = 0ms
		{"unreachable", "\r\nPinging 192.168.1.5 with 32 bytes of data:\r\n" +
			"Reply from 192.168.1.2: Destination host unreachable.\r\n\r\n" +
			"Ping statistics for 192.168.1.5:\r\n" +
			"    Packets: Sent = 1, Received = 1, Lost = 0 (0% loss),\r\n" +
			"Approximate round trip times in milli-seconds:\r\n" +
			"    Minimum = 0ms, Maximum = 0ms, Average = 0ms\r\n", 0, false},
		{"ipv6 success", "\r\nPinging ::1 with 32 bytes of data:\r\n" +
			"Reply from ::1: time<1ms \r\n\r\n" +
			"Ping statistics for ::1:\r\n" +
			"    Packets: Sent = 1, Received = 1, Lost = 0 (0% loss),\r\n" +
			"Approximate round trip times in milli-seconds:\r\n" +
			"    Minimum = 0ms, Maximum = 0ms, Average = 0ms\r\n", 1, true},
		// CP950 success output: Ping 8.8.8.8 (使用 32 位元組的資料):／回覆自 ...／8.8.8.8 的 Ping 統計資料:
		{"cp950 success", "\r\nPing 8.8.8.8 (\xa8\xcf\xa5\xce 32 \xa6\xec\xa4\xb8\xb2\xd5\xaa\xba\xb8\xea\xae\xc6):\r\n" +
			"\xa6^\xc2\xd0\xa6\xdb 8.8.8.8: \xa6\xec\xa4\xb8\xb2\xd5=32 \xae\xc9\xb6\xa1=12ms TTL=117\r\n\r\n" +
			"    \xb3\xcc\xa4p\xad\xc8 = 12ms\xa1A\xb3\xcc\xa4j\xad\xc8 = 12ms\xa1A\xa5\xad\xa7\xa1 = 12ms\r\n", 12, true},
		{"cp950 unreachable", "\xa6^\xc2\xd0\xa6\xdb 192.168.1.2: \xa5\xd8\xaa\xba\xa6a\xa5D\xbe\xf7\xb5L\xaak\xb3s\xbdu\xa1C\r\n\r\n" +
			"    \xb3\xcc\xa4p\xad\xc8 = 0ms\xa1A\xb3\xcc\xa4j\xad\xc8 = 0ms\xa1A\xa5\xad\xa7\xa1 = 0ms\r\n", 0, false},
	}
	for _, c := range cases {
		rtt, ok := parseRTT(c.out)
		if ok != c.want || rtt != c.rtt {
			t.Errorf("%s: parseRTT(%q) = %v, %v; want %v, %v", c.name, c.out, rtt, ok, c.rtt, c.want)
		}
	}
}

// Full Linux/macOS output: the statistics lines (time 0ms, rtt min/avg/max) must not be taken as an RTT
func TestParseRTTUnixFullOutput(t *testing.T) {
	cases := []struct {
		name, out string
		rtt       float64
		want      bool
	}{
		{"linux success", "PING 127.0.0.1 (127.0.0.1) 56(84) bytes of data.\n" +
			"64 bytes from 127.0.0.1: icmp_seq=1 ttl=64 time=0.045 ms\n\n" +
			"--- 127.0.0.1 ping statistics ---\n" +
			"1 packets transmitted, 1 received, 0% packet loss, time 0ms\n" +
			"rtt min/avg/max/mdev = 0.045/0.045/0.045/0.000 ms\n", 0.045, true},
		{"linux timeout", "PING 192.0.2.1 (192.0.2.1) 56(84) bytes of data.\n\n" +
			"--- 192.0.2.1 ping statistics ---\n" +
			"1 packets transmitted, 0 received, 100% packet loss, time 0ms\n", 0, false},
		{"linux unreachable", "PING 192.168.1.5 (192.168.1.5) 56(84) bytes of data.\n" +
			"From 192.168.1.2 icmp_seq=1 Destination Host Unreachable\n\n" +
			"--- 192.168.1.5 ping statistics ---\n" +
			"1 packets transmitted, 0 received, +1 errors, 100% packet loss, time 0ms\n", 0, false},
		{"macos success", "PING 127.0.0.1 (127.0.0.1): 56 data bytes\n" +
			"64 bytes from 127.0.0.1: icmp_seq=0 ttl=64 time=0.061 ms\n\n" +
			"--- 127.0.0.1 ping statistics ---\n" +
			"1 packets transmitted, 1 packets received, 0.0% packet loss\n" +
			"round-trip min/avg/max/stddev = 0.061/0.061/0.061/0.000 ms\n", 0.061, true},
		{"macos timeout", "PING 192.0.2.1 (192.0.2.1): 56 data bytes\n\n" +
			"--- 192.0.2.1 ping statistics ---\n" +
			"1 packets transmitted, 0 packets received, 100.0% packet loss\n", 0, false},
		// Real macOS ping6 output (macOS 26): reply lines have no TTL, only hlim=; the statistics line's
		// std-dev may be nan, followed by / rather than ms
		{"macos ping6 success", "PING6(56=40+8+8 bytes) ::1 --> ::1\n" +
			"16 bytes from ::1, icmp_seq=0 hlim=64 time=0.112 ms\n\n" +
			"--- ::1 ping6 statistics ---\n" +
			"1 packets transmitted, 1 packets received, 0.0% packet loss\n" +
			"round-trip min/avg/max/std-dev = 0.112/0.112/0.112/0.000 ms\n", 0.112, true},
		{"macos ping6 sized", "PING6(1520=40+8+1472 bytes) ::1 --> ::1\n" +
			"1480 bytes from ::1, icmp_seq=0 hlim=64 time=0.064 ms\n\n" +
			"--- ::1 ping6 statistics ---\n" +
			"1 packets transmitted, 1 packets received, 0.0% packet loss\n" +
			"round-trip min/avg/max/std-dev = 0.064/0.064/0.064/nan ms\n", 0.064, true},
		{"macos ping6 link-local", "PING6(56=40+8+8 bytes) fe80::1%lo0 --> fe80::1%lo0\n" +
			"16 bytes from fe80::1%lo0, icmp_seq=0 hlim=64 time=0.219 ms\n", 0.219, true},
		{"macos ping6 timeout", "PING6(56=40+8+8 bytes) 2001:db8:1::2 --> 2001:db8::1\n\n" +
			"--- 2001:db8::1 ping6 statistics ---\n" +
			"1 packets transmitted, 0 packets received, 100.0% packet loss\n", 0, false},
		// systemPing ends ping6 on timeout, leaving only the header
		{"macos ping6 killed", "PING6(56=40+8+8 bytes) 2001:db8:1::2 --> 2001:db8::1\n", 0, false},
		{"macos ping6 too big", "ping6: you need -b to increase socket buffer size\n" +
			"ping6: sendmsg: Message too long\n" +
			"PING6(9048=40+8+9000 bytes) ::1 --> ::1\n" +
			"ping6: wrote ::1 9008 chars, ret=-1\n\n" +
			"--- ::1 ping6 statistics ---\n" +
			"1 packets transmitted, 0 packets received, 100.0% packet loss\n", 0, false},
	}
	for _, c := range cases {
		rtt, ok := parseRTT(c.out)
		if ok != c.want || rtt != c.rtt {
			t.Errorf("%s: parseRTT(%q) = %v, %v; want %v, %v", c.name, c.out, rtt, ok, c.rtt, c.want)
		}
	}
}

// parsePing separates success / loss / needs-fragmentation; with an RTT it behaves like parseRTT,
// and a fragmentation message counts only when DF is set
func TestParsePing(t *testing.T) {
	cases := []struct {
		name, out string
		df        bool
		res       probeResult
		rtt       float64
	}{
		{"linux reply", "64 bytes from 127.0.0.1: icmp_seq=1 ttl=64 time=0.045 ms", true, resultOK, 0.045},
		{"win reply", "Reply from 8.8.8.8: bytes=1472 time=15ms TTL=117", false, resultOK, 15},
		{"linux no raw", "ping: socket: Operation not permitted\n", true, resultLoss, 0},
		{"timeout", "Request timed out.", true, resultLoss, 0},
		{"empty", "", true, resultLoss, 0},

		{"linux router", "From 10.0.0.1 icmp_seq=1 Frag needed and DF set (mtu = 1400)", true, resultFragNeeded, 0},
		{"linux local", "ping: local error: message too long, mtu=1500", true, resultFragNeeded, 0},
		{"linux local old", "ping: local error: Message too long, mtu=1500", true, resultFragNeeded, 0},
		{"macos local", "ping: sendto: Message too long\nPING 127.0.0.1 (127.0.0.1): 9000 data bytes\n\n--- 127.0.0.1 ping statistics ---\n1 packets transmitted, 0 packets received, 100.0% packet loss\n", true, resultFragNeeded, 0},
		{"macos router", "36 bytes from 10.0.0.1: frag needed and DF set (MTU 1400)", true, resultFragNeeded, 0},
		{"win english", "\r\nPinging 8.8.8.8 with 1473 bytes of data:\r\nPacket needs to be fragmented but DF set.\r\n\r\nPing statistics for 8.8.8.8:\r\n    Packets: Sent = 1, Received = 0, Lost = 1 (100% loss),\r\n", true, resultFragNeeded, 0},
		{"fragmentation needed", "ICMP fragmentation needed", true, resultFragNeeded, 0},

		// no DF: the same message just means the packet exceeds the system limit, recorded as loss
		{"macos too big no df", "ping: sendto: Message too long", false, resultLoss, 0},
		// IPv6 never sets DF (effectiveDF), so ping6's Message too long is always loss
		{"macos ping6 too big", "ping6: you need -b to increase socket buffer size\nping6: sendmsg: Message too long\nPING6(9048=40+8+9000 bytes) ::1 --> ::1\n", false, resultLoss, 0},
		{"linux no df", "ping: local error: message too long, mtu=1500", false, resultLoss, 0},

		// a reply is always success, even if the same output also has a fragmentation message (e.g. first packet fails, later ones succeed)
		{"reply wins", "ping: sendto: Message too long\n64 bytes from 127.0.0.1: icmp_seq=1 ttl=64 time=0.1 ms", true, resultOK, 0.1},
		// TTL or ordinary text must not be mistaken for mtu=
		{"no false mtu", "Reply from 10.0.0.1: Destination net unreachable. smtu x", true, resultLoss, 0},

		// raw code-page bytes wrapped around an ASCII message: cp950 for "error" (\xbf\xf9\xbb\x7e) on both sides
		{"cp950 around marker", "\xbf\xf9\xbb\x7e: Packet needs to be fragmented but DF set. \xbf\xf9\xbb\x7e", true, resultFragNeeded, 0},
		{"gbk around mtu", "\xb4\xed\xce\xf3 mtu=1400 \xb4\xed\xce\xf3", true, resultFragNeeded, 0},
		// A localized Windows message (non-ASCII) doesn't match and is recorded only as loss (known limitation).
		// "封包需要分段，但已設定 DF。" (cp950)
		{"cp950 localized", "\xab\xca\xa5]\xbb\xdd\xadn\xa4\xc0\xacq\xa1A\xa6\xfd\xa4w\xb3]\xa9w DF\xa1C", true, resultLoss, 0}, //nolint:misspell // CP950 byte escapes, not English
	}
	for _, c := range cases {
		res, rtt := parsePing(c.out, c.df)
		if res != c.res || rtt != c.rtt {
			t.Errorf("%s: parsePing(%q, %v) = %v, %v; want %v, %v", c.name, c.out, c.df, res, rtt, c.res, c.rtt)
		}
		if r, ok := parseRTT(c.out); ok != (c.res == resultOK) || (ok && r != c.rtt) {
			t.Errorf("%s: parseRTT disagrees: %v, %v", c.name, r, ok)
		}
	}
}

func TestFallbackPathErr(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		out  string
		res  probeResult
		want PathErr
	}{
		{"linux eperm", nil, "ping: socket: Operation not permitted\n", resultLoss, PathNoPermission},
		{"macos denied", nil, "ping: icmp socket: Permission denied\n", resultLoss, PathNoPermission},
		{"reply wins", nil, "Operation not permitted\n64 bytes from 1.1.1.1: icmp_seq=1 ttl=64 time=1 ms", resultOK, PathOK},
		{"plain loss", nil, "Request timed out.", resultLoss, PathOK},
		{"start error", exec.ErrNotFound, "", resultLoss, PathPingNotFound},
	} {
		if got := fallbackPathErr(c.err, c.out, c.res); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// A reset drops a stale path error with the rest of the statistics.
func TestResetClearsPathErr(t *testing.T) {
	d := &Device{PathErr: PathOther}
	d.ResetStats()
	if got := d.Snapshot().PathErr; got != PathOK {
		t.Errorf("PathErr = %v after reset, want none", got)
	}
}
