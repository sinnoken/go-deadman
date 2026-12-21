package monitor

import (
	"bytes"
	"encoding/binary"
	"net"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// Helpers to build and parse ICMPv4 echo by hand (currently used only by the macOS DF session; see icmp_darwin.go).
// No build tag, so the packet format and matching rules are tested in CI on every OS.
//
// Payload format: the first 8 bytes are the session's random token, then 8 bytes of monotonic time since the session started
// (nanoseconds, big-endian), the rest zero. An unprivileged macOS ICMP datagram socket receives every echo reply on the machine
// (other targets and other programs included), so besides the ID, the token and source address must match.

const (
	echoTokenLen  = 8
	echoHeaderLen = echoTokenLen + 8 // token + timestamp; always fits in MinSize (24)
	icmpProtoNum  = 1                // protocol field of the IPv4 header and the ICMP protocol number icmp.ParseMessage uses
)

// echoMatch is the information needed to recognise packets this session sent.
type echoMatch struct {
	id    int    // ICMP identifier (16 bits)
	token []byte // echoTokenLen bytes
	dst   net.IP // target IPv4 (4 bytes)
}

// echoReply is parseEchoReply's result: a normal reply carries the send timestamp; needs-fragmentation (ICMP type 3 code 4)
// carries only the sequence number.
type echoReply struct {
	seq        int
	stamp      time.Duration
	fragNeeded bool
}

// buildEchoRequest builds an ICMPv4 echo request with a payload of size bytes (checksum included).
func buildEchoRequest(m echoMatch, seq int, stamp time.Duration, size int) ([]byte, error) {
	data := make([]byte, max(size, echoHeaderLen))
	copy(data, m.token)
	binary.BigEndian.PutUint64(data[echoTokenLen:], uint64(stamp)) // #nosec G115 -- monotonic time difference, non-negative
	msg := icmp.Message{
		Type: ipv4.ICMPTypeEcho,
		Body: &icmp.Echo{ID: m.id, Seq: seq, Data: data},
	}
	return msg.Marshal(nil)
}

// stripIPv4Header removes a leading IPv4 header if present. With IP_STRIPHDR, a macOS ICMP datagram socket delivers none,
// but older kernels still include it (golang/go#47369); like pro-bing, accept both.
// No ICMP type has 4 in the high nibble of the first byte (echo reply is 0, destination unreachable is 3).
func stripIPv4Header(b []byte) []byte {
	if len(b) < ipv4.HeaderLen || b[0]>>4 != 4 {
		return b
	}
	if l := int(b[0]&0x0f) << 2; l >= ipv4.HeaderLen && l <= len(b) {
		return b[l:]
	}
	return b
}

// parseEchoReply decides whether a received packet is this session's echo reply or a needs-fragmentation notice.
// from is the sender: an echo reply must come from the target; a needs-fragmentation notice comes from a router on the path,
// so it is matched by the embedded original packet (destination, ID, and the token if included).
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
		stamp := time.Duration(binary.BigEndian.Uint64(body.Data[echoTokenLen:echoHeaderLen])) // #nosec G115 -- written by this session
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

// matchQuotedEcho checks whether the original packet quoted by an ICMP error (IPv4 header + at least 8 bytes of ICMP)
// is an echo request sent by this session and returns its sequence number. If the router quoted the payload, the token is checked too.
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
