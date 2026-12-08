package monitor

import (
	"math"
	"sync"
)

// 歷史與統計視窗的大小
const (
	HistSize   = 100 // sparkline 歷史筆數
	WindowSize = 50  // AvgRTT、Jitter 與 WindowLossRate 的滑動視窗大小
)

// 編譯期檢查 HistSize >= WindowSize（否則陣列長度為負，無法編譯）；WindowLossRate 依賴此條件
var _ [HistSize - WindowSize]struct{}

// Heartbeat 是一次已結算的探測；如何畫成 sparkline 由 UI 決定
type Heartbeat struct {
	RTT     float64 // 毫秒；Success 為 false 時無意義
	Success bool
}

// Device 是一個監控目標（或分隔列）：YAML 設定欄位加上 worker 寫入的統計，
// 統計欄位一律經 mu 存取，畫面透過 Snapshot 讀取
type Device struct {
	mu   sync.RWMutex // 讀寫鎖，分離「資料更新」與「畫面渲染」
	Name string       `yaml:"name"`
	IP   string       `yaml:"ip"`
	Host string       `yaml:"host"` // 要解析的主機名稱；有它時 Name 只當顯示名稱，與 IP 擇一

	isSep bool // 分隔列；由 LoadConfig 在 worker 啟動前設定，之後不再變動

	Loss     int
	Snt      int // 已結算（成功或逾時）的探測數，也是 LossRate 的分母
	LossRate float64

	LastRTT float64 // 最近一次「成功」的 RTT
	LastOK  bool    // 最近一次探測是否成功

	Window    []float64 // 最近 WindowSize 筆成功 RTT
	WindowSum float64   // 增量維護，AvgRTT 為 O(1)
	AvgRTT    float64

	JitWindow []float64 // 最近 WindowSize 筆相鄰成功 RTT 差值
	JitSum    float64
	Jitter    float64
	prevRTT   float64
	prevOK    bool

	History   [HistSize]Heartbeat
	HistIdx   int
	HistCount int

	Loading bool
	Native  bool
	DNSFail bool

	FragNeeded bool // 最近一次探測因 DF 且封包過大而失敗（需要分段）
}

// IsSeparator 不需加鎖：isSep 只在 worker 啟動前寫入
func (d *Device) IsSeparator() bool {
	return d.isSep
}

// RecordFragNeeded 記錄一次「需要分段但設了 DF」的失敗：計為丟包，並標記 FragNeeded，
// 讓畫面顯示 FRAG 而不是 FAIL。下一次 UpdateStats 會清除標記。
func (d *Device) RecordFragNeeded(isNative bool) {
	d.UpdateStats(0, false, isNative)
	d.mu.Lock()
	d.FragNeeded = true
	d.mu.Unlock()
	signalUpdate()
}

// ResetStats 清除統計與歷史（丟包、SNT、RTT、平均、jitter、HISTORY），
// 保留名稱、位址與探測路徑等狀態，供畫面的「重設」使用。
// 重設當下仍在等待回覆的探測之後結算時會計入新的統計（最多每個目標一筆），
// 這是刻意的取捨：不必讓兩條 ping 路徑知道重設這件事。
func (d *Device) ResetStats() {
	d.mu.Lock()
	d.Loss, d.Snt, d.LossRate = 0, 0, 0
	d.LastRTT, d.LastOK, d.FragNeeded = 0, false, false
	d.Window, d.WindowSum, d.AvgRTT = nil, 0, 0
	d.JitWindow, d.JitSum, d.Jitter = nil, 0, 0
	d.prevRTT, d.prevOK = 0, false
	d.History, d.HistIdx, d.HistCount = [HistSize]Heartbeat{}, 0, 0
	d.mu.Unlock()
	signalUpdate()
}

// UpdateStats 是 native 與 fallback 兩條 ping 路徑唯一的結果寫入點，
// 確保兩者的丟包、平均與 jitter 規則一致。
//
// jitter 定義為「相鄰兩次成功探測 RTT 差值的平均絕對值」；
// 中間有丟包時不跨越配對。
func (d *Device) UpdateStats(rtt float64, success bool, isNative bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.Native = isNative
	d.Loading = false
	d.FragNeeded = false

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

	signalUpdate()
}

// Snapshot 是 Device 在某一刻的唯讀複本，供畫面渲染使用
type Snapshot struct {
	Name, IP                          string
	Loading, Native, DNSFail, LastOK  bool
	FragNeeded                        bool // 最近一次失敗是「需要分段但設了 DF」
	HasRTT, HasJitter                 bool // 有成功 RTT／有相鄰成功配對
	LossRate, LastRTT, AvgRTT, Jitter float64
	Snt, Loss, HistCount, HistIdx     int
	History                           [HistSize]Heartbeat
}

// Snapshot 在讀鎖下複製目前的統計，供畫面渲染使用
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

// WindowLossRate 回傳最近 WindowSize 筆已結算探測的丟包率（百分比）；
// 尚無探測時為 0。資料取自 History，因此 HistSize 必須不小於 WindowSize。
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

// Recent 回傳倒數第 j 筆歷史（j=1 為最新）
func (s Snapshot) Recent(j int) Heartbeat {
	return s.History[(s.HistIdx-j+HistSize)%HistSize]
}

// ---------------------------------------------------------
// 資料變更通知：多次更新合併成一次，供 UI 按需重繪
// ---------------------------------------------------------

var updateCh = make(chan struct{}, 1)

func signalUpdate() {
	select {
	case updateCh <- struct{}{}:
	default:
	}
}

// Updates 在任何 Device 資料變更後可讀；不保證每次變更各一則
func Updates() <-chan struct{} {
	return updateCh
}
