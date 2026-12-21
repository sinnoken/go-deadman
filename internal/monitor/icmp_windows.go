//go:build windows

package monitor

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A Windows raw ICMP socket needs administrator rights; iphlpapi IcmpSendEcho does not,
// so IPv4 targets always use it and unprivileged users get native too. IPv6 still uses pro-bing (needs admin),
// and failures fall back to the system ping as usual.
func init() {
	newEchoSession = newWindowsSession
	_, _, _ = procQueryPerfFrequency.Call(uintptr(unsafe.Pointer(&qpcFrequency))) // #nosec G103 -- the Win32 API returns its result through a pointer
}

var (
	iphlpapi            = windows.NewLazySystemDLL("iphlpapi.dll")
	procIcmpCreateFile  = iphlpapi.NewProc("IcmpCreateFile")
	procIcmpCloseHandle = iphlpapi.NewProc("IcmpCloseHandle")
	procIcmpSendEcho    = iphlpapi.NewProc("IcmpSendEcho")

	kernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procQueryPerfCounter   = kernel32.NewProc("QueryPerformanceCounter")
	procQueryPerfFrequency = kernel32.NewProc("QueryPerformanceFrequency")
	qpcFrequency           int64
)

// qpcNow reads QueryPerformanceCounter. The monotonic clock behind time.Now is coarse on Windows,
// so loopback and LAN RTTs would measure 0; RTT is timed with QPC instead (resolution far below 1us).
func qpcNow() int64 {
	var c int64
	_, _, _ = procQueryPerfCounter.Call(uintptr(unsafe.Pointer(&c))) // #nosec G103 -- the Win32 API returns its result through a pointer
	return c
}

func qpcSince(start int64) time.Duration {
	if qpcFrequency <= 0 {
		return 0
	}
	ticks := qpcNow() - start
	return time.Duration(ticks/qpcFrequency*int64(time.Second) + ticks%qpcFrequency*int64(time.Second)/qpcFrequency)
}

const (
	ipSuccess       = 0     // IP_SUCCESS, ICMP_ECHO_REPLY.Status
	ipPacketTooBig  = 11009 // IP_PACKET_TOO_BIG: DF set and the packet needs fragmentation
	ipFlagDF        = 0x2   // IP_FLAG_DF in IP_OPTION_INFORMATION.Flags
	icmpDefaultTTL  = 128   // Windows default TTL; must be given explicitly when passing RequestOptions
	icmpReplyHeader = 64    // ICMP_ECHO_REPLY is 40 bytes on 64-bit (28 on 32-bit); use a generous upper bound
	// Besides ICMP_ECHO_REPLY and the payload, the reply buffer needs 8 bytes for an ICMP error message
	// and space for an IO_STATUS_BLOCK (per the docs); reserve both
	icmpReplyHeadroom = 8 + 32
)

// icmpReplySize returns the reply buffer size needed for a payload of size bytes.
func icmpReplySize(size int) int {
	return icmpReplyHeader + size + icmpReplyHeadroom
}

// ipOptionInformation maps Win32 IP_OPTION_INFORMATION (16 bytes on 64-bit;
// Go's field alignment matches C).
type ipOptionInformation struct {
	TTL         uint8
	Tos         uint8
	Flags       uint8
	OptionsSize uint8
	OptionsData *byte
}

// echoOptions builds RequestOptions from the config; with no DF it returns nil, keeping the system default.
func echoOptions(df bool) *ipOptionInformation {
	if !df {
		return nil
	}
	return &ipOptionInformation{TTL: icmpDefaultTTL, Flags: ipFlagDF}
}

// echoStatus decides the result from IcmpSendEcho's return value, the reply buffer and GetLastError.
// For an oversized packet, sometimes one reply with Status IP_PACKET_TOO_BIG is returned (router report),
// and sometimes 0 with the same code from GetLastError (local MTU); both mean needs-fragmentation.
func echoStatus(n uintptr, reply []byte, callErr error) probeResult {
	if n > 0 {
		switch binary.LittleEndian.Uint32(reply[4:8]) {
		case ipSuccess:
			return resultOK
		case ipPacketTooBig:
			return resultFragNeeded
		}
		return resultLoss
	}
	var errno syscall.Errno
	if errors.As(callErr, &errno) && errno == ipPacketTooBig {
		return resultFragNeeded
	}
	return resultLoss
}

func newWindowsSession(addr netip.Addr, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
	if !isIPv4(addr) {
		return newProBingSession(addr, interval, opts, h)
	}
	if err := procIcmpSendEcho.Find(); err != nil {
		return newProBingSession(addr, interval, opts, h)
	}
	v4 := addr.Unmap().As4()
	handle, _, callErr := procIcmpCreateFile.Call()
	if windows.Handle(handle) == windows.InvalidHandle {
		return nil, errors.Join(errors.New("IcmpCreateFile failed"), callErr)
	}
	return &icmpSession{
		handle:   handle,
		dst:      binary.LittleEndian.Uint32(v4[:]), // IPAddr is in network byte order, so its memory layout is a.b.c.d
		interval: interval,
		timeout:  opts.timeoutFor(interval),
		size:     opts.Size,
		df:       opts.DF,
		h:        h,
		stop:     make(chan struct{}),
	}, nil
}

// icmpSession calls IcmpSendEcho synchronously once per interval; sequence numbers are generated locally,
// and settling (success/timeout/late) is still left to runNative's probeTracker.
type icmpSession struct {
	handle   uintptr
	dst      uint32
	interval time.Duration
	timeout  time.Duration
	size     int  // payload bytes
	df       bool // don't fragment
	h        echoHandlers
	stop     chan struct{}
	once     sync.Once
}

func (s *icmpSession) Stop() {
	s.once.Do(func() { close(s.stop) })
}

// Run sends once per interval. IcmpSendEcho blocks until a reply or the timeout (at most probeTimeout, i.e. opts.timeoutFor(interval):
// clamp(interval, 1s, 5s) by default, up to 60s when set explicitly) and can't be interrupted from outside. To make Stop take effect at once (main waits only 2s on exit,
// which an interval >= 2s would exceed), each call runs in its own goroutine and Run waits only for it or Stop.
// If a call is still in flight at Stop, Run returns immediately; that goroutine closes the handle after the call ends
// and its result is dropped (handlers aren't called again). At most one call is in flight at a time, so timeout semantics are unchanged.
func (s *icmpSession) Run() error {
	payload := make([]byte, s.size)
	reply := make([]byte, icmpReplySize(s.size))
	reqOpts := echoOptions(s.df)
	timeoutMs := uintptr(min(s.timeout.Milliseconds(), 60_000)) // #nosec G115 -- capped at 60 seconds

	for seq := 0; ; seq = (seq + 1) & 0xffff {
		select {
		case <-s.stop:
			s.closeHandle()
			return nil
		default:
		}

		start := time.Now()
		s.h.onSend(seq)
		done := make(chan struct{})
		var res probeResult
		var rtt time.Duration
		go func() {
			defer close(done)
			res, rtt = s.echo(payload, reply, reqOpts, timeoutMs)
		}()
		select {
		case <-s.stop:
			go func() { // the call is still using the handle and buffer; close only after it ends
				<-done
				s.closeHandle()
			}()
			return nil
		case <-done:
		}
		switch res {
		case resultOK:
			s.h.onRecv(seq, rtt)
		case resultFragNeeded:
			s.h.onFragNeeded(seq)
		case resultLoss: // not reported; probeTracker settles it on timeout
		}

		if wait := s.interval - time.Since(start); wait > 0 && !s.sleep(wait) {
			s.closeHandle()
			return nil
		}
	}
}

// echo sends one echo request synchronously and returns the result and the RTT measured with QPC.
// With a nil reqOpts no RequestOptions is passed (system default, fragmentable).
func (s *icmpSession) echo(payload, reply []byte, reqOpts *ipOptionInformation, timeoutMs uintptr) (probeResult, time.Duration) {
	qpcStart := qpcNow()
	n, _, callErr := procIcmpSendEcho.Call(
		s.handle,
		uintptr(s.dst),
		uintptr(unsafe.Pointer(&payload[0])), // #nosec G103 -- fixed-size buffer, alive for the call
		uintptr(len(payload)),
		uintptr(unsafe.Pointer(reqOpts)),   // #nosec G103 -- RequestOptions, nil means default; alive for the call
		uintptr(unsafe.Pointer(&reply[0])), // #nosec G103 -- fixed-size buffer, alive for the call
		uintptr(len(reply)),
		timeoutMs,
	)
	// Measure RTT with QPC: the API's RoundTripTime has millisecond precision, so a LAN would read all 0 or 1
	rtt := qpcSince(qpcStart)
	return echoStatus(n, reply, callErr), rtt
}

func (s *icmpSession) closeHandle() {
	_, _, _ = procIcmpCloseHandle.Call(s.handle)
}

func (s *icmpSession) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.stop:
		return false
	case <-t.C:
		return true
	}
}
