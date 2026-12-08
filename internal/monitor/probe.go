package monitor

import (
	"errors"
	"fmt"
	"sync"
)

// ProbeOptions 是所有探測路徑（pro-bing、Windows IcmpSendEcho、系統 ping）共用的封包設定
type ProbeOptions struct {
	Size int  // ICMP payload 位元組數
	DF   bool // 不可分段（Don't Fragment）；只影響 IPv4，IPv6 路徑上本來就不分段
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
		return fmt.Errorf("size %d 必須介於 %d 與 %d 之間", o.Size, MinSize, MaxSize)
	}
	return nil
}

// probeState 讓以值傳遞的 Config 共享同一份可在執行中變更的探測設定
type probeState struct {
	mu      sync.RWMutex
	opts    ProbeOptions
	changed chan struct{} // 每次變更時關閉並換新，worker 以此得知要重建 session
	gen     uint64        // 每次變更遞增；與 opts 一起讀取，作為該設定下結果的 epoch
}

func newProbeState(o ProbeOptions) *probeState {
	return &probeState{opts: o, changed: make(chan struct{})}
}

// get 在同一次加鎖內回傳目前的設定、「下次變更時會關閉」的 channel 與設定版本。
// worker 以這個版本作為結果的 epoch，所以 epoch 必定對應它建立 session 時用的設定；
// 若改成另外讀 Device 的 epoch，SetProbe 關閉 channel 到重設該 Device 之間的空檔裡
// 重建的 session 會拿到舊 epoch，結果全被丟棄，該目標就停在 Snt=0。
// 未經 LoadConfig 建立的 Config（p 為 nil）視為預設值且永不變更。
func (p *probeState) get() (ProbeOptions, <-chan struct{}, uint64) {
	if p == nil {
		return ProbeOptions{Size: DefaultSize}, nil, 0
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.opts, p.changed, p.gen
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
		return errors.New("Config 未經 LoadConfig 建立，無法變更探測設定")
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
