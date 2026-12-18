package monitor

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// ProbeOptions 是所有探測路徑（pro-bing、Windows IcmpSendEcho、系統 ping）共用的封包設定
type ProbeOptions struct {
	Size    int           // ICMP payload 位元組數
	DF      bool          // 不可分段（Don't Fragment）；只影響 IPv4，IPv6 路徑上本來就不分段
	Timeout time.Duration // 判定丟包的逾時；0 表示依間隔自動計算（見 timeoutFor）
}

const (
	minTimeout = 100 * time.Millisecond
	maxTimeout = 60 * time.Second // Windows IcmpSendEcho 的逾時上限也是 60 秒
)

// timeoutFor 回傳單次探測的逾時：明確設定 Timeout 時固定用它，與間隔無關；
// 否則為 clamp(interval, 1s, 5s)，長間隔（60s、300s）不必等滿一個間隔才判定丟包
func (o ProbeOptions) timeoutFor(interval time.Duration) time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return probeTimeout(interval)
}

const (
	// DefaultSize 與 macOS／Linux 系統 ping 的預設 payload 相同
	DefaultSize = 56
	// MinSize 是 pro-bing 的下限（時間戳 8 + 追蹤 ID 16 bytes）
	MinSize = 24
	// MaxSize 是 IPv4 單一封包可承載的 ICMP payload 上限（65535 − 20 IP − 8 ICMP − 保留）
	MaxSize = 65500
)

// SizeSteps 是畫面上 p／P 循環的大小；1472 + 28 bytes 標頭剛好是 1500 的乙太網路 MTU
var SizeSteps = []int{56, 128, 256, 512, 1024, 1400, 1472}

// Validate 檢查大小是否在 MinSize–MaxSize 之間
func (o ProbeOptions) Validate() error {
	if o.Size < MinSize || o.Size > MaxSize {
		return fmt.Errorf("size %d must be between %d and %d", o.Size, MinSize, MaxSize)
	}
	if o.Timeout != 0 && (o.Timeout < minTimeout || o.Timeout > maxTimeout) {
		return fmt.Errorf("timeout %s must be between %s and %s", o.Timeout, minTimeout, maxTimeout)
	}
	return nil
}

// probeState 讓以值傳遞的 Config 共享同一份可在執行中變更的探測設定
type probeState struct {
	mu      sync.RWMutex
	opts    ProbeOptions
	changed chan struct{} // 每次變更時關閉並換新，worker 以此得知要重建 session
	gen     uint64        // 每次變更遞增；與 opts 一起讀取，作為該設定下結果的 epoch

	interval time.Duration // 執行中可變更的探測間隔；變更時通知 worker 重建，但不遞增 gen、不重設統計
}

// IntervalSteps 是畫面上 i／I 循環的探測間隔
var IntervalSteps = []time.Duration{
	500 * time.Millisecond, time.Second, 2 * time.Second,
	5 * time.Second, time.Minute, 5 * time.Minute,
}

// currentInterval 回傳目前的探測間隔；p 為 nil 時回傳 fallback
func (p *probeState) currentInterval(fallback time.Duration) time.Duration {
	if p == nil {
		return fallback
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.intervalOr(fallback)
}

// intervalOr 回傳設定的間隔；尚未設定（例如未經 LoadConfig 直接建立的 probeState）時用 fallback。
// 呼叫端須持有 p.mu。
func (p *probeState) intervalOr(fallback time.Duration) time.Duration {
	if p.interval > 0 {
		return p.interval
	}
	return fallback
}

// setInterval 變更間隔並通知 worker；與目前相同時回傳 false。
// 間隔不影響已量到的 RTT 與丟包，所以不遞增 gen：舊 session 晚到的結果仍然有效。
func (p *probeState) setInterval(d time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d == p.interval {
		return false
	}
	p.interval = d
	close(p.changed)
	p.changed = make(chan struct{})
	return true
}

// CurrentInterval 回傳目前的探測間隔（執行中可能已被 SetInterval 改變）
func (c Config) CurrentInterval() time.Duration {
	return c.probe.currentInterval(c.interval)
}

// SetInterval 在執行中變更探測間隔：worker 以新間隔重建探測 session（逾時隨之變為
// timeoutFor(新間隔)，預設 clamp(interval, 1s, 5s)），統計不重設。間隔不得小於下限。設定未改變時不做事。
func (c Config) SetInterval(d time.Duration) error {
	if d < minInterval {
		return fmt.Errorf("interval %s is below the minimum %s", d, minInterval)
	}
	if c.probe == nil {
		return errors.New("config was not created by LoadConfig; cannot change the probe interval")
	}
	if c.probe.setInterval(d) {
		signalUpdate()
	}
	return nil
}

func newProbeState(o ProbeOptions) *probeState {
	return &probeState{opts: o, changed: make(chan struct{})}
}

// probeSnapshot 是同一次加鎖內讀到的探測設定：opts、interval 與 gen 必定屬於同一個時間點，
// changed 會在這之後的下一次變更（SetProbe 或 SetInterval）時關閉
type probeSnapshot struct {
	opts     ProbeOptions
	interval time.Duration
	changed  <-chan struct{}
	gen      uint64
}

// snapshot 在同一次加鎖內讀取目前的設定。p 為 nil（未經 LoadConfig 建立的 Config）時
// 視為預設值、間隔為 fallback，且永不變更（changed 為 nil）。
func (p *probeState) snapshot(fallback time.Duration) probeSnapshot {
	if p == nil {
		return probeSnapshot{opts: ProbeOptions{Size: DefaultSize}, interval: fallback}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return probeSnapshot{opts: p.opts, interval: p.intervalOr(fallback), changed: p.changed, gen: p.gen}
}

// get 在同一次加鎖內回傳目前的設定、「下次變更時會關閉」的 channel 與設定版本。
// worker 以這個版本作為結果的 epoch，所以 epoch 必定對應它建立 session 時用的設定；
// 若改成另外讀 Device 的 epoch，SetProbe 關閉 channel 到重設該 Device 之間的空檔裡
// 重建的 session 會拿到舊 epoch，結果全被丟棄，該目標就停在 Snt=0。
// 未經 LoadConfig 建立的 Config（p 為 nil）視為預設值且永不變更。
func (p *probeState) get() (ProbeOptions, <-chan struct{}, uint64) {
	s := p.snapshot(0)
	return s.opts, s.changed, s.gen
}

// set 變更設定並回傳新的版本；與目前相同時不做事並回傳 false
func (p *probeState) set(o ProbeOptions) (uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if o == p.opts {
		return p.gen, false
	}
	p.opts = o
	p.gen++
	close(p.changed)
	p.changed = make(chan struct{})
	return p.gen, true
}

// Probe 回傳目前的探測設定
func (c Config) Probe() ProbeOptions {
	o, _, _ := c.probe.get()
	return o
}

// SetProbe 在執行中變更封包大小或 DF：worker 會以新設定重建探測 session，
// 且所有目標的統計會重設（不同大小的結果混在一起沒有意義）。設定未改變時不做事。
func (c Config) SetProbe(o ProbeOptions) error {
	if err := o.Validate(); err != nil {
		return err
	}
	if c.probe == nil {
		return errors.New("config was not created by LoadConfig; cannot change the probe settings")
	}
	gen, ok := c.probe.set(o)
	if !ok {
		return nil
	}
	for _, d := range c.Devices {
		if !d.isSep {
			d.resetForProbe(gen) // 也讓舊設定的在途結果失效（見 Device.record）
		}
	}
	signalUpdate()
	return nil
}
