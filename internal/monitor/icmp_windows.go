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

// Windows 的 raw ICMP socket 需要系統管理員權限；iphlpapi 的 IcmpSendEcho 則不需要，
// 因此 IPv4 目標一律改用它，一般使用者也能走 native。IPv6 仍用 pro-bing（需管理員），
// 失敗時照常退回系統 ping。
func init() {
	newEchoSession = newWindowsSession
	_, _, _ = procQueryPerfFrequency.Call(uintptr(unsafe.Pointer(&qpcFrequency))) // #nosec G103 -- Win32 API 以指標回傳結果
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

// qpcNow 讀取 QueryPerformanceCounter。Windows 上 time.Now 的單調時鐘解析度較粗，
// loopback 與區網的 RTT 會被量成 0，所以 RTT 改用 QPC 計時（解析度遠小於 1µs）。
func qpcNow() int64 {
	var c int64
	_, _, _ = procQueryPerfCounter.Call(uintptr(unsafe.Pointer(&c))) // #nosec G103 -- Win32 API 以指標回傳結果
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
	ipSuccess       = 0     // ICMP_ECHO_REPLY.Status 的 IP_SUCCESS
	ipPacketTooBig  = 11009 // IP_PACKET_TOO_BIG：設了 DF 而封包需要分段
	ipFlagDF        = 0x2   // IP_OPTION_INFORMATION.Flags 的 IP_FLAG_DF
	icmpDefaultTTL  = 128   // Windows 預設 TTL；傳入 RequestOptions 時必須自行指定
	icmpReplyHeader = 64    // ICMP_ECHO_REPLY 在 64 位元下 40 bytes（32 位元 28），取寬鬆的上限
	// 回覆 buffer 除了 ICMP_ECHO_REPLY 與 payload，還需要 8 bytes 放 ICMP 錯誤訊息，
	// 以及 IO_STATUS_BLOCK 的空間（文件要求），一併保留
	icmpReplyHeadroom = 8 + 32
)

// icmpReplySize 回傳 payload 為 size bytes 時需要的回覆 buffer 大小
func icmpReplySize(size int) int {
	return icmpReplyHeader + size + icmpReplyHeadroom
}

// ipOptionInformation 對應 Win32 的 IP_OPTION_INFORMATION（64 位元下 16 bytes，
// Go 的欄位對齊與 C 相同）
type ipOptionInformation struct {
	TTL         uint8
	Tos         uint8
	Flags       uint8
	OptionsSize uint8
	OptionsData *byte
}

// echoOptions 依設定產生 RequestOptions；沒設 DF 時回傳 nil，沿用系統預設
func echoOptions(df bool) *ipOptionInformation {
	if !df {
		return nil
	}
	return &ipOptionInformation{TTL: icmpDefaultTTL, Flags: ipFlagDF}
}

// echoStatus 依 IcmpSendEcho 的回傳值、回覆 buffer 與 GetLastError 判斷結果。
// 封包過大時，有的情況是回傳 1 筆 Status 為 IP_PACKET_TOO_BIG 的回覆（路由器回報），
// 有的情況是回傳 0 並以 GetLastError 回報同一個代碼（本機 MTU），兩者都算需要分段。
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
		dst:      binary.LittleEndian.Uint32(v4[:]), // IPAddr 為網路位元組順序，記憶體排列即 a.b.c.d
		interval: interval,
		timeout:  opts.timeoutFor(interval),
		size:     opts.Size,
		df:       opts.DF,
		h:        h,
		stop:     make(chan struct{}),
	}, nil
}

// icmpSession 每個 interval 同步呼叫一次 IcmpSendEcho；序號由本端產生，
// 結算（成功／逾時／晚到）仍交給 runNative 的 probeTracker。
type icmpSession struct {
	handle   uintptr
	dst      uint32
	interval time.Duration
	timeout  time.Duration
	size     int  // payload 位元組數
	df       bool // 不可分段
	h        echoHandlers
	stop     chan struct{}
	once     sync.Once
}

func (s *icmpSession) Stop() {
	s.once.Do(func() { close(s.stop) })
}

// Run 每個 interval 送出一次。IcmpSendEcho 會阻塞到收到回覆或逾時（最長 probeTimeout，
// 即 opts.timeoutFor(interval)：預設 clamp(interval, 1s, 5s)，明確設定時最長 60 秒），無法從外部中斷；為了讓 Stop 立即生效（main 結束時只等 2 秒，
// interval >= 2s 時逾時就會超過），每次呼叫放在獨立的 goroutine，Run 只等待它或 Stop。
// Stop 時若仍有呼叫在途，Run 直接返回，由該 goroutine 在呼叫結束後關閉 handle，
// 結果也直接丟棄（不再呼叫 handler）。同一時間最多只有一個在途呼叫，逾時語意不變。
func (s *icmpSession) Run() error {
	payload := make([]byte, s.size)
	reply := make([]byte, icmpReplySize(s.size))
	reqOpts := echoOptions(s.df)
	timeoutMs := uintptr(min(s.timeout.Milliseconds(), 60_000)) // #nosec G115 -- 已限制在 60 秒內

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
			go func() { // 呼叫還在使用 handle 與 buffer，等它結束才能關閉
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
		case resultLoss: // 不回報，由 probeTracker 逾時結算
		}

		if wait := s.interval - time.Since(start); wait > 0 && !s.sleep(wait) {
			s.closeHandle()
			return nil
		}
	}
}

// echo 同步送出一次 echo request，回傳結果與以 QPC 實測的 RTT。
// reqOpts 為 nil 時不傳 RequestOptions（系統預設，可分段）。
func (s *icmpSession) echo(payload, reply []byte, reqOpts *ipOptionInformation, timeoutMs uintptr) (probeResult, time.Duration) {
	qpcStart := qpcNow()
	n, _, callErr := procIcmpSendEcho.Call(
		s.handle,
		uintptr(s.dst),
		uintptr(unsafe.Pointer(&payload[0])), // #nosec G103 -- 固定大小 buffer，呼叫期間存活
		uintptr(len(payload)),
		uintptr(unsafe.Pointer(reqOpts)),   // #nosec G103 -- RequestOptions，nil 表示預設；呼叫期間存活
		uintptr(unsafe.Pointer(&reply[0])), // #nosec G103 -- 固定大小 buffer，呼叫期間存活
		uintptr(len(reply)),
		timeoutMs,
	)
	// 以 QPC 實測 RTT：API 的 RoundTripTime 只有毫秒精度，區網會全變成 0 或 1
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
