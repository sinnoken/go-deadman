// Fallback path: the system ping command and parsing its output.

package monitor

import (
	"bytes"
	"context"
	"math"
	"math/rand"
	"net/netip"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------
// Fallback：無 ICMP 權限時改呼叫系統 ping，保留自訂 jitter
// ---------------------------------------------------------

// pingArgs 組出系統 ping 的參數。大小一律明確指定（Windows 預設是 32，與 DefaultSize 不同）；
// DF 只對 IPv4 設定（見 effectiveDF）。
//   - Windows：-l 大小、-f 不可分段
//   - macOS：-s 大小、-D 不可分段；IPv6 改用 ping6（見 pingName），只帶 -c 與 -s
//   - Linux：-s 大小、-M do 不可分段（iputils；busybox 的 ping 沒有 -M，設了 DF 時會直接失敗，
//     結果記為丟包）
func pingArgs(goos string, addr netip.Addr, timeout time.Duration, opts ProbeOptions) []string {
	ms := strconv.FormatInt(timeout.Milliseconds(), 10)
	sec := strconv.FormatFloat(math.Ceil(timeout.Seconds()), 'f', 0, 64)
	size := strconv.Itoa(opts.Size)
	df := effectiveDF(addr, opts)
	ip := addr.String()
	var args []string
	switch goos {
	case "windows":
		args = []string{"-n", "1", "-w", ms, "-l", size}
		if df {
			args = append(args, "-f")
		}
	case "darwin":
		if !isIPv4(addr) {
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
func pingName(goos string, addr netip.Addr) string {
	if goos == "darwin" && !isIPv4(addr) {
		return "ping6"
	}
	return "ping"
}

// runPing 執行一次系統 ping 並回傳輸出；可於測試替換
var runPing = systemPing

// systemPing 是 runPing 的實際實作。輸出為系統語系的編碼（Windows 是主控台字碼頁，
// 例如 CP950、CP936），原樣交給 parsePing，不做解碼。stderr 也一併收集，
// 因為 macOS／Linux 的「Message too long」等本機錯誤印在 stderr。
func systemPing(ctx context.Context, addr netip.Addr, timeout time.Duration, opts ProbeOptions) string {
	cctx, cancel := context.WithTimeout(ctx, timeout+500*time.Millisecond)
	defer cancel()
	// #nosec G204 -- the address is a parsed netip.Addr; the binary name (ping/ping6) and other args are generated
	cmd := exec.CommandContext(cctx, pingName(runtime.GOOS, addr), pingArgs(runtime.GOOS, addr, timeout, opts)...)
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
func (w worker) fallbackWorker(ctx context.Context, addr netip.Addr, retry time.Duration) fallbackExit {
	d, probe := w.d, w.probe
	first := probe.snapshot() // 同 runNative：opts、間隔與 epoch 同一版
	if first.changed() {
		return fallbackChanged
	}
	opts, epoch := first.opts, first.gen
	df := effectiveDF(addr, opts)
	retryAt := time.Now().Add(retry)

	for {
		if retry > 0 && !time.Now().Before(retryAt) {
			return fallbackRetryNative
		}
		// opts 只會隨 gen 一起變更，每一輪只需要取新的間隔。gen 若在這之後變更，
		// pingUntilChanged 會取消這次 ping，下面的檢查再回傳 true
		timeout := opts.timeoutFor(probe.currentInterval())
		start := time.Now()

		d.mu.Lock()
		d.Loading = true
		d.mu.Unlock()
		signalUpdate()

		out := pingUntilChanged(ctx, first.genCtx, addr, timeout, opts)
		if ctx.Err() != nil {
			return fallbackCanceled
		}
		if first.genCtx.Err() != nil {
			return fallbackChanged
		}
		res, rtt := parsePing(out, df)
		// 系統 ping 的 -W／-w 只有秒或毫秒的粗略單位，超過逾時才到的回覆與 native 一樣記為丟包
		if res == resultOK && rtt > float64(timeout)/float64(time.Millisecond) {
			res, rtt = resultLoss, 0
		}
		d.record(epoch, res, rtt, false)

		// #nosec G404 -- 只用於錯開時間，不涉及安全
		factor := 1 + (rand.Float64()*2-1)*w.jitter
		switch w.waitNext(ctx, epoch, start, factor) {
		case waitCanceled:
			return fallbackCanceled
		case waitProbeChanged:
			return fallbackChanged
		case waitDone:
		}
	}
}

// pingUntilChanged runs runPing once and cancels it if genCtx ends (SetProbe) on the way.
// An interval change does not cancel it: the ping completes and counts. context.AfterFunc
// starts no goroutine unless genCtx is cancelled, and stop unregisters it afterwards.
func pingUntilChanged(ctx, genCtx context.Context, addr netip.Addr, timeout time.Duration, opts ProbeOptions) string {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(genCtx, cancel)
	defer stop()
	return runPing(pctx, addr, timeout, opts)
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
