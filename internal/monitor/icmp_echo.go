package monitor

import (
	"bytes"
	"encoding/binary"
	"net"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// 自行組裝與解析 ICMPv4 echo 的輔助函式（目前只有 macOS 的 DF session 使用，見 icmp_darwin.go）。
// 不加 build tag，讓封包格式與比對規則在所有 OS 的 CI 上都有測試。
//
// payload 格式：前 8 bytes 是 session 的隨機 token，接著 8 bytes 是送出時距 session 開始的
// 單調時間（奈秒，big-endian），其餘補 0。macOS 一般權限的 ICMP datagram socket 會收到本機
// 所有的 echo reply（包括其他目標、其他程式的），所以除了 ID 之外還要比對 token 與來源位址。

const (
	echoTokenLen  = 8
	echoHeaderLen = echoTokenLen + 8 // token + 時間戳；MinSize（24）一定放得下
	icmpProtoNum  = 1                // IPv4 header 的 protocol 欄位與 icmp.ParseMessage 使用的 ICMP 協定號
)

// echoMatch 是辨識「這個 session 送出的封包」所需的資訊
type echoMatch struct {
	id    int    // ICMP identifier（16 位元）
	token []byte // echoTokenLen bytes
	dst   net.IP // 目標 IPv4（4 bytes）
}

// echoReply 是 parseEchoReply 的結果：一般回覆帶送出時的時間戳；需要分段（ICMP type 3 code 4）
// 只有序號
type echoReply struct {
	seq        int
	stamp      time.Duration
	fragNeeded bool
}

// buildEchoRequest 組出 payload 為 size bytes 的 ICMPv4 echo request（含 checksum）
func buildEchoRequest(m echoMatch, seq int, stamp time.Duration, size int) ([]byte, error) {
	data := make([]byte, max(size, echoHeaderLen))
	copy(data, m.token)
	binary.BigEndian.PutUint64(data[echoTokenLen:], uint64(stamp)) // #nosec G115 -- 單調時間差，非負
	msg := icmp.Message{
		Type: ipv4.ICMPTypeEcho,
		Body: &icmp.Echo{ID: m.id, Seq: seq, Data: data},
	}
	return msg.Marshal(nil)
}

// stripIPv4Header 去掉開頭的 IPv4 header（若有）。macOS 的 ICMP datagram socket 設了
// IP_STRIPHDR 後不帶 header，但舊版核心仍會帶（golang/go#47369），比照 pro-bing 兩者都接受。
// ICMP 的 type 不會讓第一個 byte 的高 4 位元是 4（echo reply 為 0、目的地無法到達為 3）。
func stripIPv4Header(b []byte) []byte {
	if len(b) < ipv4.HeaderLen || b[0]>>4 != 4 {
		return b
	}
	if l := int(b[0]&0x0f) << 2; l >= ipv4.HeaderLen && l <= len(b) {
		return b[l:]
	}
	return b
}

// parseEchoReply 判斷收到的封包是否為本 session 的 echo reply 或「需要分段」通知。
// from 是送來的位址：echo reply 必須來自目標；需要分段的通知來自路徑上的路由器，
// 改以內含的原始封包（目的地、ID，以及有帶到的 token）比對。
func parseEchoReply(b []byte, from net.IP, m echoMatch) (echoReply, bool) {
	msg, err := icmp.ParseMessage(icmpProtoNum, stripIPv4Header(b))
	if err != nil {
		return echoReply{}, false
	}
	switch body := msg.Body.(type) {
	case *icmp.Echo:
		if msg.Type != ipv4.ICMPTypeEchoReply || body.ID != m.id || !from.Equal(m.dst) ||
			len(body.Data) < echoHeaderLen || !bytes.Equal(body.Data[:echoTokenLen], m.token) {
			return echoReply{}, false
		}
		stamp := time.Duration(binary.BigEndian.Uint64(body.Data[echoTokenLen:echoHeaderLen])) // #nosec G115 -- 由本 session 寫入
		return echoReply{seq: body.Seq, stamp: stamp}, true
	case *icmp.DstUnreach:
		if msg.Code != 4 { // fragmentation needed and DF set
			return echoReply{}, false
		}
		if seq, ok := matchQuotedEcho(body.Data, m); ok {
			return echoReply{seq: seq, fragNeeded: true}, true
		}
	}
	return echoReply{}, false
}

// matchQuotedEcho 檢查 ICMP 錯誤訊息引用的原始封包（IPv4 header + 至少 8 bytes 的 ICMP）
// 是否為本 session 送出的 echo request，回傳其序號。路由器有引用到 payload 時一併比對 token。
func matchQuotedEcho(q []byte, m echoMatch) (int, bool) {
	if len(q) < ipv4.HeaderLen || q[0]>>4 != 4 {
		return 0, false
	}
	l := int(q[0]&0x0f) << 2
	if l < ipv4.HeaderLen || len(q) < l+8 || q[9] != icmpProtoNum || !net.IP(q[16:20]).Equal(m.dst) {
		return 0, false
	}
	e := q[l:]
	if e[0] != byte(ipv4.ICMPTypeEcho) || int(binary.BigEndian.Uint16(e[4:6])) != m.id {
		return 0, false
	}
	if p := e[8:]; len(p) >= echoTokenLen && !bytes.Equal(p[:echoTokenLen], m.token) {
		return 0, false
	}
	return int(binary.BigEndian.Uint16(e[6:8])), true
}
