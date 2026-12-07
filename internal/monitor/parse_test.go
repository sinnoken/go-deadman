package monitor

import "testing"

// 各語系 Windows ping 與 Linux／macOS 的輸出。非英文格式依各語系 Windows 的已知輸出整理，
// 尚未在實機逐一驗證；英文與繁中格式另見 TestParseRTT。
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

		// Windows 對「目的地無法連線」仍會印出 Reply from，但沒有 RTT，必須算失敗
		{"win unreachable", "Reply from 192.168.1.5: Destination host unreachable.", 0, false},
		{"zh-TW unreachable", "回覆自 192.168.1.5: 目的地主機無法連線。", 0, false},
		{"linux unreachable", "From 192.168.1.5 icmp_seq=1 Destination Host Unreachable", 0, false},
		// Linux 統計列的 "time 0ms" 不是 RTT
		{"linux summary", "1 packets transmitted, 0 received, 100% packet loss, time 0ms", 0, false},
		{"no unit", "Reply from 8.8.8.8: time=12", 0, false},
	}
	for _, c := range cases {
		rtt, ok := parseRTT(c.out)
		if ok != c.want || rtt != c.rtt {
			t.Errorf("%s: parseRTT(%q) = %v, %v; want %v, %v", c.name, c.out, rtt, ok, c.rtt, c.want)
		}
	}
}
