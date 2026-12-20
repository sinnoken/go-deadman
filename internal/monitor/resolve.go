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
// DNS 解析：名稱解析失敗時以退避方式持續重試
// ---------------------------------------------------------

// 可於測試替換
var (
	dnsRetryMin = 5 * time.Second
	dnsRetryMax = 60 * time.Second

	lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return net.DefaultResolver.LookupIP(ctx, "ip", host)
	}
	lookupAddr = net.DefaultResolver.LookupAddr
)

// preferIPv4 從解析結果挑第一個 IPv4，沒有才用第一筆。
// IPv6 在 Windows 一般權限下沒有 native 路徑（只能退回系統 ping），且不少網路沒有 IPv6，
// 所以名稱解析的目標優先走 IPv4；要測 IPv6 請在設定中直接寫 IPv6 位址。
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

// reverseLookupTimeout 是反解補名稱的上限。不少網路對私有網段的 PTR 查詢不回應，
// 系統解析器要等很久才放棄；反解只影響顯示名稱，不值得等那麼久
const reverseLookupTimeout = 2 * time.Second

// dnsRefresh 是名稱解析的目標（host 或只寫 name）重新解析的間隔；可於測試替換。
// 服務類目標靠 DNS 挑最近的節點，CDN／anycast 的紀錄在長時間執行中可能改變（issue #22）。
var dnsRefresh = 5 * time.Minute

// fillNameByPTR 以反解取得只寫 ip 的目標的顯示名稱；失敗或逾時（reverseLookupTimeout）時用 IP 本身。
// 反解期間名稱為空，畫面顯示 resolving...，探測則已照常進行。
func fillNameByPTR(ctx context.Context, d *Device, ip string) {
	lctx, cancel := context.WithTimeout(ctx, reverseLookupTimeout)
	defer cancel()
	name := ip
	if names, err := lookupAddr(lctx, ip); err == nil && len(names) > 0 {
		name = strings.TrimSuffix(names[0], ".")
	}
	d.setName(name)
}

// resolveUntilOK 解析 host 直到成功，回傳優先的位址；失敗時標記 DNSFail 並以退避重試。
// ctx 取消時回傳 false。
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

// followAddress 以 run 探測 addr，同時每 dnsRefresh 重新解析 host；優先位址改變時，取消 run、
// 更新 ADDRESS，再以 run 探測新位址（deviceWorker 會先錯開再建立 session）。
//
// 換位址時統計不重設、epoch 不變：同一個服務換了節點仍是同一個目標，RTT 的變化本身就是
// 使用者想看到的；舊 session 停止時仍在途的探測依 runNative／fallbackWorker 的規則丟棄或計入。
// 重新解析失敗或沒有結果時繼續探測原本的位址，不標記 DNSFail（位址仍可能有效），下一輪再試。
// run 只在 ctx 取消時返回；ctx 取消後 followAddress 等 run 結束才返回。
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

// waitAddressChange 每 dnsRefresh 重新解析 host，直到目前的 addr 不在答案中時回傳新的優先位址
// （解析器會輪替多筆 A 記錄，只是順序變動不算位址改變）；
// ctx 取消時回傳零值 netip.Addr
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
		return addrOf(preferIPv4(ips))
	}
}
