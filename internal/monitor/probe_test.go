package monitor

import (
	"strings"
	"testing"
	"time"
)

func TestLoadConfigProbeOptions(t *testing.T) {
	cfg, err := LoadConfig([]byte("devices:\n  - ip: 192.0.2.1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Probe(); got != (ProbeOptions{Size: DefaultSize}) {
		t.Fatalf("default probe = %+v", got)
	}
	cfg, err = LoadConfig([]byte("size: 1472\ndf: true\ndevices:\n  - ip: 192.0.2.1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Probe(); got != (ProbeOptions{Size: 1472, DF: true}) {
		t.Fatalf("configured probe = %+v", got)
	}
	for _, size := range []string{"23", "65501", "-1"} {
		if _, err := LoadConfig([]byte("size: " + size + "\ndevices:\n  - ip: 192.0.2.1\n")); err == nil || !strings.Contains(err.Error(), "size") {
			t.Errorf("size %s: want a size error, got %v", size, err)
		}
	}
}

func TestSetProbeResetsAndSignalsWorkers(t *testing.T) {
	cfg, err := LoadConfig([]byte("devices:\n  - ip: 192.0.2.1\n  - name: \"---\"\n  - ip: 192.0.2.2\n"))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices[0]
	d.UpdateStats(5, true, true)
	_, changed, _ := cfg.probe.get()

	// 相同設定：不重設、不通知
	if err := cfg.SetProbe(cfg.Probe()); err != nil {
		t.Fatal(err)
	}
	if d.Snapshot().Snt != 1 {
		t.Fatal("unchanged options must not reset statistics")
	}
	select {
	case <-changed:
		t.Fatal("unchanged options must not notify workers")
	default:
	}

	if err := cfg.SetProbe(ProbeOptions{Size: 512, DF: true}); err != nil {
		t.Fatal(err)
	}
	if cfg.Probe() != (ProbeOptions{Size: 512, DF: true}) || d.Snapshot().Snt != 0 {
		t.Fatalf("after SetProbe: %+v, Snt=%d", cfg.Probe(), d.Snapshot().Snt)
	}
	select {
	case <-changed:
	default:
		t.Fatal("workers must be notified of the change")
	}
	if err := cfg.SetProbe(ProbeOptions{Size: 10}); err == nil {
		t.Error("an invalid size must be rejected")
	}
	if (Config{}).SetProbe(ProbeOptions{Size: 100}) == nil {
		t.Error("a Config not built by LoadConfig cannot change options")
	}
	if (Config{}).Probe() != (ProbeOptions{Size: DefaultSize}) {
		t.Error("a zero Config reports the default options")
	}
}

func TestRecordFragNeeded(t *testing.T) {
	d := &Device{}
	d.RecordFragNeeded(true)
	s := d.Snapshot()
	if !s.FragNeeded || s.LastOK || s.Loss != 1 || s.Snt != 1 {
		t.Fatalf("after frag-needed: %+v", s)
	}
	d.UpdateStats(5, true, true)
	if d.Snapshot().FragNeeded {
		t.Error("the next result clears FragNeeded")
	}
	d.RecordFragNeeded(true)
	d.ResetStats()
	if d.Snapshot().FragNeeded {
		t.Error("ResetStats clears FragNeeded")
	}
}

func TestSizeStepsAreValid(t *testing.T) {
	for i, s := range SizeSteps {
		if (ProbeOptions{Size: s}).Validate() != nil || (i > 0 && s <= SizeSteps[i-1]) {
			t.Fatalf("SizeSteps must be valid and ascending: %v", SizeSteps)
		}
	}
	if SizeSteps[0] != DefaultSize {
		t.Error("the cycle should start at the default size")
	}
}

func TestSetIntervalKeepsStatsAndSignals(t *testing.T) {
	cfg, err := LoadConfig([]byte("interval: 2s\ndevices:\n  - name: a\n    ip: 192.0.2.1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CurrentInterval() != 2*time.Second {
		t.Fatalf("initial interval = %s", cfg.CurrentInterval())
	}
	d := cfg.Devices[0]
	d.UpdateStats(5, true, true)
	_, changed, gen := cfg.probe.get()

	if err := cfg.SetInterval(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
		t.Fatal("unchanged interval must not notify workers")
	default:
	}

	if err := cfg.SetInterval(500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if cfg.CurrentInterval() != 500*time.Millisecond {
		t.Fatalf("interval = %s", cfg.CurrentInterval())
	}
	select {
	case <-changed:
	default:
		t.Fatal("workers must be notified of the new interval")
	}
	if _, _, g := cfg.probe.get(); g != gen {
		t.Error("an interval change must not bump the probe generation")
	}
	if d.Snapshot().Snt != 1 {
		t.Error("an interval change must not reset statistics")
	}
	if err := cfg.SetInterval(50 * time.Millisecond); err == nil {
		t.Error("an interval below the minimum must be rejected")
	}
	if (Config{}).SetInterval(time.Second) == nil {
		t.Error("a Config not built by LoadConfig cannot change the interval")
	}
}

func TestIntervalStepsAreValid(t *testing.T) {
	for i, s := range IntervalSteps {
		if s < minInterval || (i > 0 && s <= IntervalSteps[i-1]) {
			t.Fatalf("IntervalSteps must be >= %s and ascending: %v", minInterval, IntervalSteps)
		}
	}
}
