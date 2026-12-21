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
	// only 10→20 and 50→40 are paired, not across the loss in between (otherwise |50-20| would be included)
	if d.Jitter != 10 {
		t.Errorf("Jitter = %v, want 10", d.Jitter)
	}
	if !d.LastOK || d.LastRTT != 40 {
		t.Errorf("LastOK/LastRTT = %v/%v", d.LastOK, d.LastRTT)
	}

	d.UpdateStats(0, false, false)
	if d.LastOK || d.LastRTT != 40 || d.Native {
		t.Errorf("after failure LastOK/LastRTT/Native = %v/%v/%v", d.LastOK, d.LastRTT, d.Native)
	}
	if d.HistCount != 6 || d.History[(d.HistIdx-1+HistSize)%HistSize].Success {
		t.Errorf("history not updated: count=%d", d.HistCount)
	}
}

func TestUpdateStatsWindowSlides(t *testing.T) {
	d := &Device{}
	for i := range WindowSize + 10 {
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
	// first 50 all lost, last 50 all succeed: 50% cumulative, 0% over the last WindowSize
	for range WindowSize {
		d.UpdateStats(0, false, true)
	}
	for range WindowSize {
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

	// below a full window the actual count is the denominator
	d2 := &Device{}
	d2.UpdateStats(0, false, true)
	d2.UpdateStats(10, true, true)
	if r := d2.Snapshot().WindowLossRate(); r != 50 {
		t.Fatalf("partial window: %v", r)
	}
}

func TestHasRTTAndJitter(t *testing.T) {
	d := &Device{}
	d.UpdateStats(0, false, true)
	d.UpdateStats(0, false, true)
	if s := d.Snapshot(); s.HasRTT || s.HasJitter {
		t.Errorf("only losses: HasRTT=%v HasJitter=%v", s.HasRTT, s.HasJitter)
	}

	// success, loss, success: the two successes aren't adjacent, so no jitter pair
	d.UpdateStats(10, true, true)
	d.UpdateStats(0, false, true)
	d.UpdateStats(30, true, true)
	if s := d.Snapshot(); !s.HasRTT || s.HasJitter {
		t.Errorf("success,loss,success: HasRTT=%v HasJitter=%v", s.HasRTT, s.HasJitter)
	}

	d.UpdateStats(35, true, true)
	if s := d.Snapshot(); !s.HasJitter || s.Jitter != 5 {
		t.Errorf("two adjacent successes: HasJitter=%v Jitter=%v", s.HasJitter, s.Jitter)
	}
}

func TestUpdatesSignalsAfterUpdateStats(t *testing.T) {
	// drain notifications left by other tests
	select {
	case <-Updates():
	default:
	}
	d := &Device{}
	d.UpdateStats(1, true, true)
	select {
	case <-Updates():
	default:
		t.Fatal("UpdateStats should signal Updates()")
	}
	// multiple updates coalesce into one message and don't block
	d.UpdateStats(1, true, true)
	d.UpdateStats(1, true, true)
	<-Updates()
	select {
	case <-Updates():
		t.Error("updates should coalesce into one signal")
	default:
	}
}

func TestResetStats(t *testing.T) {
	d := &Device{Name: "a", IP: "192.0.2.1"}
	for i := range 60 {
		d.UpdateStats(float64(i+1), i%3 != 0, true)
	}
	d.DNSFail = false
	for len(Updates()) > 0 {
		<-Updates()
	}
	d.ResetStats()
	select {
	case <-Updates():
	default:
		t.Error("ResetStats should signal a redraw")
	}
	s := d.Snapshot()
	if want := (Snapshot{Name: "a", IP: "192.0.2.1", Native: true}); s != want {
		t.Fatalf("after reset: %+v, want %+v", s, want)
	}
	// the first result after a reset must not pair with a pre-reset probe for jitter
	d.UpdateStats(10, true, true)
	if s := d.Snapshot(); s.Snt != 1 || s.HasJitter || s.AvgRTT != 10 || s.WindowLossRate() != 0 {
		t.Fatalf("first probe after reset: %+v", s)
	}
}
