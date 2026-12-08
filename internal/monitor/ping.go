package monitor

import (
	"bytes"
	"context"
	"math"
	"math/rand"
	"net"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// probeTimeout 是 native 與 fallback 共用的單次探測逾時
func probeTimeout(interval time.Duration) time.Duration {
	return max(interval, time.Second)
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

func runDevice(ctx context.Context, d *Device, interval time.Duration, jitter float64) {
	d.mu.RLock()
	name, ip, host := d.Name, d.IP, d.Host
	d.mu.RUnlock()
	if host == "" {
		host = name // 只寫 name 時，name 本身就是要解析的主機名稱
	}

	if name == "" && ip != "" {
		if names, err := lookupAddr(ctx, ip); err == nil && len(names) > 0 {
			name = strings.TrimSuffix(names[0], ".")
		} else {
			name = ip
		}
	}

	var backoff time.Duration
	for ip == "" {
		if ips, err := lookupIP(ctx, host); err == nil && len(ips) > 0 {
			ip = preferIPv4(ips).String()
			break
		}
		d.mu.Lock()
		d.Name, d.IP, d.DNSFail, d.Loading = name, "", true, false
		d.mu.Unlock()
		signalUpdate()

		backoff = nextBackoff(backoff)
		if !sleepCtx(ctx, backoff) {
			return
		}
	}

	d.mu.Lock()
	d.Name, d.IP, d.DNSFail, d.Loading = name, ip, false, true
	d.mu.Unlock()
	signalUpdate()

	deviceWorker(ctx, d, ip, interval, jitter)
}

func deviceWorker(ctx context.Context, d *Device, ip string, interval time.Duration, jitter float64) {
	if !sleepCtx(ctx, randOffset(interval)) {
		return
	}
	if runNative(ctx, d, ip, interval) {
		return
	}
	fallbackWorker(ctx, d, ip, interval, jitter)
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

type echoHandlers struct {
	onSend func(seq int)
	onRecv func(seq int, rtt time.Duration)
}

// newEchoSession 可於測試替換
var newEchoSession = newProBingSession

func newProBingSession(ip string, interval time.Duration, h echoHandlers) (echoSession, error) {
	p, err := probing.NewPinger(ip)
	if err != nil {
		return nil, err
	}
	p.Count = -1
	p.Interval = interval
	p.RecordRtts = false // 無窮發送時避免 RTT 陣列無限增長
	p.SetPrivileged(runtime.GOOS == "windows")
	p.OnSend = func(pkt *probing.Packet) { h.onSend(pkt.Seq) }
	p.OnRecv = func(pkt *probing.Packet) { h.onRecv(pkt.Seq, pkt.Rtt) }
	return p, nil
}

// probeTracker 以序號追蹤在途探測，確保每個序號最多結算一次：
// 先回覆的記成功，逾時的記丟包，逾時後才到的回覆直接丟棄。
// 以 map 為 key，序號在 65535 繞回時也不受影響。
type probeTracker struct {
	pending map[int]time.Time
}

func newProbeTracker() *probeTracker {
	return &probeTracker{pending: make(map[int]time.Time)}
}

func (t *probeTracker) sent(seq int, at time.Time) {
	t.pending[seq] = at
}

// recv 回傳該序號是否仍在途中（true 表示應記為成功）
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

type probeEvent struct {
	seq  int
	recv bool
	rtt  float64
}

// runNative 回傳 true 表示因 ctx 取消而正常結束；false 表示 native 無法使用，應改用 fallback
func runNative(ctx context.Context, d *Device, ip string, interval time.Duration) bool {
	// 送出與回覆走同一個 channel，保證 sent 一定先於對應的 recv 被處理
	events := make(chan probeEvent, 100)
	sess, err := newEchoSession(ip, interval, echoHandlers{
		onSend: func(seq int) { events <- probeEvent{seq: seq} },
		onRecv: func(seq int, rtt time.Duration) {
			events <- probeEvent{seq: seq, recv: true, rtt: float64(rtt) / float64(time.Millisecond)}
		},
	})
	if err != nil {
		return false
	}

	// Run 結束（不論 error 為何）只代表 session 停了；是取消造成或 native 不可用，由 ctx 判斷
	runDone := make(chan struct{})
	go func() {
		_ = sess.Run()
		close(runDone)
	}()

	tracker := newProbeTracker()
	timeout := probeTimeout(interval)
	ticker := time.NewTicker(interval / 2)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			sess.Stop()
			for { // 持續排空 events，避免 Run 卡在 handler 上
				select {
				case <-runDone:
					return true
				case <-events:
				}
			}

		case <-runDone:
			// 無窮模式下 Run 自行結束即代表 native 無法使用
			return false

		case ev := <-events:
			if !ev.recv {
				tracker.sent(ev.seq, time.Now())
			} else if tracker.recv(ev.seq) {
				d.UpdateStats(ev.rtt, true, true)
			}

		case now := <-ticker.C:
			for n := tracker.expire(now, timeout); n > 0; n-- {
				d.UpdateStats(0, false, true)
			}
		}
	}
}

// ---------------------------------------------------------
// Fallback：無 ICMP 權限時改呼叫系統 ping，保留自訂 jitter
// ---------------------------------------------------------

func pingArgs(goos, ip string, timeout time.Duration) []string {
	ms := strconv.FormatInt(timeout.Milliseconds(), 10)
	switch goos {
	case "windows":
		return []string{"-n", "1", "-w", ms, ip}
	case "darwin":
		// macOS 的 -W 單位為毫秒，但只限制等待回覆、不縮短結束前的等待（實測約 2 秒）；
		// 另以 -t（秒）限制整體時間
		sec := strconv.FormatFloat(math.Ceil(timeout.Seconds()), 'f', 0, 64)
		return []string{"-c", "1", "-W", ms, "-t", sec, ip}
	default:
		sec := strconv.FormatFloat(math.Ceil(timeout.Seconds()), 'f', 0, 64)
		return []string{"-c", "1", "-W", sec, ip}
	}
}

// runPing 執行一次系統 ping 並回傳 stdout；可於測試替換
var runPing = systemPing

// systemPing 是 runPing 的實際實作。輸出為系統語系的編碼（Windows 是主控台字碼頁，
// 例如 CP950、CP936），原樣交給 parseRTT，不做解碼。
func systemPing(ctx context.Context, ip string, timeout time.Duration) string {
	cctx, cancel := context.WithTimeout(ctx, timeout+500*time.Millisecond)
	defer cancel()
	// #nosec G204 -- ip 已通過 net.ParseIP 驗證
	cmd := exec.CommandContext(cctx, "ping", pingArgs(runtime.GOOS, ip, timeout)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	_ = cmd.Run()
	return out.String()
}

func fallbackWorker(ctx context.Context, d *Device, ip string, interval time.Duration, jitter float64) {
	timeout := probeTimeout(interval)
	valid := net.ParseIP(ip) != nil

	for {
		start := time.Now()

		d.mu.Lock()
		d.Loading = true
		d.mu.Unlock()
		signalUpdate()

		if valid {
			rtt, ok := parseRTT(runPing(ctx, ip, timeout))
			if ctx.Err() != nil {
				return
			}
			d.UpdateStats(rtt, ok, false)
		} else {
			d.UpdateStats(0, false, false)
		}

		baseWait := max(float64(interval-time.Since(start)), 0)
		// #nosec G404 -- 只用於錯開時間，不涉及安全
		wait := time.Duration(baseWait * (1 + (rand.Float64()*2-1)*jitter))
		if !sleepCtx(ctx, wait) {
			return
		}
	}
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
