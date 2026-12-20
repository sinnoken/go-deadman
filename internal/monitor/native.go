// Native ICMP path: echo sessions, probe tracking and runNative.

package monitor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"runtime"
	"syscall"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// ---------------------------------------------------------
// Native：持續發送的 ICMP session，以序號結算每個探測
// ---------------------------------------------------------

// echoSession 是 native ICMP 實作的抽象，讓 worker 主迴圈可以用假物件測試。
// Run 會持續發送直到 Stop 或發生錯誤；每次送出與收到回覆都要呼叫對應的 handler。
type echoSession interface {
	Run() error
	Stop()
}

// echoHandlers 是 session 回報事件的 callback；同一個序號先 onSend，
// 之後至多一次 onRecv 或 onFragNeeded（逾時未回報即為丟包）
type echoHandlers struct {
	onSend       func(seq int)
	onRecv       func(seq int, rtt time.Duration)
	onFragNeeded func(seq int) // 設了 DF 而封包需要分段（本機 MTU 或路由器回報）
}

// newEchoSession 可於測試替換。Windows（icmp_windows.go）與 macOS（icmp_darwin.go）
// 會在 init 換成各自的實作，必要時再轉回 pro-bing。
var newEchoSession = newProBingSession

// proBingDF 表示 pro-bing 能否設定 DF：v0.9.1 只在 Linux 實作，其他系統的 Run 會回傳
// ErrDFNotSupported。Windows 與 macOS 的 IPv4 DF 不經 pro-bing（各自的 session 自己設定），
// 所以實際會走到 errDFUnsupported 的只剩其他系統（例如 FreeBSD）。可於測試替換。
var proBingDF = runtime.GOOS == "linux"

// errDFUnsupported 表示 native 路徑無法設定 DF；worker 會改用支援 DF 的系統 ping，
// 而不是默默送出可被分段的封包
var errDFUnsupported = errors.New("此平台的 native 路徑無法設定 DF，改用系統 ping")

func newProBingSession(addr netip.Addr, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
	df := effectiveDF(addr, opts)
	if df && !proBingDF {
		return nil, errDFUnsupported
	}
	p, err := probing.NewPinger(addr.String())
	if err != nil {
		return nil, err
	}
	p.Count = -1
	p.Interval = interval
	p.Size = opts.Size
	p.SetDoNotFragment(df)
	p.RecordRtts = false // 無窮發送時避免 RTT 陣列無限增長
	p.SetPrivileged(runtime.GOOS == "windows")
	p.SetLogger(probing.NoopLogger{}) // 預設 logger 寫 stderr，會弄亂 TUI 畫面
	p.OnSend = func(pkt *probing.Packet) { h.onSend(pkt.Seq) }
	p.OnRecv = func(pkt *probing.Packet) { h.onRecv(pkt.Seq, pkt.Rtt) }
	// 送出失敗也算一次探測：先記為已送出，之後由逾時結算為丟包；
	// 設了 DF 而核心回報 EMSGSIZE（封包大於本機或已知的路徑 MTU）則立即結算為需要分段。
	// pro-bing v0.9.1 送出失敗時不遞增序號，下一輪以同一序號重送，由 probeTracker.sent 處理（issue #17）。
	// 第一個封包就失敗時 pro-bing 的 Run 會直接結束，worker 改走系統 ping（同樣支援 DF），稍後再重試 native。
	p.OnSendError = func(pkt *probing.Packet, err error) {
		h.onSend(pkt.Seq)
		if df && errors.Is(err, syscall.EMSGSIZE) {
			h.onFragNeeded(pkt.Seq)
		}
	}
	return p, nil
}

// probeTracker 以序號追蹤在途探測，確保每個序號最多結算一次：
// 先回覆的記成功，逾時的記丟包，逾時後才到的回覆直接丟棄。
// 以 map 為 key，序號在 65535 繞回時也不受影響。
//
// pro-bing v0.9.1 送出失敗時（呼叫 OnSendError）不遞增序號，下一輪以同一個序號重送（issue #17）。
// 若只是覆蓋送出時間，網路斷線期間該序號每一輪都被重新計時、永遠不會逾時，畫面停在最後一次的 RTT，
// 也不會記任何丟包。所以同一序號再次送出時，前一次若仍在途就立即記為丟包並重新計時。
// 與前一次相隔不到 resendGap 的重複（ENOBUFS 時 pro-bing 在同一輪內立即重試，或先失敗後成功）
// 仍是同一次探測，保留原本的送出時間。
type probeTracker struct {
	pending   map[int]time.Time
	resendGap time.Duration
}

// newProbeTracker 建立追蹤器；resendGap 通常是間隔的一半
func newProbeTracker(resendGap time.Duration) *probeTracker {
	return &probeTracker{pending: make(map[int]time.Time), resendGap: resendGap}
}

// sent 記錄序號 seq 於 at 送出；回傳 true 表示同一序號的前一次探測仍在途，應記為一次丟包
func (t *probeTracker) sent(seq int, at time.Time) bool {
	prev, ok := t.pending[seq]
	if ok && at.Sub(prev) < t.resendGap {
		return false // 同一次探測的重試，保留原本的送出時間
	}
	t.pending[seq] = at
	return ok
}

// recv 回傳該序號是否仍在途中（true 表示應結算，成功或需要分段皆同）
func (t *probeTracker) recv(seq int) bool {
	if _, ok := t.pending[seq]; !ok {
		return false
	}
	delete(t.pending, seq)
	return true
}

// expire 移除已逾時的在途探測，回傳應記為丟包的數量
func (t *probeTracker) expire(now time.Time, timeout time.Duration) int {
	n := 0
	for seq, at := range t.pending {
		if now.Sub(at) >= timeout {
			delete(t.pending, seq)
			n++
		}
	}
	return n
}

type eventKind int

const (
	evSend eventKind = iota
	evRecv
	evFrag
)

type probeEvent struct {
	seq  int
	kind eventKind
	rtt  float64
	at   time.Time // evSend 的送出時間：在 callback 中取得，不受事件在 channel 中排隊的影響
}

// nativeExit 是 runNative 結束的原因
type nativeExit int

const (
	nativeCanceled    nativeExit = iota // ctx 取消
	nativeChanged                       // 探測設定變更，應以新設定重新開始
	nativeUnavailable                   // native 長期無法使用（建不了 session、開不了 socket），改用 fallback、不重試
	nativeFailed                        // native 暫時失敗（例如第一個封包送不出去），改用 fallback、稍後重試
)

// permanentNativeError 判斷 Run 的錯誤是否代表 native 長期無法使用：開不了 ICMP socket
// （例如 Linux 不在 ping_group_range、Windows 的 IPv6 沒有系統管理員權限）。x/net/icmp 的 datagram
// socket 失敗是 socket 的 *os.SyscallError，raw socket 失敗是 listen 的 *net.OpError。
// 其餘錯誤（例如網路還沒好時第一個封包就送不出去）都當成暫時的，稍後重試。
func permanentNativeError(err error) bool {
	var se *os.SyscallError
	if errors.As(err, &se) && se.Syscall == "socket" {
		return true
	}
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "listen"
}

// runNative 以目前的探測設定與間隔跑一個 session，直到 ctx 取消、設定或間隔變更、或 session
// 無法使用。
//
// 變更時停止 session：Stop 到 Run 回傳之間才到的回覆照常結算，其餘仍在途的探測直接丟棄，
// 不算已送出也不算丟包。session 停了就收不到它們的回覆，記成丟包會憑空製造丟包；
// 而 SNT 只計已結算的探測，丟棄不會讓統計失真，只是少了變更當下的幾筆樣本。
//   - SetProbe：統計已重設、epoch 已遞增，舊 session 的結果即使被結算也會因 epoch 不符被 record 丟棄。
//   - SetInterval：epoch 不變、統計不重設，變更前已結算的結果全數保留，新 session 的結果接續累計。
func (w worker) runNative(ctx context.Context, addr netip.Addr) nativeExit {
	d := w.d
	// opts, interval and epoch come from one snapshot (see probeSnapshot)
	cur := w.probe.snapshot()
	opts, epoch, interval := cur.opts, cur.gen, cur.interval
	if cur.changed() {
		return nativeChanged
	}

	// 送出與回覆走同一個 channel，保證 sent 一定先於對應的 recv 被處理
	events := make(chan probeEvent, 100)
	sess, err := newEchoSession(addr, interval, opts, echoHandlers{
		onSend: func(seq int) { events <- probeEvent{seq: seq, kind: evSend, at: time.Now()} },
		onRecv: func(seq int, rtt time.Duration) {
			events <- probeEvent{seq: seq, kind: evRecv, rtt: float64(rtt) / float64(time.Millisecond)}
		},
		onFragNeeded: func(seq int) { events <- probeEvent{seq: seq, kind: evFrag} },
	})
	if err != nil {
		return nativeUnavailable
	}

	// Run 結束（不論 error 為何）只代表 session 停了；是我們停的或 native 不可用，由呼叫端判斷。
	// runErr 在 close(runDone) 之前寫入，收到 runDone 之後才讀取
	var runErr error
	runDone := make(chan struct{})
	go func() {
		runErr = sess.Run()
		close(runDone)
	}()
	tracker := newProbeTracker(interval / 2)
	handle := func(ev probeEvent) {
		switch ev.kind {
		case evSend:
			if tracker.sent(ev.seq, ev.at) {
				d.record(epoch, resultLoss, 0, true) // 同一序號重送（前一次送出失敗）
			}
		case evRecv:
			if tracker.recv(ev.seq) {
				d.record(epoch, resultOK, ev.rtt, true)
			}
		case evFrag:
			if tracker.recv(ev.seq) {
				d.record(epoch, resultFragNeeded, 0, true)
			}
		}
	}
	// stop 停止 session，並持續排空 events，避免 Run 卡在 handler 上。排空期間到的回覆照常結算
	// （epoch 已變更時 record 會丟棄），Run 回傳後仍在途的探測直接丟棄，不記為丟包。
	stop := func() {
		sess.Stop()
		for {
			select {
			case <-runDone:
				// Run 已回傳，不會再有新事件；select 可能先選到 runDone，緩衝中剩下的也要結算
				for {
					select {
					case ev := <-events:
						handle(ev)
					default:
						return
					}
				}
			case ev := <-events:
				handle(ev)
			}
		}
	}

	timeout := opts.timeoutFor(interval)
	// 間隔或逾時異常（非正值）時仍要有合法的檢查週期，NewTicker 收到 0 會 panic
	ticker := time.NewTicker(max(min(interval, timeout)/2, time.Millisecond))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			stop()
			return nativeCanceled

		case <-cur.genCtx.Done():
			stop()
			return nativeChanged

		case <-cur.intervalChanged:
			stop()
			return nativeChanged

		case <-runDone:
			// 無窮模式下 Run 自行結束即代表 native 目前無法使用
			if permanentNativeError(runErr) {
				return nativeUnavailable
			}
			return nativeFailed

		case ev := <-events:
			handle(ev)

		case now := <-ticker.C:
			for n := tracker.expire(now, timeout); n > 0; n-- {
				d.record(epoch, resultLoss, 0, true)
			}
		}
	}
}

// isIPv4 reports whether addr is IPv4, including IPv4-mapped IPv6.
func isIPv4(addr netip.Addr) bool {
	return addr.Unmap().Is4()
}

// effectiveDF 回傳實際要設定的 DF：只對 IPv4 有意義。IPv6 的路由器本來就不分段，
// 且 macOS 的 -D、Windows 的 -f 都只支援 IPv4，所以 IPv6 一律忽略 DF。
func effectiveDF(addr netip.Addr, o ProbeOptions) bool {
	return o.DF && isIPv4(addr)
}
