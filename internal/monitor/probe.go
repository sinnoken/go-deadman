package monitor

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// ProbeOptions is the packet configuration shared by all probe paths (pro-bing, Windows IcmpSendEcho, system ping).
type ProbeOptions struct {
	Size    int           // ICMP payload bytes
	DF      bool          // Don't Fragment; IPv4 only, IPv6 paths never fragment anyway
	Timeout time.Duration // loss timeout; 0 means derived from the interval (see timeoutFor)
}

const (
	minTimeout = 100 * time.Millisecond
	maxTimeout = 60 * time.Second // Windows IcmpSendEcho also caps its timeout at 60 seconds
)

// timeoutFor returns the per-probe timeout: an explicit Timeout is used as is, regardless of the interval;
// otherwise clamp(interval, 1s, 5s), so long intervals (60s, 300s) needn't wait a full interval to declare loss.
func (o ProbeOptions) timeoutFor(interval time.Duration) time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return probeTimeout(interval)
}

const (
	// DefaultSize matches the default payload of the macOS/Linux system ping
	DefaultSize = 56
	// MinSize is pro-bing's lower bound (8-byte timestamp + 16-byte tracking ID)
	MinSize = 24
	// MaxSize is the largest ICMP payload one IPv4 packet can carry (65535 - 20 IP - 8 ICMP - reserve)
	MaxSize = 65500
)

// SizeSteps are the sizes the p/P keys cycle through; 1472 + 28 bytes of headers is exactly the 1500 Ethernet MTU.
var SizeSteps = []int{56, 128, 256, 512, 1024, 1400, 1472}

// Validate checks that the size is within MinSize-MaxSize.
func (o ProbeOptions) Validate() error {
	if o.Size < MinSize || o.Size > MaxSize {
		return fmt.Errorf("size %d must be between %d and %d", o.Size, MinSize, MaxSize)
	}
	if o.Timeout != 0 && (o.Timeout < minTimeout || o.Timeout > maxTimeout) {
		return fmt.Errorf("timeout %s must be between %s and %s", o.Timeout, minTimeout, maxTimeout)
	}
	return nil
}

// probeState lets Config values, passed by value, share one probe configuration that can change at run time.
type probeState struct {
	mu   sync.RWMutex
	opts ProbeOptions
	gen  uint64 // increments on every change; read together with opts as the epoch of results under that config

	// genCtx belongs to gen: set cancels it and starts a new one, so workers watch
	// genCtx.Done and in-flight system pings stop via context.AfterFunc.
	genCtx    context.Context
	genCancel context.CancelFunc

	interval        time.Duration // probe interval, changeable at run time; a change notifies workers to rebuild but doesn't bump gen or reset stats
	intervalChanged chan struct{} // closed and replaced by setInterval; set leaves it open
}

// IntervalSteps are the probe intervals the i/I keys cycle through.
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

// setInterval changes the interval and notifies workers; returns false if unchanged.
// The interval doesn't affect measured RTT or loss, so gen is not bumped: late results from the old session remain valid.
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

// CurrentInterval returns the current probe interval (SetInterval may have changed it at run time).
func (c Config) CurrentInterval() time.Duration {
	return c.probe.currentInterval()
}

// SetInterval changes the probe interval at run time: workers rebuild the probe session with the new interval (the timeout follows as
// timeoutFor(new interval), default clamp(interval, 1s, 5s)) and stats are not reset. The interval must not be below the minimum. No-op if unchanged.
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

// set changes the config and returns the new version; no-op returning false if unchanged.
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

// Probe returns the current probe configuration.
func (c Config) Probe() ProbeOptions {
	return c.probe.snapshot().opts
}

// SetProbe changes the packet size or DF at run time: workers rebuild the probe session with the new config,
// and every target's stats are reset (results of different sizes mixed together are meaningless). No-op if unchanged.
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
			d.resetForProbe(gen) // also invalidates in-flight results of the old config (see Device.record)
		}
	}
	signalUpdate()
	return nil
}
