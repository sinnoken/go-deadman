// Native ICMP path: echo sessions, probe tracking and runNative.

package monitor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"runtime"
	"syscall"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// ---------------------------------------------------------
// Native: a continuous ICMP session; each probe is settled by sequence number.
// ---------------------------------------------------------

// echoSession abstracts the native ICMP implementation so the worker loop can be tested with a fake.
// Run keeps sending until Stop or an error; the matching handler is called on every send and reply.
type echoSession interface {
	Run() error
	Stop()
}

// echoHandlers are the session's event callbacks; for a given sequence number onSend comes first,
// then at most one onRecv or onFragNeeded (no report before the timeout means loss).
type echoHandlers struct {
	onSend       func(seq int)
	onRecv       func(seq int, rtt time.Duration)
	onFragNeeded func(seq int) // DF set and the packet needs fragmentation (local MTU or router report)
}

// newEchoSession is replaceable in tests. Windows (icmp_windows.go) and macOS (icmp_darwin.go)
// swap in their own implementations at init, falling back to pro-bing when needed.
var newEchoSession = newProBingSession

// proBingDF says whether pro-bing can set DF: v0.9.1 implements it on Linux only; elsewhere Run returns
// ErrDFNotSupported. IPv4 DF on Windows and macOS bypasses pro-bing (their own sessions set it),
// so only other systems (e.g. FreeBSD) reach errDFUnsupported. Replaceable in tests.
var proBingDF = runtime.GOOS == "linux"

// errDFUnsupported means the native path can't set DF; the worker switches to a system ping that supports DF
// instead of silently sending packets that may be fragmented.
var errDFUnsupported = errors.New("native ICMP cannot set DF on this platform; using system ping")

func newProBingSession(addr netip.Addr, interval time.Duration, opts ProbeOptions, h echoHandlers) (echoSession, error) {
	df := effectiveDF(addr, opts)
	if df && !proBingDF {
		return nil, errDFUnsupported
	}
	p, err := probing.NewPinger(addr.String())
	if err != nil {
		return nil, err
	}
	p.Count = -1
	p.Interval = interval
	p.Size = opts.Size
	p.SetDoNotFragment(df)
	p.RecordRtts = false // avoid unbounded RTT array growth in infinite mode
	p.SetPrivileged(runtime.GOOS == "windows")
	p.SetLogger(probing.NoopLogger{}) // the default logger writes to stderr and would corrupt the TUI
	p.OnSend = func(pkt *probing.Packet) { h.onSend(pkt.Seq) }
	p.OnRecv = func(pkt *probing.Packet) { h.onRecv(pkt.Seq, pkt.Rtt) }
	// A failed send also counts as a probe: it is recorded as sent first, then settled as loss on timeout;
	// with DF set, an EMSGSIZE from the kernel (packet larger than the local or known path MTU) settles immediately as needs-fragmentation.
	// pro-bing v0.9.1 doesn't advance the sequence number after a failed send and resends with the same one next round; probeTracker.sent handles it (issue #17).
	// If the very first packet fails, pro-bing's Run ends and the worker switches to the system ping (which also supports DF), retrying native later.
	p.OnSendError = func(pkt *probing.Packet, err error) {
		h.onSend(pkt.Seq)
		if df && errors.Is(err, syscall.EMSGSIZE) {
			h.onFragNeeded(pkt.Seq)
		}
	}
	return p, nil
}

// probeTracker tracks in-flight probes by sequence number so each is settled at most once:
// a reply first is success, a timeout is loss, and a reply after the timeout is dropped.
// Keyed by a map, so the wrap at 65535 doesn't matter.
//
// pro-bing v0.9.1 doesn't advance the sequence number after a failed send (OnSendError) and resends with the same one next round (issue #17).
// Merely overwriting the send time would restart that sequence's timer every round during an outage, so it never times out, the UI sticks at the last RTT,
// and no loss is recorded. So when the same sequence is sent again and the previous one is still in flight, it is recorded as loss at once and the timer restarts.
// A duplicate within resendGap of the previous send (pro-bing retrying at once within a round on ENOBUFS, or fail then succeed)
// is still the same probe and keeps the original send time.
type probeTracker struct {
	pending   map[int]time.Time
	resendGap time.Duration
}

// newProbeTracker creates a tracker; resendGap is usually half the interval.
func newProbeTracker(resendGap time.Duration) *probeTracker {
	return &probeTracker{pending: make(map[int]time.Time), resendGap: resendGap}
}

// sent records that sequence seq was sent at at; true means the previous probe with the same sequence is still in flight and must be recorded as one loss.
func (t *probeTracker) sent(seq int, at time.Time) bool {
	prev, ok := t.pending[seq]
	if ok && at.Sub(prev) < t.resendGap {
		return false // a retry of the same probe keeps the original send time
	}
	t.pending[seq] = at
	return ok
}

// recv returns whether the sequence is still in flight (true means settle it, whether success or needs-fragmentation).
func (t *probeTracker) recv(seq int) bool {
	if _, ok := t.pending[seq]; !ok {
		return false
	}
	delete(t.pending, seq)
	return true
}

// expire removes timed-out in-flight probes and returns how many to record as loss.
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
	at   time.Time // send time of evSend, taken in the callback so it is unaffected by queueing in the channel
}

// nativeExit is why runNative returned.
type nativeExit int

const (
	nativeCanceled    nativeExit = iota // ctx cancelled
	nativeChanged                       // probe config changed; restart with the new config
	nativeUnavailable                   // native is permanently unusable (can't create a session or open a socket); use fallback, no retry
	nativeFailed                        // native failed transiently (e.g. the first packet can't be sent); use fallback and retry later
)

// permanentNativeError says whether a Run error means native is permanently unusable: the ICMP socket can't be opened
// (e.g. Linux outside ping_group_range, Windows IPv6 without administrator rights). x/net/icmp datagram socket failures are the socket's *os.SyscallError,
// raw socket failures are listen's *net.OpError.
// Other errors (e.g. the first packet can't be sent while the network isn't up) are transient and retried later.
func permanentNativeError(err error) bool {
	var se *os.SyscallError
	if errors.As(err, &se) && se.Syscall == "socket" {
		return true
	}
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "listen"
}

// runNative runs one session with the current probe config and interval until ctx is cancelled, the config or interval changes, or the session
// becomes unusable.
//
// On a change it stops the session: replies arriving between Stop and Run's return are settled normally, other in-flight probes are simply dropped,
// neither sent nor lost. The stopped session can't receive their replies, so recording loss would invent loss;
// and SNT counts settled probes only, so dropping doesn't distort stats, it just loses a few samples at the moment of change.
//   - SetProbe: stats are reset and the epoch bumped, so results from the old session are dropped by record on epoch mismatch even if settled.
//   - SetInterval: epoch unchanged and stats kept; everything settled before the change stays and the new session's results accumulate on top.
func (w worker) runNative(ctx context.Context, addr netip.Addr) nativeExit {
	d := w.d
	// opts, interval and epoch come from one snapshot (see probeSnapshot)
	cur := w.probe.snapshot()
	opts, epoch, interval := cur.opts, cur.gen, cur.interval
	if cur.changed() {
		return nativeChanged
	}

	// sends and replies share one channel, so sent is always handled before its recv
	events := make(chan probeEvent, 100)
	sess, err := newEchoSession(addr, interval, opts, echoHandlers{
		onSend: func(seq int) { events <- probeEvent{seq: seq, kind: evSend, at: time.Now()} },
		onRecv: func(seq int, rtt time.Duration) {
			events <- probeEvent{seq: seq, kind: evRecv, rtt: float64(rtt) / float64(time.Millisecond)}
		},
		onFragNeeded: func(seq int) { events <- probeEvent{seq: seq, kind: evFrag} },
	})
	if err != nil {
		d.setPathErr(epoch, classifyPathErr(err))
		return nativeUnavailable
	}

	// Run returning (whatever the error) only means the session stopped; the caller decides whether we stopped it or native is unavailable.
	// runErr is written before close(runDone) and read only after receiving runDone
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
			d.setPathErr(epoch, PathOK) // native sends again, so an earlier path error is stale
			if tracker.sent(ev.seq, ev.at) {
				d.record(epoch, resultLoss, 0, true) // same sequence resent (the previous send failed)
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
	// stop stops the session and keeps draining events so Run can't block on a handler. Replies arriving while draining are settled normally
	// (record drops them if the epoch changed); probes still in flight after Run returns are dropped, not counted as loss.
	stop := func() {
		sess.Stop()
		for {
			select {
			case <-runDone:
				// Run has returned, so no new events come; select may have picked runDone first, so settle what remains in the buffer too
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
	// keep a valid check period when the interval or timeout is abnormal (non-positive); NewTicker panics on 0
	ticker := time.NewTicker(max(min(interval, timeout)/2, time.Millisecond))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			stop()
			return nativeCanceled

		case <-cur.genCtx.Done():
			stop()
			return nativeChanged

		case <-cur.intervalChanged:
			stop()
			return nativeChanged

		case <-runDone:
			// in infinite mode, Run ending by itself means native is currently unusable
			// a transient failure is not shown: the fallback reports the real state
			if permanentNativeError(runErr) {
				d.setPathErr(epoch, classifyPathErr(runErr))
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

// isIPv4 reports whether addr is IPv4, including IPv4-mapped IPv6.
func isIPv4(addr netip.Addr) bool {
	return addr.Unmap().Is4()
}

// effectiveDF returns the DF to actually set: meaningful for IPv4 only. IPv6 routers never fragment,
// and macOS -D and Windows -f support IPv4 only, so IPv6 ignores DF.
func effectiveDF(addr netip.Addr, o ProbeOptions) bool {
	return o.DF && isIPv4(addr)
}
