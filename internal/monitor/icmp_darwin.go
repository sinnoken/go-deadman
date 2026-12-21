//go:build darwin

package monitor

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// pro-bing v0.9.1 can't set DF on macOS (it returns ErrDFNotSupported), but macOS sockets support
// IP_DONTFRAG. So IPv4 targets with DF use the session implemented here (an unprivileged ICMP datagram
// socket, no root needed); without DF, or for IPv6, pro-bing is used as before.
func init() {
	newEchoSession = newDarwinSession
}

func newDarwinSession(addr netip.Addr, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
	if !effectiveDF(addr, opts) {
		return newProBingSession(addr, interval, opts, h)
	}
	return newDFSession(addr, interval, opts, true, h)
}

const (
	// ipStripHdr is macOS IP_STRIPHDR: reads from an ICMP datagram socket exclude the IPv4 header
	// (x/net/icmp sets the same value; x/sys/unix doesn't define it)
	ipStripHdr = 0x17
	// sockBufSize is the socket send/receive buffer. The macOS default is only 8 KB: a payload above about 8 KB on send
	// fails with EMSGSIZE (unrelated to DF, and would be misread as needs-fragmentation), and larger replies are dropped on receive.
	// After enlarging it EMSGSIZE can only come from DF (measured with lo0 MTU 16384: payload 16356 succeeds, 16357 gives EMSGSIZE),
	// and it also holds replies for other local ICMP sockets (a datagram socket receives every echo reply on the machine).
	sockBufSize = 256 << 10
	// readHeadroom is extra read-buffer space beyond the payload: 8-byte ICMP header,
	// an unstripped IPv4 header (up to 60), and the original packet quoted by a needs-fragmentation notice
	readHeadroom = 8 + 60 + 60 + 8
)

// listenICMPv4 opens an unprivileged ICMPv4 datagram socket (like x/net/icmp ListenPacket("udp4")),
// but sets socket options before wrapping it in a net.PacketConn: x/net/icmp offers no way to set IP_DONTFRAG.
func listenICMPv4(df bool) (*net.UDPConn, error) {
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, unix.IPPROTO_ICMP)
	if err == nil {
		unix.CloseOnExec(fd) // as in package net: set under ForkLock so the fd doesn't leak into exec'd children (the system ping)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	f := os.NewFile(uintptr(fd), "icmp4-dgram")
	defer func() { _ = f.Close() }() // FilePacketConn dups the fd, so always close the original

	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, ipStripHdr, 1); err != nil {
		return nil, os.NewSyscallError("setsockopt IP_STRIPHDR", err)
	}
	if df {
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_DONTFRAG, 1); err != nil {
			return nil, os.NewSyscallError("setsockopt IP_DONTFRAG", err)
		}
	}
	// buffers are best effort: if they can't be set, large packets may fail but normal-size probes are unaffected
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, sockBufSize)
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, sockBufSize)

	c, err := net.FilePacketConn(f)
	if err != nil {
		return nil, err
	}
	uc, ok := c.(*net.UDPConn)
	if !ok {
		_ = c.Close()
		return nil, fmt.Errorf("ICMP datagram socket is not a *net.UDPConn: %T", c)
	}
	return uc, nil
}

// dfSession sends one echo request per interval, with another goroutine reading replies.
// Sequence numbers are generated locally; settling (success/timeout/late) is left to runNative's probeTracker,
// so no timeout handling here, and late replies are reported as usual and dropped by the tracker.
type dfSession struct {
	conn     *net.UDPConn
	dst      *net.UDPAddr
	match    echoMatch
	base     time.Time // timestamp base; RTT = time.Since(base) at receipt minus the timestamp in the packet (monotonic clock)
	interval time.Duration
	size     int
	df       bool
	h        echoHandlers
	stop     chan struct{}
	once     sync.Once
}

func newDFSession(addr netip.Addr, interval time.Duration, opts ProbeOptions, df bool, h echoHandlers) (*dfSession, error) {
	if !isIPv4(addr) {
		return nil, fmt.Errorf("not an IPv4 address: %v", addr)
	}
	v4 := net.IP(addr.Unmap().AsSlice()) // 4-byte form, as echoMatch.dst expects
	// Both ID and token are random: sessions on one machine (one per target) and other ping programs
	// share the same echo replies, and these two tell them apart
	var rnd [2 + echoTokenLen]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	conn, err := listenICMPv4(df)
	if err != nil {
		return nil, err
	}
	return &dfSession{
		conn: conn,
		dst:  &net.UDPAddr{IP: v4},
		match: echoMatch{
			id:    int(binary.BigEndian.Uint16(rnd[:2])),
			token: rnd[2:],
			dst:   v4,
		},
		base:     time.Now(),
		interval: interval,
		size:     opts.Size,
		df:       df,
		h:        h,
		stop:     make(chan struct{}),
	}, nil
}

// Stop makes Run return promptly: closing the socket fails a blocked read at once.
func (s *dfSession) Stop() {
	s.once.Do(func() {
		close(s.stop)
		_ = s.conn.Close()
	})
}

func (s *dfSession) stopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// Run sends until Stop (returns nil) or the socket can't be read (returns that error; the worker switches to the system ping).
// Run waits for the reader goroutine before returning, so no handler is called afterwards;
// between Stop and Run's return it also checks stop before calling (runNative keeps draining events meanwhile).
func (s *dfSession) Run() error {
	readDone := make(chan struct{})
	var readErr error
	go func() {
		defer close(readDone)
		readErr = s.readLoop()
	}()

	err := s.sendLoop(readDone)
	s.Stop()
	<-readDone
	return errors.Join(err, readErr)
}

// sendLoop sends once per interval until Stop (nil) or the reader ends (nil; Run returns the read error)
func (s *dfSession) sendLoop(readDone <-chan struct{}) error {
	t := time.NewTimer(0)
	defer t.Stop()
	for seq := 0; ; seq = (seq + 1) & 0xffff {
		select {
		case <-s.stop:
			return nil
		case <-readDone:
			return nil
		case <-t.C:
		}
		start := time.Now()
		pkt, err := buildEchoRequest(s.match, seq, time.Since(s.base), s.size)
		if err != nil {
			return err
		}
		s.h.onSend(seq)
		if _, err := s.conn.WriteTo(pkt, s.dst); err != nil && !s.stopped() {
			// DF set and the packet exceeds the local (or router-reported) path MTU: the kernel returns EMSGSIZE directly,
			// settle at once as needs-fragmentation. Other errors (network down, no route, ...) aren't reported; the timeout records loss
			// and sending continues, so it recovers when the network does.
			if s.df && errors.Is(err, syscall.EMSGSIZE) {
				s.h.onFragNeeded(seq)
			}
		}
		t.Reset(max(s.interval-time.Since(start), 0))
	}
}

// readLoop reads replies until the socket closes. An error caused by Stop returns nil.
func (s *dfSession) readLoop() error {
	buf := make([]byte, s.size+readHeadroom)
	for {
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if s.stopped() {
				return nil
			}
			return err
		}
		now := time.Since(s.base)
		r, ok := parseEchoReply(buf[:n], addr.IP, s.match)
		if !ok || s.stopped() {
			continue
		}
		if r.fragNeeded {
			s.h.onFragNeeded(r.seq)
		} else if rtt := now - r.stamp; rtt >= 0 {
			s.h.onRecv(r.seq, rtt)
		}
	}
}
