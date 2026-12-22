package monitor

import (
	"math"
	"sync"
)

// History and statistics window sizes.
const (
	HistSize   = 100 // sparkline history length
	WindowSize = 50  // sliding window for AvgRTT, Jitter and WindowLossRate
)

// Compile-time check that HistSize >= WindowSize (otherwise the array length is negative); WindowLossRate relies on it.
var _ [HistSize - WindowSize]struct{}

// Heartbeat is one settled probe; how it is drawn as a sparkline is up to the UI.
type Heartbeat struct {
	RTT     float64 // milliseconds; meaningless unless Success
	Success bool
}

// Device is one monitored target (or separator): YAML config fields plus statistics written by the worker.
// Statistics are always accessed under mu; the UI reads them through Snapshot.
type Device struct {
	mu   sync.RWMutex // separates data updates from rendering
	Name string       `yaml:"name"`
	IP   string       `yaml:"ip"`
	Host string       `yaml:"host"` // hostname to resolve; when set, Name is display-only; mutually exclusive with IP

	isSep    bool   // separator row; set by LoadConfig before workers start, read-only afterwards
	sepLabel string // separator group name (may be empty); written only before start, like isSep

	Loss     int     `yaml:"-"`
	Snt      int     `yaml:"-"` // settled (success or timeout) probes; the LossRate denominator
	LossRate float64 `yaml:"-"`

	LastRTT float64 `yaml:"-"` // RTT of the latest successful probe
	LastOK  bool    `yaml:"-"` // whether the latest probe succeeded

	Window    []float64 `yaml:"-"` // last WindowSize successful RTTs
	WindowSum float64   `yaml:"-"` // maintained incrementally so AvgRTT is O(1)
	AvgRTT    float64   `yaml:"-"`

	JitWindow []float64 `yaml:"-"` // last WindowSize differences between adjacent successful RTTs
	JitSum    float64   `yaml:"-"`
	Jitter    float64   `yaml:"-"`
	prevRTT   float64
	prevOK    bool

	History   [HistSize]Heartbeat `yaml:"-"`
	HistIdx   int                 `yaml:"-"`
	HistCount int                 `yaml:"-"`

	Loading bool `yaml:"-"`
	Native  bool `yaml:"-"`
	DNSFail bool `yaml:"-"`

	FragNeeded bool `yaml:"-"` // latest probe failed because DF was set and the packet was too large

	// PathErr is why the probe path itself could not work (ping missing, no ICMP permission, ...); cleared by the next success
	// or by a system ping that ran. Written via setPathErr, which checks the epoch like record.
	PathErr PathErr `yaml:"-"`

	// probeEpoch increments when SetProbe resets the stats (accessed under mu). A worker reads it before creating a session
	// and record compares it on settle: a mismatch means the result predates the change and is dropped.
	// The UI's ResetStats does not bump it, keeping the trade-off described there.
	probeEpoch uint64
}

// SeparatorLabel returns the separator's group name ("--- Cloud edge" gives "Cloud edge");
// empty for ordinary targets or unnamed separators. Lock-free, like IsSeparator.
func (d *Device) SeparatorLabel() string {
	return d.sepLabel
}

// IsSeparator needs no lock: isSep is written only before workers start.
func (d *Device) IsSeparator() bool {
	return d.isSep
}

// RecordFragNeeded records a "needs fragmentation but DF set" failure: counted as loss and flagged FragNeeded
// so the UI shows FRAG instead of FAIL. The next UpdateStats clears the flag.
func (d *Device) RecordFragNeeded(isNative bool) {
	d.mu.Lock()
	d.updateLocked(0, false, isNative)
	d.FragNeeded = true
	d.mu.Unlock()
	signalUpdate()
}

// probeResult is the kind of a settled probe.
type probeResult int

const (
	resultLoss       probeResult = iota // timeout or other failure
	resultOK                            // reply received
	resultFragNeeded                    // DF set but the packet needs fragmentation
)

// epoch returns the current probeEpoch; a worker reads it before creating a session for a config.
func (d *Device) epoch() uint64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.probeEpoch
}

// record is the worker's settle entry point: if the epoch differs from the current one (SetProbe reset the stats) it drops the result and returns false;
// otherwise it shares the write path with UpdateStats/RecordFragNeeded. Compare and write happen under one lock,
// so results from the old config can't leak into the new stats after a reset.
func (d *Device) record(epoch uint64, res probeResult, rtt float64, isNative bool) bool {
	d.mu.Lock()
	if d.probeEpoch != epoch {
		d.mu.Unlock()
		return false
	}
	if res == resultOK {
		d.updateLocked(rtt, true, isNative)
	} else {
		d.updateLocked(0, false, isNative)
		d.FragNeeded = res == resultFragNeeded
	}
	d.mu.Unlock()
	signalUpdate()
	return true
}

// resetForProbe is SetProbe's reset: besides what ResetStats clears, it sets the epoch to the new config's generation
// so in-flight results from the old config are invalidated; a session built from the new config that sends before the reset is also rejected
// until the reset happens, then accepted.
//
// The epoch only moves forward: if gen is not greater than the current epoch it does nothing and returns false. With interleaved SetProbe calls
// the reset for an older generation may arrive after a newer one; setting the epoch back would make record drop every result from the session
// the worker built for the newer generation, leaving the target stuck at SNT 0 (issue #40).
func (d *Device) resetForProbe(gen uint64) bool {
	d.mu.Lock()
	if gen <= d.probeEpoch {
		d.mu.Unlock()
		return false
	}
	d.probeEpoch = gen
	d.resetLocked()
	d.mu.Unlock()
	signalUpdate()
	return true
}

// setName fills in the display name from a reverse lookup; a name given in the config is not overwritten.
func (d *Device) setName(name string) {
	d.mu.Lock()
	if d.Name == "" {
		d.Name = name
	}
	d.mu.Unlock()
	signalUpdate()
}

// setResolved records the target's address (configured ip, initial resolution, or a changed re-resolution) and clears DNSFail.
// Stats are not reset (see followAddress).
func (d *Device) setResolved(ip string) {
	d.mu.Lock()
	d.IP, d.DNSFail = ip, false
	if d.Snt == 0 {
		d.Loading = true // no result yet: show the spinner while waiting for the first reply
	}
	d.mu.Unlock()
	signalUpdate()
}

// setDNSFail marks name resolution as failed; the address is cleared and the UI shows unresolved.
func (d *Device) setDNSFail() {
	d.mu.Lock()
	d.IP, d.DNSFail, d.Loading = "", true, false
	d.mu.Unlock()
	signalUpdate()
}

// ResetStats clears statistics and history (loss, SNT, RTT, average, jitter, HISTORY),
// keeping name, address and probe-path state, for the UI's reset.
// A probe still awaiting its reply at reset time is counted in the new stats when it settles (at most one per target);
// a deliberate trade-off so the two ping paths needn't know about resets.
func (d *Device) ResetStats() {
	d.mu.Lock()
	d.resetLocked()
	d.mu.Unlock()
	signalUpdate()
}

// resetLocked is the body of ResetStats; the caller must hold the write lock on mu.
func (d *Device) resetLocked() {
	d.Loss, d.Snt, d.LossRate = 0, 0, 0
	d.LastRTT, d.LastOK, d.FragNeeded = 0, false, false
	d.Window, d.WindowSum, d.AvgRTT = nil, 0, 0
	d.JitWindow, d.JitSum, d.Jitter = nil, 0, 0
	d.prevRTT, d.prevOK = 0, false
	d.History, d.HistIdx, d.HistCount = [HistSize]Heartbeat{}, 0, 0
	d.PathErr = PathOK
}

// UpdateStats is the only place the native and fallback ping paths write results,
// so loss, average and jitter follow the same rules in both.
//
// Jitter is the mean absolute difference between RTTs of adjacent successful probes;
// pairs are not formed across a loss.
func (d *Device) UpdateStats(rtt float64, success bool, isNative bool) {
	d.mu.Lock()
	d.updateLocked(rtt, success, isNative)
	d.mu.Unlock()
	signalUpdate()
}

// updateLocked is the body of UpdateStats; the caller must hold the write lock on mu and call signalUpdate after unlocking.
func (d *Device) updateLocked(rtt float64, success bool, isNative bool) {
	d.Native = isNative
	d.Loading = false
	d.FragNeeded = false
	if success {
		d.PathErr = PathOK
	}

	d.Snt++
	d.LastOK = success
	if !success {
		d.Loss++
		d.prevOK = false
	} else {
		d.LastRTT = rtt

		if len(d.Window) >= WindowSize {
			d.WindowSum -= d.Window[0]
			d.Window = d.Window[1:]
		}
		d.Window = append(d.Window, rtt)
		d.WindowSum += rtt
		d.AvgRTT = d.WindowSum / float64(len(d.Window))

		if d.prevOK {
			diff := math.Abs(rtt - d.prevRTT)
			if len(d.JitWindow) >= WindowSize {
				d.JitSum -= d.JitWindow[0]
				d.JitWindow = d.JitWindow[1:]
			}
			d.JitWindow = append(d.JitWindow, diff)
			d.JitSum += diff
			d.Jitter = d.JitSum / float64(len(d.JitWindow))
		}
		d.prevRTT, d.prevOK = rtt, true
	}
	d.LossRate = float64(d.Loss) * 100.0 / float64(d.Snt)

	d.History[d.HistIdx] = Heartbeat{RTT: rtt, Success: success}
	d.HistIdx = (d.HistIdx + 1) % HistSize
	if d.HistCount < HistSize {
		d.HistCount++
	}
}

// Snapshot is a read-only copy of a Device at one instant, for rendering.
type Snapshot struct {
	Name, IP                          string
	Loading, Native, DNSFail, LastOK  bool
	FragNeeded                        bool // latest failure was "needs fragmentation but DF set"
	HasRTT, HasJitter                 bool // has a successful RTT / has an adjacent successful pair
	LossRate, LastRTT, AvgRTT, Jitter float64
	Snt, Loss, HistCount, HistIdx     int
	History                           [HistSize]Heartbeat
	PathErr                           PathErr
}

// Snapshot copies the current stats under the read lock, for rendering.
func (d *Device) Snapshot() Snapshot {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return Snapshot{
		Name:       d.Name,
		IP:         d.IP,
		Loading:    d.Loading,
		Native:     d.Native,
		DNSFail:    d.DNSFail,
		LastOK:     d.LastOK,
		FragNeeded: d.FragNeeded,
		PathErr:    d.PathErr,
		HasRTT:     len(d.Window) > 0,
		HasJitter:  len(d.JitWindow) > 0,
		LossRate:   d.LossRate,
		LastRTT:    d.LastRTT,
		AvgRTT:     d.AvgRTT,
		Jitter:     d.Jitter,
		Snt:        d.Snt,
		Loss:       d.Loss,
		HistCount:  d.HistCount,
		HistIdx:    d.HistIdx,
		History:    d.History,
	}
}

// WindowLossRate returns the loss rate (percent) over the last WindowSize settled probes;
// 0 when there are none. It reads History, so HistSize must be at least WindowSize.
func (s Snapshot) WindowLossRate() float64 {
	n := min(s.HistCount, WindowSize)
	if n == 0 {
		return 0
	}
	lost := 0
	for j := 1; j <= n; j++ {
		if !s.Recent(j).Success {
			lost++
		}
	}
	return float64(lost) * 100 / float64(n)
}

// Recent returns the j-th most recent history entry (j=1 is the newest).
func (s Snapshot) Recent(j int) Heartbeat {
	return s.History[(s.HistIdx-j+HistSize)%HistSize]
}

// ---------------------------------------------------------
// Data-change notification: multiple updates coalesce into one, so the UI redraws on demand.
// ---------------------------------------------------------

var updateCh = make(chan struct{}, 1)

func signalUpdate() {
	select {
	case updateCh <- struct{}{}:
	default:
	}
}

// Updates is readable after any Device data change; it does not guarantee one message per change.
func Updates() <-chan struct{} {
	return updateCh
}
