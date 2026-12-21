package monitor

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

var testMatch = echoMatch{id: 0xbeef, token: []byte("tok12345"), dst: net.IPv4(192, 0, 2, 7).To4()}

// echoReplyFor turns a request into the matching reply (type 0, checksum recomputed), simulating the target's response
func echoReplyFor(t *testing.T, req []byte) []byte {
	t.Helper()
	m, err := icmp.ParseMessage(icmpProtoNum, req)
	if err != nil {
		t.Fatal(err)
	}
	m.Type = ipv4.ICMPTypeEchoReply
	b, err := m.Marshal(nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ipv4Header(proto byte, src, dst net.IP, ihl int) []byte {
	h := make([]byte, ihl)
	h[0] = 0x40 | byte(ihl/4)
	h[8] = 64
	h[9] = proto
	copy(h[12:16], src.To4())
	copy(h[16:20], dst.To4())
	return h
}

func TestBuildEchoRequest(t *testing.T) {
	for _, size := range []int{MinSize, DefaultSize, 1472} {
		req, err := buildEchoRequest(testMatch, 513, 1500*time.Microsecond, size)
		if err != nil {
			t.Fatal(err)
		}
		if len(req) != 8+size {
			t.Errorf("size %d: packet is %d bytes, want %d", size, len(req), 8+size)
		}
		m, err := icmp.ParseMessage(icmpProtoNum, req)
		if err != nil {
			t.Fatal(err)
		}
		e, ok := m.Body.(*icmp.Echo)
		if m.Type != ipv4.ICMPTypeEcho || !ok || e.ID != 0xbeef || e.Seq != 513 {
			t.Fatalf("type=%v body=%#v", m.Type, m.Body)
		}
		if !bytes.Equal(e.Data[:echoTokenLen], testMatch.token) ||
			binary.BigEndian.Uint64(e.Data[echoTokenLen:]) != uint64(1500*time.Microsecond) {
			t.Errorf("payload header = %x", e.Data[:echoHeaderLen])
		}
		// checksum is correct: the 16-bit one's-complement sum of the whole packet is 0xffff
		var sum uint32
		for i := 0; i+1 < len(req); i += 2 {
			sum += uint32(req[i])<<8 | uint32(req[i+1])
		}
		if len(req)%2 == 1 {
			sum += uint32(req[len(req)-1]) << 8
		}
		for sum>>16 != 0 {
			sum = sum&0xffff + sum>>16
		}
		if sum != 0xffff {
			t.Errorf("size %d: bad checksum (sum %#x)", size, sum)
		}
	}
	// still fits (no panic) when smaller than token + timestamp; in practice Validate rejects < MinSize
	if req, err := buildEchoRequest(testMatch, 0, 0, 4); err != nil || len(req) != 8+echoHeaderLen {
		t.Errorf("tiny size: len=%d err=%v", len(req), err)
	}
}

func TestParseEchoReply(t *testing.T) {
	req, err := buildEchoRequest(testMatch, 42, 7*time.Millisecond, DefaultSize)
	if err != nil {
		t.Fatal(err)
	}
	reply := echoReplyFor(t, req)

	r, ok := parseEchoReply(reply, testMatch.dst, testMatch)
	if !ok || r.seq != 42 || r.stamp != 7*time.Millisecond || r.fragNeeded {
		t.Errorf("own reply: %+v ok=%v", r, ok)
	}
	// an unstripped IPv4 header (older kernels) is accepted too, including one with options
	for _, ihl := range []int{20, 24} {
		withHdr := append(ipv4Header(icmpProtoNum, testMatch.dst, net.IPv4(10, 0, 0, 1), ihl), reply...)
		if r, ok := parseEchoReply(withHdr, testMatch.dst, testMatch); !ok || r.seq != 42 {
			t.Errorf("reply with %d-byte IPv4 header: %+v ok=%v", ihl, r, ok)
		}
	}

	other := testMatch
	other.id = 0x1234
	otherReq, _ := buildEchoRequest(other, 42, 0, DefaultSize)
	otherTok := testMatch
	otherTok.token = []byte("another!")
	otherTokReq, _ := buildEchoRequest(otherTok, 42, 0, DefaultSize)

	reject := map[string]struct {
		b    []byte
		from net.IP
	}{
		"request, not reply":      {req, testMatch.dst},
		"other source":            {reply, net.IPv4(192, 0, 2, 8)},
		"other ID":                {echoReplyFor(t, otherReq), testMatch.dst},
		"other token (same ID)":   {echoReplyFor(t, otherTokReq), testMatch.dst},
		"payload shorter than 16": {mustMarshal(t, ipv4.ICMPTypeEchoReply, 4, &icmp.Echo{ID: 0xbeef, Seq: 1, Data: []byte("tok12345")}), testMatch.dst},
		"garbage":                 {[]byte{0}, testMatch.dst},
		"other ICMP type":         {mustMarshal(t, ipv4.ICMPTypeTimeExceeded, 0, &icmp.TimeExceeded{Data: quoted(req, 20)}), net.IPv4(10, 0, 0, 1)},
		"unreachable, not frag":   {mustMarshal(t, ipv4.ICMPTypeDestinationUnreachable, 1, &icmp.DstUnreach{Data: quoted(req, 20)}), net.IPv4(10, 0, 0, 1)},
	}
	for name, c := range reject {
		if r, ok := parseEchoReply(c.b, c.from, testMatch); ok {
			t.Errorf("%s: accepted as %+v", name, r)
		}
	}
}

func mustMarshal(t *testing.T, typ ipv4.ICMPType, code int, body icmp.MessageBody) []byte {
	t.Helper()
	b, err := (&icmp.Message{Type: typ, Code: code, Body: body}).Marshal(nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// quoted simulates the original packet a router quotes in an ICMP error: IPv4 header + the first n bytes of ICMP
func quoted(req []byte, n int) []byte {
	return append(ipv4Header(icmpProtoNum, net.IPv4(10, 0, 0, 2), testMatch.dst, 20), req[:min(n, len(req))]...)
}

func TestParseFragNeeded(t *testing.T) {
	req, err := buildEchoRequest(testMatch, 9, 0, 1472)
	if err != nil {
		t.Fatal(err)
	}
	router := net.IPv4(10, 0, 0, 1)
	fragNeeded := func(q []byte) []byte {
		return mustMarshal(t, ipv4.ICMPTypeDestinationUnreachable, 4, &icmp.DstUnreach{Data: q})
	}

	// both a quote of only 8 bytes (the RFC 792 minimum) and one that reaches the token must be recognised
	for _, n := range []int{8, 8 + echoTokenLen, 128} {
		r, ok := parseEchoReply(fragNeeded(quoted(req, n)), router, testMatch)
		if !ok || !r.fragNeeded || r.seq != 9 {
			t.Errorf("quote %d bytes: %+v ok=%v", n, r, ok)
		}
	}

	otherDst := append(ipv4Header(icmpProtoNum, router, net.IPv4(192, 0, 2, 99), 20), req[:8]...)
	udp := append(ipv4Header(17, router, testMatch.dst, 20), req[:8]...)
	notEcho := append(ipv4Header(icmpProtoNum, router, testMatch.dst, 20), req[:8]...)
	notEcho[20] = byte(ipv4.ICMPTypeTimestamp)
	otherTok := quoted(req, 8+echoTokenLen)
	copy(otherTok[28:], "another!")
	otherID := quoted(req, 8)
	otherID[24] ^= 0xff
	badIHL := quoted(req, 8)
	badIHL[0] = 0x44
	notV4 := quoted(req, 8)
	notV4[0] = 0x65

	for name, q := range map[string][]byte{
		"other destination":   otherDst,
		"quoted UDP":          udp,
		"quoted non-echo":     notEcho,
		"other token":         otherTok,
		"other ID":            otherID,
		"IHL below 20":        badIHL,
		"not IPv4":            notV4,
		"truncated ICMP part": quoted(req, 4),
		"truncated header":    quoted(req, 0)[:12],
	} {
		if r, ok := parseEchoReply(fragNeeded(q), router, testMatch); ok {
			t.Errorf("%s: accepted as %+v", name, r)
		}
	}
}

func TestStripIPv4Header(t *testing.T) {
	icmpOnly := []byte{0, 0, 0xff, 0xff, 0, 1, 0, 1}
	if got := stripIPv4Header(icmpOnly); !bytes.Equal(got, icmpOnly) {
		t.Errorf("no header: %x", got)
	}
	hdr := ipv4Header(icmpProtoNum, net.IPv4(1, 2, 3, 4), net.IPv4(5, 6, 7, 8), 20)
	if got := stripIPv4Header(append(hdr, icmpOnly...)); !bytes.Equal(got, icmpOnly) {
		t.Errorf("with header: %x", got)
	}
	// if IHL exceeds the data length, return as is and let ParseMessage decide
	long := append([]byte{}, hdr...)
	long[0] = 0x4f
	if got := stripIPv4Header(long); len(got) != len(long) {
		t.Errorf("IHL beyond data: got %d bytes", len(got))
	}
}
