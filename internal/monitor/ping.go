package monitor

import (
	"bytes"
	"context"
	"errors"
	"math"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// probeTimeout 是未明確設定 timeout 時的單次探測逾時：clamp(interval, 1s, 5s)，native 與 fallback 共用
func probeTimeout(interval time.Duration) time.Duration {
	return min(max(interval, time.Second), 5*time.Second)
}

// sleepCtx 等待 d；ctx 先被取消時回傳 false
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// randOffset 讓各目標的發送時間錯開
func randOffset(interval time.Duration) time.Duration {
	// #nosec G404 -- 只用於錯開時間，不涉及安全
	return time.Duration(rand.Float64() * float64(interval))
}

// staggerDelay 回傳 [0, bound) 的錯開延遲；可於測試替換（會在多個 worker goroutine 中同時呼叫）
var staggerDelay = randOffset

// staggerBound 是錯開的上限：min(間隔, 1s)。錯開 interval 全長的話，5 分鐘間隔下要等到 5 分鐘才有結果
func staggerBound(interval time.Duration) time.Duration {
	return min(interval, time.Second)
}

// staggerWait 在（重新）建立探測 session 之前等待一段隨機延遲（上限 staggerBound(目前的間隔)），
// 讓各目標不會在同一刻送出：起始時、以及設定變更（SetInterval、SetProbe）後所有 worker 同時重建時，
// 否則每個新 session 都立即送出第一個探測，一次湧出的封包可能被限制 ICMP 速率的路由器丟掉，顯示成假的丟包。
//
// 等待中設定再次變更時，以最新的間隔重新抽一次延遲；所以按住 i／p 連續變更時，不會每按一次就多送一個探測。
// ctx 取消時立即回傳 false。probe 為 nil 時永不變更，間隔為 fallback。
func staggerWait(ctx context.Context, probe *probeState, fallback time.Duration) bool {
	for {
		cur := probe.snapshot(fallback)
		t := time.NewTimer(staggerDelay(staggerBound(cur.interval)))
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-cur.changed:
			t.Stop() // 以最新的設定重新等待
		case <-t.C:
			return true
		}
	}
}

// ---------------------------------------------------------
// DNS 解析：名稱解析失敗時以退避方式持續重試
// ---------------------------------------------------------

// 可於測試替換
var (
	dnsRetryMin = 5 * time.Second
	dnsRetryMax = 60 * time.Second

	lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return net.DefaultResolver.LookupIP(ctx, "ip", host)
	}
	lookupAddr = net.DefaultResolver.LookupAddr
)

// preferIPv4 從解析結果挑第一個 IPv4，沒有才用第一筆。
// IPv6 在 Windows 一般權限下沒有 native 路徑（只能退回系統 ping），且不少網路沒有 IPv6，
// 所以名稱解析的目標優先走 IPv4；要測 IPv6 請在設定中直接寫 IPv6 位址。
func preferIPv4(ips []net.IP) net.IP {
	for _, ip := range ips {
		if ip.To4() != nil {
			return ip
		}
	}
	return ips[0]
}

func nextBackoff(cur time.Duration) time.Duration {
	if cur < dnsRetryMin {
		return dnsRetryMin
	}
	return min(cur*2, dnsRetryMax)
}

// reverseLookupTimeout 是反解補名稱的上限。不少網路對私有網段的 PTR 查詢不回應，
// 系統解析器要等很久才放棄；反解只影響顯示名稱，不值得等那麼久
const reverseLookupTimeout = 2 * time.Second

// dnsRefresh 是名稱解析的目標（host 或只寫 name）重新解析的間隔；可於測試替換。
// 服務類目標靠 DNS 挑最近的節點，CDN／anycast 的紀錄在長時間執行中可能改變（issue #22）。
var dnsRefresh = 5 * time.Minute

// runDevice 是一個目標的 worker：補齊位址或名稱後交給 deviceWorker，直到 ctx 取消。
//   - 只寫 ip：立即開始探測；名稱由 fillNameByPTR 在另一個 goroutine 反解，不延遲第一個探測。
//   - host 或只寫 name：解析成功才開始探測（失敗時以退避重試），之後每 dnsRefresh 重新解析一次，
//     目前位址不在答案中（輪替順序不算）時改探測新的優先位址（preferIPv4），見 followAddress。
func runDevice(ctx context.Context, d *Device, interval time.Duration, jitter float64, probe *probeState) {
	d.mu.RLock()
	name, ip, host := d.Name, d.IP, d.Host
	d.mu.RUnlock()

	if ip != "" {
		d.setResolved(ip) // 位址已知：標記等待第一個回覆（LoadConfig 也已設定，未經它建立的 Device 靠這裡）
		if name == "" {
			// 等反解結束才返回，讓 Config.Start 的 wait 涵蓋它；反解有 ctx 與逾時，最多多等 reverseLookupTimeout
			var wg sync.WaitGroup
			wg.Go(func() { fillNameByPTR(ctx, d, ip) })
			defer wg.Wait()
		}
		deviceWorker(ctx, d, ip, interval, jitter, probe)
		return
	}

	if host == "" {
		host = name // 只寫 name 時，name 本身就是要解析的主機名稱
	}
	ip, ok := resolveUntilOK(ctx, d, host)
	if !ok {
		return
	}
	followAddress(ctx, d, host, ip, func(ctx context.Context, ip string) {
		deviceWorker(ctx, d, ip, interval, jitter, probe)
	})
}

// fillNameByPTR 以反解取得只寫 ip 的目標的顯示名稱；失敗或逾時（reverseLookupTimeout）時用 IP 本身。
// 反解期間名稱為空，畫面顯示 resolving...，探測則已照常進行。
func fillNameByPTR(ctx context.Context, d *Device, ip string) {
	lctx, cancel := context.WithTimeout(ctx, reverseLookupTimeout)
	defer cancel()
	name := ip
	if names, err := lookupAddr(lctx, ip); err == nil && len(names) > 0 {
		name = strings.TrimSuffix(names[0], ".")
	}
	d.setName(name)
}

// resolveUntilOK 解析 host 直到成功，回傳優先的位址；失敗時標記 DNSFail 並以退避重試。
// ctx 取消時回傳 false。
func resolveUntilOK(ctx context.Context, d *Device, host string) (string, bool) {
	var backoff time.Duration
	for {
		if ips, err := lookupIP(ctx, host); err == nil && len(ips) > 0 {
			ip := preferIPv4(ips).String()
			d.setResolved(ip)
			return ip, true
		}
		d.setDNSFail()

		backoff = nextBackoff(backoff)
		if !sleepCtx(ctx, backoff) {
			return "", false
		}
	}
}

// followAddress 以 run 探測 ip，同時每 dnsRefresh 重新解析 host；優先位址改變時，取消 run、
// 更新 ADDRESS，再以 run 探測新位址（deviceWorker 會先錯開再建立 session）。
//
// 換位址時統計不重設、epoch 不變：同一個服務換了節點仍是同一個目標，RTT 的變化本身就是
// 使用者想看到的；舊 session 停止時仍在途的探測依 runNative／fallbackWorker 的規則丟棄或計入。
// 重新解析失敗或沒有結果時繼續探測原本的位址，不標記 DNSFail（位址仍可能有效），下一輪再試。
// run 只在 ctx 取消時返回；ctx 取消後 followAddress 等 run 結束才返回。
func followAddress(ctx context.Context, d *Device, host, ip string, run func(ctx context.Context, ip string)) {
	for {
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			run(rctx, ip)
		}()
		next := waitAddressChange(ctx, host, ip)
		cancel()
		<-done
		if next == "" {
			return
		}
		ip = next
		d.setResolved(ip)
	}
}

// waitAddressChange 每 dnsRefresh 重新解析 host，直到目前的 ip 不在答案中時回傳新的優先位址
// （解析器會輪替多筆 A 記錄，只是順序變動不算位址改變）；
// ctx 取消時回傳空字串
func waitAddressChange(ctx context.Context, host, ip string) string {
	for {
		if !sleepCtx(ctx, dnsRefresh) {
			return ""
		}
		ips, err := lookupIP(ctx, host)
		if err != nil || len(ips) == 0 {
			continue
		}
		if slices.ContainsFunc(ips, func(a net.IP) bool { return a.String() == ip }) {
			continue
		}
		return preferIPv4(ips).String()
	}
}

// deviceWorker 先試 native，不可用時改走系統 ping。探測設定（SetProbe）變更時，
// 兩條路徑都會結束目前的 session，回到這裡以新設定重新開始；fallback 也會先重試 native，
// 因為新設定可能讓 native 又能使用（例如 FreeBSD 等 pro-bing 不支援 DF 的系統關掉 DF）。
// 只有間隔變更（SetInterval）時，native 同樣回到這裡以新間隔重建 session，fallback 則留在原地，
// 從下一輪起改用新間隔（間隔不影響 native 能否使用）。
// 起始與每次重建前都先以 staggerWait 錯開，避免所有目標在同一刻送出。
//
// interval 只是 probe 為 nil（未經 LoadConfig 建立的 Config）時的間隔；否則一律以
// probe 目前的間隔為準，在每次建立 session 或 fallback 每一輪重新讀取。
//
// native 暫時失敗（nativeFailed，例如開機、VPN 重連或喚醒時網路還沒好，第一個封包就送不出去）時，
// fallback 跑一段時間後回到這裡重試 native，間隔從 nativeRetryMin 起倍增到 nativeRetryMax（issue #18）；
// 開不了 socket 等長期無法使用的情況（nativeUnavailable）不重試，直到探測設定變更。
func deviceWorker(ctx context.Context, d *Device, ip string, interval time.Duration, jitter float64, probe *probeState) {
	var retry time.Duration // fallback 多久後重試 native；0 表示不重試
	for {
		// 起始與每次重建前都錯開（見 staggerWait）
		if !staggerWait(ctx, probe, interval) {
			return
		}
		started := time.Now()
		switch runNative(ctx, d, ip, interval, probe) {
		case nativeCanceled:
			return
		case nativeChanged:
			retry = 0
			continue
		case nativeUnavailable:
			retry = 0
		case nativeFailed:
			if time.Since(started) >= nativeRetryMax {
				retry = 0 // native 曾正常運作一段時間才停，退避從頭開始
			}
			retry = nextNativeRetry(retry)
		}
		switch fallbackWorker(ctx, d, ip, interval, jitter, probe, retry) {
		case fallbackCanceled:
			return
		case fallbackChanged:
			retry = 0
		case fallbackRetryNative:
		}
	}
}

// native 暫時失敗後，fallback 重試 native 的退避範圍。重試的代價只是開一個 socket、送一個封包。
const (
	nativeRetryMin = 30 * time.Second
	nativeRetryMax = 2 * time.Minute
)

// nextNativeRetry 回傳下一次重試 native 的等待時間：nativeRetryMin 起倍增，上限 nativeRetryMax
func nextNativeRetry(cur time.Duration) time.Duration {
	if cur < nativeRetryMin {
		return nativeRetryMin
	}
	return min(cur*2, nativeRetryMax)
}

// changedNow 判斷設定變更的 channel 是否已關閉（nil 表示永不變更）
func changedNow(changed <-chan struct{}) bool {
	select {
	case <-changed:
		return true
	default:
		return false
	}
}

// isIPv4 判斷 ip 是否為 IPv4 位址（含 IPv4-mapped IPv6）
func isIPv4(ip string) bool {
	return net.ParseIP(ip).To4() != nil
}

// effectiveDF 回傳實際要設定的 DF：只對 IPv4 有意義。IPv6 的路由器本來就不分段，
// 且 macOS 的 -D、Windows 的 -f 都只支援 IPv4，所以 IPv6 一律忽略 DF。
func effectiveDF(ip string, o ProbeOptions) bool {
	return o.DF && isIPv4(ip)
}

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

func newProBingSession(ip string, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
	df := effectiveDF(ip, opts)
	if df && !proBingDF {
		return nil, errDFUnsupported
	}
	p, err := probing.NewPinger(ip)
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
// 無法使用。interval 只在 probe 為 nil 時使用（見 deviceWorker）。
//
// 變更時停止 session：Stop 到 Run 回傳之間才到的回覆照常結算，其餘仍在途的探測直接丟棄，
// 不算已送出也不算丟包。session 停了就收不到它們的回覆，記成丟包會憑空製造丟包；
// 而 SNT 只計已結算的探測，丟棄不會讓統計失真，只是少了變更當下的幾筆樣本。
//   - SetProbe：統計已重設、epoch 已遞增，舊 session 的結果即使被結算也會因 epoch 不符被 record 丟棄。
//   - SetInterval：epoch 不變、統計不重設，變更前已結算的結果全數保留，新 session 的結果接續累計。
func runNative(ctx context.Context, d *Device, ip string, interval time.Duration, probe *probeState) nativeExit {
	// opts、間隔與 epoch 在同一次加鎖內取得，必定是同一版設定（見 probeState.get）
	cur := probe.snapshot(interval)
	opts, changed, epoch, interval := cur.opts, cur.changed, cur.gen, cur.interval
	if changedNow(changed) {
		return nativeChanged
	}

	// 送出與回覆走同一個 channel，保證 sent 一定先於對應的 recv 被處理
	events := make(chan probeEvent, 100)
	sess, err := newEchoSession(ip, interval, opts, echoHandlers{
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

		case <-changed:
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

// ---------------------------------------------------------
// Fallback：無 ICMP 權限時改呼叫系統 ping，保留自訂 jitter
// ---------------------------------------------------------

// pingArgs 組出系統 ping 的參數。大小一律明確指定（Windows 預設是 32，與 DefaultSize 不同）；
// DF 只對 IPv4 設定（見 effectiveDF）。
//   - Windows：-l 大小、-f 不可分段
//   - macOS：-s 大小、-D 不可分段；IPv6 改用 ping6（見 pingName），只帶 -c 與 -s
//   - Linux：-s 大小、-M do 不可分段（iputils；busybox 的 ping 沒有 -M，設了 DF 時會直接失敗，
//     結果記為丟包）
func pingArgs(goos, ip string, timeout time.Duration, opts ProbeOptions) []string {
	ms := strconv.FormatInt(timeout.Milliseconds(), 10)
	sec := strconv.FormatFloat(math.Ceil(timeout.Seconds()), 'f', 0, 64)
	size := strconv.Itoa(opts.Size)
	df := effectiveDF(ip, opts)
	var args []string
	switch goos {
	case "windows":
		args = []string{"-n", "1", "-w", ms, "-l", size}
		if df {
			args = append(args, "-f")
		}
	case "darwin":
		if !isIPv4(ip) {
			// ping6 沒有逾時參數（它的 -W／-t 是節點資訊查詢，不可帶），無回覆時約 10 秒才結束，
			// 由 systemPing 的 ctx 逾時結束；IPv6 不設 DF，所以也不帶 -D
			return []string{"-c", "1", "-s", size, ip}
		}
		// macOS 的 -W 單位為毫秒，但只限制等待回覆、不縮短結束前的等待（實測約 2 秒）；
		// 另以 -t（秒）限制整體時間
		args = []string{"-c", "1", "-W", ms, "-t", sec, "-s", size}
		if df {
			args = append(args, "-D")
		}
	default:
		args = []string{"-c", "1", "-W", sec, "-s", size}
		if df {
			args = append(args, "-M", "do")
		}
	}
	return append(args, ip)
}

// pingName 回傳系統 ping 的執行檔名稱。macOS 的 ping 只支援 IPv4（ping ::1 會印
// 「cannot resolve ::1: Unknown host」），IPv6 要用 ping6；其他系統的 ping 兩者皆可。
func pingName(goos, ip string) string {
	if goos == "darwin" && !isIPv4(ip) {
		return "ping6"
	}
	return "ping"
}

// runPing 執行一次系統 ping 並回傳輸出；可於測試替換
var runPing = systemPing

// systemPing 是 runPing 的實際實作。輸出為系統語系的編碼（Windows 是主控台字碼頁，
// 例如 CP950、CP936），原樣交給 parsePing，不做解碼。stderr 也一併收集，
// 因為 macOS／Linux 的「Message too long」等本機錯誤印在 stderr。
func systemPing(ctx context.Context, ip string, timeout time.Duration, opts ProbeOptions) string {
	cctx, cancel := context.WithTimeout(ctx, timeout+500*time.Millisecond)
	defer cancel()
	// #nosec G204 -- ip 已通過 net.ParseIP 驗證，執行檔名稱（ping／ping6）與其餘參數由程式產生
	cmd := exec.CommandContext(cctx, pingName(runtime.GOOS, ip), pingArgs(runtime.GOOS, ip, timeout, opts)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	_ = cmd.Run()
	return out.String()
}

// fallbackExit 是 fallbackWorker 結束的原因
type fallbackExit int

const (
	fallbackCanceled    fallbackExit = iota // ctx 取消
	fallbackChanged                         // 探測設定變更，應以新設定重新開始
	fallbackRetryNative                     // 已到重試 native 的時間
)

// fallbackWorker 以系統 ping 逐次探測。回傳 fallbackChanged 表示探測設定已變更（呼叫端應以新設定
// 重新開始），fallbackCanceled 表示 ctx 已取消。設定變更時，在途的系統 ping 會被取消，其結果不計入。
//
// retry > 0 時，從進入起算超過 retry 之後，在下一輪開始、送出之前回傳 fallbackRetryNative，
// 讓 deviceWorker 重試 native；不會中斷在途的 ping 或等待，所以最多晚一個間隔。retry 為 0 時不重試。
//
// 只有間隔變更（SetInterval）時不回傳：在途的系統 ping 照常完成並計入（epoch 不變），
// 下一輪起以新間隔計算逾時；正在等待下一輪時，改以新間隔從本輪開始的時間重新計算剩餘等待。
// interval 只在 probe 為 nil 時使用（見 deviceWorker）。
func fallbackWorker(ctx context.Context, d *Device, ip string, interval time.Duration, jitter float64, probe *probeState, retry time.Duration) fallbackExit {
	valid := net.ParseIP(ip) != nil
	first := probe.snapshot(interval) // 同 runNative：opts、間隔與 epoch 同一版
	if changedNow(first.changed) {
		return fallbackChanged
	}
	opts, epoch := first.opts, first.gen
	df := effectiveDF(ip, opts)
	retryAt := time.Now().Add(retry)

	for {
		if retry > 0 && !time.Now().Before(retryAt) {
			return fallbackRetryNative
		}
		// opts 只會隨 gen 一起變更，每一輪只需要取新的間隔。gen 若在這之後變更，
		// pingUntilChanged 會取消這次 ping，下面的檢查再回傳 true
		timeout := opts.timeoutFor(probe.currentInterval(interval))
		start := time.Now()

		d.mu.Lock()
		d.Loading = true
		d.mu.Unlock()
		signalUpdate()

		if valid {
			out := pingUntilChanged(ctx, ip, timeout, opts, probe, epoch)
			if ctx.Err() != nil {
				return fallbackCanceled
			}
			if probe.snapshot(interval).gen != epoch {
				return fallbackChanged
			}
			res, rtt := parsePing(out, df)
			// 系統 ping 的 -W／-w 只有秒或毫秒的粗略單位，超過逾時才到的回覆與 native 一樣記為丟包
			if res == resultOK && rtt > float64(timeout)/float64(time.Millisecond) {
				res, rtt = resultLoss, 0
			}
			d.record(epoch, res, rtt, false)
		} else {
			d.record(epoch, resultLoss, 0, false)
		}

		// #nosec G404 -- 只用於錯開時間，不涉及安全
		factor := 1 + (rand.Float64()*2-1)*jitter
		switch waitNext(ctx, probe, interval, epoch, start, factor) {
		case waitCanceled:
			return fallbackCanceled
		case waitProbeChanged:
			return fallbackChanged
		case waitDone:
		}
	}
}

type waitResult int

const (
	waitDone         waitResult = iota // 等待結束，該送下一個探測了
	waitCanceled                       // ctx 取消
	waitProbeChanged                   // 探測設定（gen）已變更
)

// waitNext 等到下一輪的時間：從 start 起算一個間隔（扣掉 ping 已花的時間）再乘上 jitter 係數。
// 等待中只有間隔變更時，以新間隔重新計算剩餘時間：調短會提早送出、調長會延後，
// 不必等完舊間隔（從 10s 調成 1s 時不會再卡 10 秒）。
//
// 調短後本輪已經逾期時不立即送出，而是再等 staggerDelay(staggerBound(新間隔))：各目標本輪開始的
// 時間雖已錯開，但從 10s 調成 1s 時大多數目標都已逾期，立即送出會在變更當下一起湧出（同 staggerWait）。
func waitNext(ctx context.Context, probe *probeState, fallback time.Duration, epoch uint64, start time.Time, factor float64) waitResult {
	for changed := false; ; changed = true {
		cur := probe.snapshot(fallback)
		if cur.gen != epoch {
			return waitProbeChanged
		}
		remaining := cur.interval - time.Since(start)
		wait := time.Duration(max(float64(remaining), 0) * factor)
		if changed && remaining <= 0 {
			wait = staggerDelay(staggerBound(cur.interval))
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return waitCanceled
		case <-cur.changed:
			t.Stop()
			// 回到迴圈開頭：gen 變了就結束，只有間隔變了就以新間隔重新計時
		case <-t.C:
			return waitDone
		}
	}
}

// pingUntilChanged 執行一次 runPing；探測設定（gen）在途中變更時取消它。只有間隔變更時不取消，
// 讓這次探測照常完成並計入。probe 為 nil 時永不變更。
func pingUntilChanged(ctx context.Context, ip string, timeout time.Duration, opts ProbeOptions, probe *probeState, epoch uint64) string {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if probe != nil {
		go func() {
			for {
				cur := probe.snapshot(0)
				if cur.gen != epoch {
					cancel()
					return
				}
				select {
				case <-cur.changed:
				case <-pctx.Done():
					return
				}
			}
		}()
	}
	return runPing(pctx, ip, timeout, opts)
}

// fragPattern 比對系統 ping 的「需要分段但設了 DF」訊息（只用 ASCII，理由同 rttPattern）：
//   - Linux iputils：「Frag needed and DF set (mtu = 1400)」（路由器回報）、
//     「ping: local error: message too long, mtu=1500」（超過本機已知的 MTU）
//   - macOS：「ping: sendto: Message too long」、「frag needed and DF set」
//   - Windows 英文：「Packet needs to be fragmented but DF set.」
//
// Windows 其他語系的訊息不是 ASCII，以字碼頁輸出時比對不到，只會記為丟包；
// 不過 Windows 的 IPv4 一般走 IcmpSendEcho（native），由 IP_PACKET_TOO_BIG 判斷，不經這裡。
var fragPattern = regexp.MustCompile(`(?i)frag(mentation)? needed|message too long|needs to be fragmented|\bmtu\s*=`)

// parsePing 把系統 ping 的輸出分成成功（含 RTT）、需要分段、丟包三種。
// 有 RTT 一律算成功（行為與 parseRTT 相同）；沒有 RTT 時，只有設了 DF 才把分段訊息
// 視為需要分段——未設 DF 時的「Message too long」是封包超過系統上限（例如 macOS 一般權限
// 約 8 KB），不是路徑 MTU 的問題，記為丟包。
func parsePing(out string, df bool) (probeResult, float64) {
	if rtt, ok := parseRTT(out); ok {
		return resultOK, rtt
	}
	if df && fragPattern.MatchString(out) {
		return resultFragNeeded, 0
	}
	return resultLoss, 0
}

// rttPattern 比對系統 ping 輸出中的「=N ms」或「<N ms」，第 1 組是 =／< 之後的空白，第 2 組是數值。
//
// 不比對各語系的關鍵字（time、時間、时间……），因為 Windows 的 ping.exe 以主控台字碼頁
// （CP950、CP936、CP932、CP949、CP437……）輸出，不是 UTF-8，非英文關鍵字永遠比對不到。
// 這些字碼頁都相容 ASCII，且雙位元組字元的第二個位元組都 >= 0x40，不會是 =、<、數字、
// 空白或換行；而 ms 緊接在數字或空白之後，也不可能是雙位元組字元的一部分。所以只用 ASCII
// 比對就與語系、編碼無關。小數點可為逗號（部分語系）；ms 不分大小寫。
var rttPattern = regexp.MustCompile(`(?i)[=<](\s*)([0-9]+(?:[.,][0-9]+)?)\s*ms`)

// parseRTT 從系統 ping 輸出取出 RTT（毫秒）；「<1ms」視為 1。
//
// 逐行尋找第一個「恰好含一個 rttPattern」且符合下列其一的行：
//   - 含 TTL=（不分大小寫）：各語系、各系統的 IPv4 回覆行都有，=N 之前的 bytes=32、TTL=117
//     不帶 ms，所以 RTT 是該行唯一的 =N ms；
//   - =／< 與數字之間沒有空白：Windows 的 IPv6 回覆行（Reply from ::1: time<1ms）與 macOS
//     的 IPv6 回覆（hlim=64 time=0.067 ms）沒有 TTL，靠這條。
//
// 因此下列各行永遠不會被當成 RTT：Windows 統計列「Minimum = 0ms, Maximum = 0ms, ...」
// （一行三個值，且 = 後有空白；「目的地無法連線」的輸出也會印這段）、Linux 的
// 「time 0ms」（沒有 =）、「rtt min/avg/max/mdev = a/b/c/d ms」與 macOS 的「round-trip ...」
// （數字後接 / 而不是 ms）。沒有 RTT 的回覆（Destination host unreachable、TTL expired、
// 逾時）都算失敗。
func parseRTT(out string) (float64, bool) {
	for line := range strings.Lines(out) {
		m := rttPattern.FindAllStringSubmatch(line, 2)
		if len(m) != 1 {
			continue
		}
		if m[0][1] != "" && !hasTTL(line) {
			continue
		}
		res, err := strconv.ParseFloat(strings.Replace(m[0][2], ",", ".", 1), 64)
		if err != nil {
			return 0, false
		}
		return res, true
	}
	return 0, false
}

// hasTTL 判斷該行是否含 TTL=（不分大小寫）；只看 ASCII，不受字碼頁影響
func hasTTL(line string) bool {
	for i := 0; i+4 <= len(line); i++ {
		if strings.EqualFold(line[i:i+4], "ttl=") {
			return true
		}
	}
	return false
}
