// Per-target worker loop: staggering, native/fallback switching and round timing.

package monitor

import (
	"context"
	"math/rand"
	"net/netip"
	"sync"
	"time"
)

// probeTimeout is the per-probe timeout when none is set: clamp(interval, 1s, 5s), shared by native and fallback.
func probeTimeout(interval time.Duration) time.Duration {
	return min(max(interval, time.Second), 5*time.Second)
}

// sleepCtx waits d; returns false if ctx is cancelled first.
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

// randOffset staggers targets' send times.
func randOffset(interval time.Duration) time.Duration {
	// #nosec G404 -- only used to stagger timing, not security-sensitive
	return time.Duration(rand.Float64() * float64(interval))
}

// staggerDelay returns a stagger delay in [0, bound); replaceable in tests (called concurrently from many worker goroutines).
var staggerDelay = randOffset

// staggerBound caps the stagger: min(interval, 1s). Staggering over a full 5-minute interval would delay the first result by 5 minutes.
func staggerBound(interval time.Duration) time.Duration {
	return min(interval, time.Second)
}

// staggerWait waits a random delay (up to staggerBound(current interval)) before (re)creating a probe session,
// so targets don't send at the same instant: at start, and when a config change (SetInterval, SetProbe) rebuilds all workers at once.
// Otherwise every new session sends its first probe immediately, and the burst can be dropped by ICMP rate-limiting routers, showing as false loss.
//
// If the config changes again while waiting, the delay is redrawn with the latest interval, so holding i/p doesn't send an extra probe per keypress.
// Returns false immediately on ctx cancel.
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

// runDevice is one target's worker: it fills in the address or name, then hands off to deviceWorker until ctx is cancelled.
//   - ip only: probing starts at once; fillNameByPTR reverse-resolves the name in another goroutine without delaying the first probe.
//   - host or name only: probing starts after a successful resolve (retrying with backoff on failure), then re-resolves every dnsRefresh;
//     when the current address is absent from the answer (rotation doesn't count) it probes the new preferred address (preferIPv4); see followAddress.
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
		// system ping rejects the ::ffff: form
		addr = addr.Unmap()
		d.setResolved(ip) // address known: mark as waiting for the first reply (LoadConfig also sets it; Devices built without it rely on this)
		if name == "" {
			// wait for the lookup so Config.Start's wait covers it; it has ctx and a timeout, so at most reverseLookupTimeout extra
			var wg sync.WaitGroup
			wg.Go(func() { fillNameByPTR(ctx, d, ip) })
			defer wg.Wait()
		}
		w.deviceWorker(ctx, addr)
		return
	}

	if host == "" {
		host = name // with name only, the name itself is the host to resolve
	}
	addr, ok := resolveUntilOK(ctx, d, host)
	if !ok {
		return
	}
	followAddress(ctx, d, host, addr, w.deviceWorker)
}

// deviceWorker tries native first and falls back to the system ping. When the probe config (SetProbe) changes,
// both paths end the current session and return here to restart with the new config; fallback also retries native first,
// since the new config may make native usable again (e.g. turning off DF on FreeBSD, where pro-bing doesn't support DF).
// On an interval-only change (SetInterval) native likewise returns here to rebuild the session, while fallback stays put
// and uses the new interval from the next round (the interval doesn't affect whether native works).
// Before the first start and every rebuild it staggers via staggerWait so targets don't all send at once.
//
// The interval is read from probe on every session build and every fallback round.
//
// When native fails transiently (nativeFailed, e.g. the network isn't up yet at boot, VPN reconnect or wake, so the first packet can't be sent),
// fallback runs a while then returns here to retry native, with the interval doubling from nativeRetryMin to nativeRetryMax (issue #18);
// long-term failures such as being unable to open a socket (nativeUnavailable) are not retried until the probe config changes.
func (w worker) deviceWorker(ctx context.Context, addr netip.Addr) {
	var retry time.Duration // how long before fallback retries native; 0 means no retry
	for {
		// stagger at start and before every rebuild (see staggerWait)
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
				retry = 0 // native ran normally for a while before stopping, so backoff restarts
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

// Backoff range for fallback retrying native after a transient failure; a retry only costs one socket and one packet.
const (
	nativeRetryMin = 30 * time.Second
	nativeRetryMax = 2 * time.Minute
)

// nextNativeRetry returns the next wait before retrying native: doubling from nativeRetryMin, capped at nativeRetryMax.
func nextNativeRetry(cur time.Duration) time.Duration {
	if cur < nativeRetryMin {
		return nativeRetryMin
	}
	return min(cur*2, nativeRetryMax)
}

type waitResult int

const (
	waitDone         waitResult = iota // wait finished; time to send the next probe
	waitCanceled                       // ctx cancelled
	waitProbeChanged                   // probe config (gen) changed
)

// waitNext waits until the next round: one interval from start (minus time the ping already took) times the jitter factor.
// If only the interval changes during the wait, the remaining time is recomputed with the new interval: shortening sends earlier,
// lengthening delays, without finishing the old interval (10s to 1s no longer stalls 10 more seconds).
//
// If shortening leaves this round already overdue, don't send immediately but wait staggerDelay(staggerBound(new interval)): targets' round starts
// were staggered, but going from 10s to 1s makes most of them overdue, and sending at once would burst at the moment of the change (same as staggerWait).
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
