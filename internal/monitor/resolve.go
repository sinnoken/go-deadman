// DNS resolution, periodic re-resolution and reverse lookup for targets.

package monitor

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// ---------------------------------------------------------
// DNS resolution: retry with backoff while name resolution fails.
// ---------------------------------------------------------

// replaceable in tests
var (
	dnsRetryMin = 5 * time.Second
	dnsRetryMax = 60 * time.Second

	lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return net.DefaultResolver.LookupIP(ctx, "ip", host)
	}
	lookupAddr = net.DefaultResolver.LookupAddr
)

// preferIPv4 picks the first IPv4 from the results, falling back to the first entry.
// IPv6 has no native path on Windows without elevation (only the system ping), and many networks lack IPv6,
// so resolved names prefer IPv4; to test IPv6 write the IPv6 address directly in the config.
func preferIPv4(ips []net.IP) net.IP {
	for _, ip := range ips {
		if ip.To4() != nil {
			return ip
		}
	}
	return ips[0]
}

// addrOf converts a resolver answer to netip.Addr. IPv4 comes back in 16-byte form, so it is
// unmapped to match net.IP.String ("192.0.2.1", not "::ffff:192.0.2.1").
func addrOf(ip net.IP) netip.Addr {
	a, _ := netip.AddrFromSlice(ip)
	return a.Unmap()
}

func nextBackoff(cur time.Duration) time.Duration {
	if cur < dnsRetryMin {
		return dnsRetryMin
	}
	return min(cur*2, dnsRetryMax)
}

// reverseLookupTimeout caps the reverse lookup used to fill in a name. Many networks don't answer PTR queries for private ranges,
// and the system resolver waits a long time to give up; the name is display-only, so it isn't worth waiting.
const reverseLookupTimeout = 2 * time.Second

// dnsRefresh is how often targets given by name (host or name only) are re-resolved; replaceable in tests.
// Service targets rely on DNS to pick the nearest node, and CDN/anycast records can change during a long run (issue #22).
var dnsRefresh = 5 * time.Minute

// fillNameByPTR fills the display name of an ip-only target by reverse lookup; on failure or timeout (reverseLookupTimeout) the IP itself is used.
// The name is empty meanwhile (the UI shows resolving...) and probing already runs.
func fillNameByPTR(ctx context.Context, d *Device, ip string) {
	lctx, cancel := context.WithTimeout(ctx, reverseLookupTimeout)
	defer cancel()
	name := ip
	if names, err := lookupAddr(lctx, ip); err == nil && len(names) > 0 {
		name = strings.TrimSuffix(names[0], ".")
	}
	d.setName(name)
}

// resolveUntilOK resolves host until it succeeds and returns the preferred address; on failure it sets DNSFail and retries with backoff.
// Returns false when ctx is cancelled.
func resolveUntilOK(ctx context.Context, d *Device, host string) (netip.Addr, bool) {
	var backoff time.Duration
	for {
		if ips, err := lookupIP(ctx, host); err == nil && len(ips) > 0 {
			addr := addrOf(preferIPv4(ips))
			d.setResolved(addr.String())
			return addr, true
		}
		d.setDNSFail()

		backoff = nextBackoff(backoff)
		if !sleepCtx(ctx, backoff) {
			return netip.Addr{}, false
		}
	}
}

// followAddress probes addr with run while re-resolving host every dnsRefresh; when the preferred address changes it cancels run,
// updates ADDRESS and runs again on the new address (deviceWorker staggers first, then creates the session).
//
// Stats are not reset and the epoch is unchanged on a switch: the same service on another node is still the same target, and the RTT change is
// exactly what the user wants to see; probes in flight when the old session stops are dropped or counted per the runNative/fallbackWorker rules.
// If re-resolution fails or returns nothing, keep probing the current address without setting DNSFail (it may still be valid) and retry next round.
// run returns only when ctx is cancelled; after cancellation followAddress waits for run to finish before returning.
func followAddress(ctx context.Context, d *Device, host string, addr netip.Addr, run func(ctx context.Context, addr netip.Addr)) {
	for {
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			run(rctx, addr)
		}()
		next := waitAddressChange(ctx, host, addr)
		cancel()
		<-done
		if !next.IsValid() {
			return
		}
		addr = next
		d.setResolved(addr.String())
	}
}

// waitAddressChange re-resolves host every dnsRefresh until the current addr is absent from the answer, then returns the new preferred address
// (resolvers rotate multiple A records; a mere reordering is not a change);
// returns the zero netip.Addr when ctx is cancelled.
func waitAddressChange(ctx context.Context, host string, addr netip.Addr) netip.Addr {
	for {
		if !sleepCtx(ctx, dnsRefresh) {
			return netip.Addr{}
		}
		ips, err := lookupIP(ctx, host)
		if err != nil || len(ips) == 0 {
			continue
		}
		if slices.ContainsFunc(ips, func(a net.IP) bool { return addrOf(a) == addr }) {
			continue
		}
		next := addrOf(preferIPv4(ips))
		if !next.IsValid() {
			continue // a malformed answer must not look like ctx cancellation
		}
		return next
	}
}
