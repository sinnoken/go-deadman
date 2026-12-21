package monitor

import (
	"context"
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
	mu   sync.RWMutex
	opts ProbeOptions
	gen  uint64 // 每次變更遞增；與 opts 一起讀取，作為該設定下結果的 epoch

	// genCtx belongs to gen: set cancels it and starts a new one, so workers watch
	// genCtx.Done and in-flight system pings stop via context.AfterFunc.
	genCtx    context.Context
	genCancel context.CancelFunc

	interval        time.Duration // 執行中可變更的探測間隔；變更時通知 worker 重建，但不遞增 gen、不重設統計
	intervalChanged chan struct{} // closed and replaced by setInterval; set leaves it open
}

// IntervalSteps 是畫面上 i／I 循環的探測間隔
var IntervalSteps = []time.Duration{
	500 * time.Millisecond, time.Second, 2 * time.Second,
	5 * time.Second, time.Minute, 5 * time.Minute,
}

// currentInterval returns the current probe interval
func (p *probeState) currentInterval() time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.interval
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
	close(p.intervalChanged)
	p.intervalChanged = make(chan struct{})
	return true
}

// CurrentInterval 回傳目前的探測間隔（執行中可能已被 SetInterval 改變）
func (c Config) CurrentInterval() time.Duration {
	return c.probe.currentInterval()
}

// SetInterval 在執行中變更探測間隔：worker 以新間隔重建探測 session（逾時隨之變為
// timeoutFor(新間隔)，預設 clamp(interval, 1s, 5s)），統計不重設。間隔不得小於下限。設定未改變時不做事。
func (c Config) SetInterval(d time.Duration) error {
	if d < minInterval {
		return fmt.Errorf("interval %s is below the minimum %s", d, minInterval)
	}
	if c.probe.setInterval(d) {
		signalUpdate()
	}
	return nil
}

func newProbeState(o ProbeOptions, interval time.Duration) *probeState {
	p := &probeState{opts: o, interval: interval, intervalChanged: make(chan struct{})}
	p.newGenCtx()
	return p
}

// newGenCtx starts the context of the current gen. Done is called here so its channel is
// made by the goroutine that changes the settings (inside the synctest bubble in tests).
// Callers hold mu or own p exclusively.
func (p *probeState) newGenCtx() {
	p.genCtx, p.genCancel = context.WithCancel(context.Background())
	p.genCtx.Done()
}

// probeSnapshot holds settings read under one lock, so opts, interval and gen belong together.
// genCtx is cancelled by the next SetProbe; intervalChanged is closed by the next SetInterval.
//
// Workers use gen as the epoch of their results, so the epoch always matches the options
// the session was built with. Reading the Device's epoch separately instead would let a
// session rebuilt between set and resetForProbe take the old epoch, drop every result and
// leave the target at Snt=0.
type probeSnapshot struct {
	opts            ProbeOptions
	interval        time.Duration
	gen             uint64
	genCtx          context.Context
	intervalChanged <-chan struct{}
}

// snapshot reads the current settings under one lock
func (p *probeState) snapshot() probeSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return probeSnapshot{
		opts: p.opts, interval: p.interval, gen: p.gen,
		genCtx: p.genCtx, intervalChanged: p.intervalChanged,
	}
}

// changed reports whether the options or the interval changed after the snapshot.
func (s probeSnapshot) changed() bool {
	select {
	case <-s.genCtx.Done():
		return true
	case <-s.intervalChanged:
		return true
	default:
		return false
	}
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
	p.genCancel()
	p.newGenCtx()
	return p.gen, true
}

// Probe 回傳目前的探測設定
func (c Config) Probe() ProbeOptions {
	return c.probe.snapshot().opts
}

// SetProbe 在執行中變更封包大小或 DF：worker 會以新設定重建探測 session，
// 且所有目標的統計會重設（不同大小的結果混在一起沒有意義）。設定未改變時不做事。
func (c Config) SetProbe(o ProbeOptions) error {
	if err := o.Validate(); err != nil {
		return err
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
