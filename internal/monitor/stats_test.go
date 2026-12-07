package monitor

import (
	"math"
	"testing"
)

func TestUpdateStats(t *testing.T) {
	d := &Device{}
	for _, p := range []struct {
		rtt float64
		ok  bool
	}{{10, true}, {20, true}, {0, false}, {50, true}, {40, true}} {
		d.UpdateStats(p.rtt, p.ok, true)
	}

	if d.Snt != 5 || d.Loss != 1 || d.LossRate != 20 {
		t.Errorf("Snt/Loss/LossRate = %d/%d/%v", d.Snt, d.Loss, d.LossRate)
	}
	if d.AvgRTT != 30 {
		t.Errorf("AvgRTT = %v, want 30", d.AvgRTT)
	}
	// 只配對 10→20 與 50→40，不跨越中間的丟包（否則會含 |50-20|）
	if d.Jitter != 10 {
		t.Errorf("Jitter = %v, want 10", d.Jitter)
	}
	if !d.LastOK || d.LastRTT != 40 {
		t.Errorf("LastOK/LastRTT = %v/%v", d.LastOK, d.LastRTT)
	}

	d.UpdateStats(0, false, false)
	if d.LastOK || d.LastRTT != 40 || d.IsNative {
		t.Errorf("after failure LastOK/LastRTT/IsNative = %v/%v/%v", d.LastOK, d.LastRTT, d.IsNative)
	}
	if d.HistCount != 6 || d.History[(d.HistoryIdx-1+HistSize)%HistSize].Success {
		t.Errorf("history not updated: count=%d", d.HistCount)
	}
}

func TestUpdateStatsWindowSlides(t *testing.T) {
	d := &Device{}
	for i := 0; i < WindowSize+10; i++ {
		d.UpdateStats(float64(i%2)*10+5, true, true) // 5,15,5,15...
	}
	if len(d.Window) != WindowSize || len(d.JitWindow) != WindowSize {
		t.Fatalf("window sizes = %d/%d", len(d.Window), len(d.JitWindow))
	}
	if math.Abs(d.AvgRTT-10) > 1e-9 || math.Abs(d.Jitter-10) > 1e-9 {
		t.Errorf("AvgRTT/Jitter = %v/%v, want 10/10", d.AvgRTT, d.Jitter)
	}
}

func TestHistoryRecordsRTT(t *testing.T) {
	d := &Device{}
	d.UpdateStats(12.5, true, true)
	d.UpdateStats(0, false, true)
	s := d.Snapshot()
	if h := s.Recent(1); h.Success {
		t.Errorf("newest should be the loss: %+v", h)
	}
	if h := s.Recent(2); !h.Success || h.RTT != 12.5 {
		t.Errorf("older entry = %+v", h)
	}
}

func TestWindowLossRate(t *testing.T) {
	d := &Device{}
	if r := d.Snapshot().WindowLossRate(); r != 0 {
		t.Fatalf("empty device: %v", r)
	}
	// 前 50 筆全掉、後 50 筆全成功：累計 50%，最近 WindowSize 筆為 0%
	for i := 0; i < WindowSize; i++ {
		d.UpdateStats(0, false, true)
	}
	for i := 0; i < WindowSize; i++ {
		d.UpdateStats(10, true, true)
	}
	s := d.Snapshot()
	if s.LossRate != 50 || s.Loss != WindowSize || s.WindowLossRate() != 0 {
		t.Fatalf("total=%v loss=%d window=%v", s.LossRate, s.Loss, s.WindowLossRate())
	}
	d.UpdateStats(0, false, true)
	if r := d.Snapshot().WindowLossRate(); r != 100.0/WindowSize {
		t.Fatalf("one loss in window: %v", r)
	}

	// 未滿視窗時以實際筆數為分母
	d2 := &Device{}
	d2.UpdateStats(0, false, true)
	d2.UpdateStats(10, true, true)
	if r := d2.Snapshot().WindowLossRate(); r != 50 {
		t.Fatalf("partial window: %v", r)
	}
}
