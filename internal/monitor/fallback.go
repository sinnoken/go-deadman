// Fallback path: the system ping command and parsing its output.

package monitor

import (
	"bytes"
	"context"
	"errors"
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
// Fallback: without ICMP privileges, call the system ping while keeping custom jitter.
// ---------------------------------------------------------

// pingArgs builds the system ping arguments. The size is always explicit (Windows defaults to 32, unlike DefaultSize);
// DF is set for IPv4 only (see effectiveDF).
//   - Windows: -l size, -f don't fragment
//   - macOS: -s size, -D don't fragment; IPv6 uses ping6 (see pingName) with only -c and -s
//   - Linux: -s size, -M do don't fragment (iputils; busybox ping has no -M, so with DF it fails outright,
//     counted as loss)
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
			// ping6 has no timeout option (its -W/-t are node-information queries and must not be passed), and without a reply it takes about 10s to exit,
			// so systemPing's ctx timeout ends it; IPv6 never sets DF, so -D is omitted too
			return []string{"-c", "1", "-s", size, ip}
		}
		// macOS -W is in milliseconds but only bounds the wait for a reply, not the wait before exit (about 2s measured);
		// -t (seconds) bounds the total time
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

// pingName returns the system ping executable. macOS ping supports IPv4 only (ping ::1 prints
// "cannot resolve ::1: Unknown host"), so IPv6 needs ping6; elsewhere ping handles both.
func pingName(goos string, addr netip.Addr) string {
	if goos == "darwin" && !isIPv4(addr) {
		return "ping6"
	}
	return "ping"
}

// runPing runs the system ping once and returns its output; replaceable in tests. The error is set only when ping could not
// run at all (not found, not executable); a nonzero exit (no reply) is normal and not an error.
var runPing = systemPing

// systemPing is runPing's real implementation. Output is in the system locale's encoding (the Windows console code page,
// e.g. CP950, CP936) and is passed to parsePing undecoded. stderr is collected too,
// since local errors like "Message too long" go to stderr on macOS/Linux.
func systemPing(ctx context.Context, addr netip.Addr, timeout time.Duration, opts ProbeOptions) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout+500*time.Millisecond)
	defer cancel()
	// #nosec G204 -- the address is a parsed netip.Addr; the binary name (ping/ping6) and other args are generated
	cmd := exec.CommandContext(cctx, pingName(runtime.GOOS, addr), pingArgs(runtime.GOOS, addr, timeout, opts)...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) || cctx.Err() != nil {
		err = nil // ping ran; exit status or our own timeout only means no reply
	}
	return out.String(), err
}

// fallbackExit is why fallbackWorker returned.
type fallbackExit int

const (
	fallbackCanceled    fallbackExit = iota // ctx cancelled
	fallbackChanged                         // probe config changed; restart with the new config
	fallbackRetryNative                     // time to retry native
)

// fallbackWorker probes one at a time with the system ping. fallbackChanged means the probe config changed (the caller restarts with the new
// config) and fallbackCanceled means ctx was cancelled. On a config change the in-flight system ping is cancelled and its result not counted.
//
// With retry > 0, once retry has elapsed since entry it returns fallbackRetryNative at the start of the next round, before sending,
// so deviceWorker retries native; it never interrupts an in-flight ping or wait, so it is at most one interval late. retry 0 means no retry.
//
// On an interval-only change (SetInterval) it does not return: the in-flight ping completes and is counted (epoch unchanged),
// later rounds use the new interval for the timeout; while waiting for the next round the remaining wait is recomputed from this round's start.
func (w worker) fallbackWorker(ctx context.Context, addr netip.Addr, retry time.Duration) fallbackExit {
	d, probe := w.d, w.probe
	first := probe.snapshot() // same as runNative: opts, interval and epoch come from one version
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
		// opts changes only together with gen, so each round just fetches the new interval. If gen changes after this,
		// pingUntilChanged cancels the ping and the check below returns true
		timeout := opts.timeoutFor(probe.currentInterval())
		start := time.Now()

		d.mu.Lock()
		d.Loading = true
		d.mu.Unlock()
		signalUpdate()

		out, perr := pingUntilChanged(ctx, first.genCtx, addr, timeout, opts)
		if ctx.Err() != nil {
			return fallbackCanceled
		}
		if first.genCtx.Err() != nil {
			return fallbackChanged
		}
		res, rtt := parsePing(out, df)
		// ping ran (or could not): either way this supersedes any earlier native error
		d.setPathErr(epoch, fallbackPathErr(perr, out, res))
		// system ping's -W/-w have only coarse second or millisecond units; a reply arriving after the timeout counts as loss, as in native
		if res == resultOK && rtt > float64(timeout)/float64(time.Millisecond) {
			res, rtt = resultLoss, 0
		}
		d.record(epoch, res, rtt, false)

		// #nosec G404 -- only used to stagger timing, not security-sensitive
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
func pingUntilChanged(ctx, genCtx context.Context, addr netip.Addr, timeout time.Duration, opts ProbeOptions) (string, error) {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(genCtx, cancel)
	defer stop()
	return runPing(pctx, addr, timeout, opts)
}

// fragPattern matches the system ping's "needs fragmentation but DF set" messages (ASCII only, same reason as rttPattern):
//   - Linux iputils: "Frag needed and DF set (mtu = 1400)" (router report),
//     "ping: local error: message too long, mtu=1500" (exceeds the locally known MTU)
//   - macOS: "ping: sendto: Message too long", "frag needed and DF set"
//   - Windows, English: "Packet needs to be fragmented but DF set."
//
// Other Windows locales are non-ASCII and won't match in the console code page, so they count only as loss;
// but Windows IPv4 normally takes IcmpSendEcho (native) and detects IP_PACKET_TOO_BIG, bypassing this.
var fragPattern = regexp.MustCompile(`(?i)frag(mentation)? needed|message too long|needs to be fragmented|\bmtu\s*=`)

// parsePing classifies system ping output as success (with RTT), needs-fragmentation, or loss.
// An RTT always means success (same as parseRTT); without an RTT, the fragmentation message counts as needs-fragmentation only when DF is set:
// without DF, "Message too long" means the packet exceeds the system limit (e.g. about 8 KB for unprivileged macOS),
// not a path MTU problem, so it is loss.
func parsePing(out string, df bool) (probeResult, float64) {
	if rtt, ok := parseRTT(out); ok {
		return resultOK, rtt
	}
	if df && fragPattern.MatchString(out) {
		return resultFragNeeded, 0
	}
	return resultLoss, 0
}

// permPattern matches the system ping's permission failures ("socket: Operation not permitted" on Linux,
// "Permission denied" elsewhere); ping then exits non-zero, which systemPing reports as a plain no-reply.
var permPattern = regexp.MustCompile(`(?i)operation not permitted|permission denied`)

// fallbackPathErr is the path error after one system ping: the start error if any, else no permission when a probe without a reply
// printed a permission failure. A reply always clears it.
func fallbackPathErr(perr error, out string, res probeResult) PathErr {
	if perr != nil {
		return classifyPathErr(perr)
	}
	if res != resultOK && permPattern.MatchString(out) {
		return PathNoPermission
	}
	return PathOK
}

// rttPattern matches "=N ms" or "<N ms" in system ping output; group 1 is the whitespace after =/<, group 2 the number.
//
// It does not match locale keywords (the word for "time" in each language) because Windows ping.exe writes in the console code page
// (CP950, CP936, CP932, CP949, CP437, ...), not UTF-8, so non-English keywords would never match.
// These code pages are ASCII-compatible, and the second byte of a double-byte character is always >= 0x40 but never =, <, a digit,
// whitespace or newline; ms directly follows a digit or space, so it can't be part of a double-byte character either. ASCII-only
// matching is therefore independent of locale and encoding. The decimal separator may be a comma (some locales); ms is case-insensitive.
var rttPattern = regexp.MustCompile(`(?i)[=<](\s*)([0-9]+(?:[.,][0-9]+)?)\s*ms`)

// parseRTT extracts the RTT (ms) from system ping output; "<1ms" counts as 1.
//
// It scans lines for the first one with exactly one rttPattern match that satisfies either:
//   - contains TTL= (case-insensitive): IPv4 reply lines in every locale and system have it, and the bytes=32, TTL=117 before =N
//     carry no ms, so the RTT is the only =N ms on the line;
//   - no whitespace between =/< and the digits: Windows IPv6 reply lines (Reply from ::1: time<1ms) and macOS
//     IPv6 replies (hlim=64 time=0.067 ms) have no TTL and rely on this.
//
// So these lines are never taken as an RTT: the Windows statistics line "Minimum = 0ms, Maximum = 0ms, ..."
// (three values on one line, with whitespace after =; also printed for destination-unreachable output), Linux
// "time 0ms" (no =), "rtt min/avg/max/mdev = a/b/c/d ms" and macOS "round-trip ..."
// (digits followed by / rather than ms). Replies without an RTT (Destination host unreachable, TTL expired,
// timeout) are failures.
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

// hasTTL reports whether the line contains TTL= (case-insensitive); ASCII only, unaffected by the code page.
func hasTTL(line string) bool {
	for i := 0; i+4 <= len(line); i++ {
		if strings.EqualFold(line[i:i+4], "ttl=") {
			return true
		}
	}
	return false
}
