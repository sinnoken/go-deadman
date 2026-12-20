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

// pro-bing v0.9.1 在 macOS 無法設定 DF（回傳 ErrDFNotSupported），但 macOS 的 socket 支援
// IP_DONTFRAG。所以設了 DF 的 IPv4 目標改用這裡自己實作的 session（一般權限的 ICMP datagram
// socket，不需 root）；沒設 DF 或 IPv6 照舊用 pro-bing。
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
	// ipStripHdr 是 macOS 的 IP_STRIPHDR：ICMP datagram socket 讀到的資料不含 IPv4 header
	// （x/net/icmp 也設這個值；x/sys/unix 沒有定義）
	ipStripHdr = 0x17
	// sockBufSize 是 socket 的收送 buffer。macOS 預設只有 8 KB：送出時 payload 超過約 8 KB
	// 會直接 EMSGSIZE（與 DF 無關，會被誤判為需要分段），接收時較大的回覆會被丟掉。
	// 加大後 EMSGSIZE 只會來自 DF（實測 lo0 MTU 16384：payload 16356 成功、16357 EMSGSIZE），
	// 也能容納本機其他 ICMP socket 的回覆（datagram socket 會收到本機所有的 echo reply）。
	sockBufSize = 256 << 10
	// readHeadroom 是讀取 buffer 在 payload 之外多留的空間：ICMP header 8 bytes、
	// 未去掉的 IPv4 header（最多 60），以及需要分段通知引用的原始封包
	readHeadroom = 8 + 60 + 60 + 8
)

// listenICMPv4 開一個一般權限的 ICMPv4 datagram socket（同 x/net/icmp 的 ListenPacket("udp4")），
// 但在包成 net.PacketConn 之前先設好 socket option：x/net/icmp 沒有提供設定 IP_DONTFRAG 的方法。
func listenICMPv4(df bool) (*net.UDPConn, error) {
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, unix.IPPROTO_ICMP)
	if err == nil {
		unix.CloseOnExec(fd) // 與 net 套件相同：持 ForkLock 時設定，避免 fd 洩漏到 exec 的子行程（系統 ping）
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	f := os.NewFile(uintptr(fd), "icmp4-dgram")
	defer func() { _ = f.Close() }() // FilePacketConn 會 dup 一份 fd，原本的這份一律關閉

	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, ipStripHdr, 1); err != nil {
		return nil, os.NewSyscallError("setsockopt IP_STRIPHDR", err)
	}
	if df {
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_DONTFRAG, 1); err != nil {
			return nil, os.NewSyscallError("setsockopt IP_DONTFRAG", err)
		}
	}
	// buffer 是盡力而為：設不成功時大封包可能失敗，但不影響一般大小的探測
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, sockBufSize)
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, sockBufSize)

	c, err := net.FilePacketConn(f)
	if err != nil {
		return nil, err
	}
	uc, ok := c.(*net.UDPConn)
	if !ok {
		_ = c.Close()
		return nil, fmt.Errorf("ICMP datagram socket 不是 *net.UDPConn：%T", c)
	}
	return uc, nil
}

// dfSession 每個 interval 送出一個 echo request，另一個 goroutine 讀回覆。
// 序號由本端產生；結算（成功／逾時／晚到）交給 runNative 的 probeTracker，
// 所以這裡不處理逾時，晚到的回覆照常回報、由 tracker 丟棄。
type dfSession struct {
	conn     *net.UDPConn
	dst      *net.UDPAddr
	match    echoMatch
	base     time.Time // 時間戳的基準；RTT = 收到時的 time.Since(base) − 封包內的時間戳（單調時鐘）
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
	// ID 與 token 都隨機：同一台機器上的多個 session（每個目標一個）與其他 ping 程式
	// 共用同一份 echo reply，靠這兩者分辨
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

// Stop 讓 Run 盡快返回：關閉 socket 會讓阻塞中的讀取立即失敗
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

// Run 送出直到 Stop（回傳 nil）或 socket 無法再讀取（回傳該錯誤，worker 改走系統 ping）。
// Run 返回前會等讀取的 goroutine 結束，所以返回之後不會再呼叫任何 handler；
// Stop 之後到 Run 返回之間也會先檢查 stop 才呼叫（runNative 在這段期間會持續排空事件）。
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

// sendLoop 每個 interval 送出一次，直到 Stop（nil）或讀取結束（nil，由 Run 回傳讀取的錯誤）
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
			// 設了 DF 而封包大於本機（或已從路由器得知）的路徑 MTU：核心直接回 EMSGSIZE，
			// 立即結算為需要分段。其他錯誤（網路中斷、沒有路由等）不回報，由逾時記為丟包，
			// 並繼續送出，網路恢復後就會恢復正常。
			if s.df && errors.Is(err, syscall.EMSGSIZE) {
				s.h.onFragNeeded(seq)
			}
		}
		t.Reset(max(s.interval-time.Since(start), 0))
	}
}

// readLoop 讀取回覆直到 socket 關閉。Stop 造成的錯誤回傳 nil。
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
