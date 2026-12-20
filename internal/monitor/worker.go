// Per-target worker loop: staggering, native/fallback switching and round timing.

package monitor

import (
	"context"
	"math/rand"
	"net/netip"
	"sync"
	"time"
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
// ctx 取消時立即回傳 false。
func staggerWait(ctx context.Context, probe *probeState) bool {
	for {
		cur := probe.snapshot()
		t := time.NewTimer(staggerDelay(staggerBound(cur.interval)))
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-cur.genCtx.Done():
			t.Stop() // wait again with the latest settings
		case <-cur.intervalChanged:
			t.Stop() // wait again with the latest settings
		case <-t.C:
			return true
		}
	}
}

// worker probes one target. The fields are set once in Config.Start and are read-only afterwards.
type worker struct {
	d      *Device
	jitter float64
	probe  *probeState
}

// runDevice 是一個目標的 worker：補齊位址或名稱後交給 deviceWorker，直到 ctx 取消。
//   - 只寫 ip：立即開始探測；名稱由 fillNameByPTR 在另一個 goroutine 反解，不延遲第一個探測。
//   - host 或只寫 name：解析成功才開始探測（失敗時以退避重試），之後每 dnsRefresh 重新解析一次，
//     目前位址不在答案中（輪替順序不算）時改探測新的優先位址（preferIPv4），見 followAddress。
//
// The address is parsed into a netip.Addr here, once; the probe paths below never re-parse it.
func (w worker) runDevice(ctx context.Context) {
	d := w.d
	d.mu.RLock()
	name, ip, host := d.Name, d.IP, d.Host
	d.mu.RUnlock()

	if ip != "" {
		// LoadConfig has already validated ip, so this only fails for hand-built Devices.
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return
		}
		d.setResolved(ip) // 位址已知：標記等待第一個回覆（LoadConfig 也已設定，未經它建立的 Device 靠這裡）
		if name == "" {
			// 等反解結束才返回，讓 Config.Start 的 wait 涵蓋它；反解有 ctx 與逾時，最多多等 reverseLookupTimeout
			var wg sync.WaitGroup
			wg.Go(func() { fillNameByPTR(ctx, d, ip) })
			defer wg.Wait()
		}
		w.deviceWorker(ctx, addr)
		return
	}

	if host == "" {
		host = name // 只寫 name 時，name 本身就是要解析的主機名稱
	}
	addr, ok := resolveUntilOK(ctx, d, host)
	if !ok {
		return
	}
	followAddress(ctx, d, host, addr, w.deviceWorker)
}

// deviceWorker 先試 native，不可用時改走系統 ping。探測設定（SetProbe）變更時，
// 兩條路徑都會結束目前的 session，回到這裡以新設定重新開始；fallback 也會先重試 native，
// 因為新設定可能讓 native 又能使用（例如 FreeBSD 等 pro-bing 不支援 DF 的系統關掉 DF）。
// 只有間隔變更（SetInterval）時，native 同樣回到這裡以新間隔重建 session，fallback 則留在原地，
// 從下一輪起改用新間隔（間隔不影響 native 能否使用）。
// 起始與每次重建前都先以 staggerWait 錯開，避免所有目標在同一刻送出。
//
// The interval is read from probe on every session build and every fallback round.
//
// native 暫時失敗（nativeFailed，例如開機、VPN 重連或喚醒時網路還沒好，第一個封包就送不出去）時，
// fallback 跑一段時間後回到這裡重試 native，間隔從 nativeRetryMin 起倍增到 nativeRetryMax（issue #18）；
// 開不了 socket 等長期無法使用的情況（nativeUnavailable）不重試，直到探測設定變更。
func (w worker) deviceWorker(ctx context.Context, addr netip.Addr) {
	var retry time.Duration // fallback 多久後重試 native；0 表示不重試
	for {
		// 起始與每次重建前都錯開（見 staggerWait）
		if !staggerWait(ctx, w.probe) {
			return
		}
		started := time.Now()
		switch w.runNative(ctx, addr) {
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
		switch w.fallbackWorker(ctx, addr, retry) {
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
func (w worker) waitNext(ctx context.Context, epoch uint64, start time.Time, factor float64) waitResult {
	for changed := false; ; changed = true {
		cur := w.probe.snapshot()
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
		case <-cur.genCtx.Done():
			t.Stop() // back to the top, which returns waitProbeChanged
		case <-cur.intervalChanged:
			t.Stop() // back to the top to re-time with the new interval
		case <-t.C:
			return waitDone
		}
	}
}
