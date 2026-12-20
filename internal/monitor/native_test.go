package monitor

import (
	"testing"
	"time"
)

func TestProbeTracker(t *testing.T) {
	tr := newProbeTracker(500 * time.Millisecond)
	t0 := time.Unix(0, 0)
	timeout := time.Second

	tr.sent(0, t0)
	tr.sent(1, t0)
	tr.sent(2, t0.Add(500*time.Millisecond))

	if !tr.recv(1) {
		t.Fatal("in-flight reply should count")
	}
	if tr.recv(1) {
		t.Error("duplicate reply must not count twice")
	}
	if tr.recv(7) {
		t.Error("reply for unknown seq must not count")
	}
	if n := tr.expire(t0.Add(900*time.Millisecond), timeout); n != 0 {
		t.Errorf("expired %d before timeout", n)
	}
	if n := tr.expire(t0.Add(timeout), timeout); n != 1 {
		t.Errorf("expired %d, want 1 (seq 0)", n)
	}
	if tr.recv(0) {
		t.Error("late reply after timeout must not count")
	}
	if !tr.recv(2) {
		t.Error("seq 2 still in flight")
	}
	if n := tr.expire(t0.Add(time.Hour), timeout); n != 0 {
		t.Errorf("nothing should remain, expired %d", n)
	}
}

func TestProbeTrackerSeqWrap(t *testing.T) {
	tr := newProbeTracker(500 * time.Millisecond)
	now := time.Now()
	tr.sent(65535, now)
	tr.sent(0, now)
	if !tr.recv(0) || !tr.recv(65535) {
		t.Error("wrapped sequence numbers should be tracked independently")
	}
}

// issue #17：pro-bing 送出失敗時不遞增序號、下一輪以同一序號重送。前一次若仍在途，
// 重送時記為一次丟包並重新計時；同一輪內的立即重試（ENOBUFS）或先失敗後成功不重複計算
func TestProbeTrackerResendSameSeq(t *testing.T) {
	tr := newProbeTracker(500 * time.Millisecond)
	t0 := time.Unix(0, 0)
	timeout := time.Second

	losses := 0
	for i := range 3 {
		if tr.sent(5, t0.Add(time.Duration(i)*time.Second)) {
			losses++
		}
	}
	if losses != 2 {
		t.Errorf("re-sending seq 5 three times: %d losses, want 2", losses)
	}
	// 最後一次在 t0+2s 重新計時：逾時從那時起算
	if n := tr.expire(t0.Add(2900*time.Millisecond), timeout); n != 0 {
		t.Errorf("expired %d before the re-armed timeout", n)
	}
	if n := tr.expire(t0.Add(3*time.Second), timeout); n != 1 {
		t.Errorf("expired %d, want 1", n)
	}

	// 同一輪內的重試保留原本的送出時間，之後的回覆照常結算一次
	tr.sent(7, t0)
	if tr.sent(7, t0.Add(time.Millisecond)) {
		t.Error("an immediate retry of the same probe must not count as a loss")
	}
	if n := tr.expire(t0.Add(timeout), timeout); n != 1 {
		t.Errorf("immediate retry re-armed the probe: expired %d, want 1", n)
	}
	tr.sent(8, t0)
	tr.sent(8, t0.Add(time.Millisecond))
	if !tr.recv(8) || tr.recv(8) {
		t.Error("a retried probe must settle exactly once")
	}
}
