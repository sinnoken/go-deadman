package monitor

import (
	"net/netip"
	"slices"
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

func TestPingArgs(t *testing.T) {
	ip := "192.0.2.1"
	def := ProbeOptions{Size: DefaultSize}
	cases := map[string][]string{
		"windows": {"-n", "1", "-w", "1500", "-l", "56", ip},
		"darwin":  {"-c", "1", "-W", "1500", "-t", "2", "-s", "56", ip},
		"linux":   {"-c", "1", "-W", "2", "-s", "56", ip},
	}
	for goos, want := range cases {
		if got := pingArgs(goos, netip.MustParseAddr(ip), 1500*time.Millisecond, def); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", goos, got, want)
		}
	}
}

// macOS ping supports IPv4 only, so IPv6 needs ping6 (issue #19); other systems always use ping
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
		if got := pingName(c.goos, netip.MustParseAddr(c.ip)); got != c.want {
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
		// no DF: size only
		{"windows", v4, ProbeOptions{Size: 512}, []string{"-n", "1", "-w", "1000", "-l", "512", v4}},
		{"linux", v4, ProbeOptions{Size: 512}, []string{"-c", "1", "-W", "1", "-s", "512", v4}},
		// IPv6 ignores DF (-f/-D are IPv4 only)
		{"windows", v6, big, []string{"-n", "1", "-w", "1000", "-l", "1472", v6}},
		// macOS IPv6 uses ping6: no timeout option (-W/-t are node-information queries in ping6) and no -D
		{"darwin", v6, big, []string{"-c", "1", "-s", "1472", v6}},
		{"darwin", "::1", ProbeOptions{Size: DefaultSize}, []string{"-c", "1", "-s", "56", "::1"}},
		// IPv4-mapped IPv6 counts as IPv4 and still uses ping
		{"darwin", "::ffff:192.0.2.1", ProbeOptions{Size: DefaultSize}, []string{"-c", "1", "-W", "1000", "-t", "1", "-s", "56", "::ffff:192.0.2.1"}},
		{"linux", v6, big, []string{"-c", "1", "-W", "1", "-s", "1472", v6}},
	}
	for _, c := range cases {
		if got := pingArgs(c.goos, netip.MustParseAddr(c.ip), time.Second, c.opts); !slices.Equal(got, c.want) {
			t.Errorf("%s %s %+v: %v, want %v", c.goos, c.ip, c.opts, got, c.want)
		}
	}
}
