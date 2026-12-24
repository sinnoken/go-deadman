package monitor

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sinnoken/go-deadman/presets"
)

func TestLoadConfigPresets(t *testing.T) {
	for _, name := range presets.Names() {
		data, err := presets.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(data)
		if err != nil {
			t.Errorf("preset %s: %v", name, err)
			continue
		}
		if cfg.CurrentInterval() != time.Second {
			t.Errorf("preset %s: interval = %v, want 1s", name, cfg.CurrentInterval())
		}
		checkPresetContent(t, name, cfg)
	}
}

// Target cap for topic presets; the internet overview and the tasks LAN template are exempt.
const maxThemedTargets = 16

// defaultTargets is the fixed size of the default preset: a target that goes is replaced, not just removed (#60).
const defaultTargets = 35

func checkPresetContent(t *testing.T, name string, cfg Config) {
	t.Helper()
	if cfg.Description == "" {
		t.Errorf("preset %s: missing description", name)
	}
	seen := map[string]bool{}
	targets := 0
	for _, d := range cfg.Devices {
		if d.IsSeparator() {
			continue
		}
		targets++
		key := d.IP + d.Host
		if key == "" {
			key = d.Name
		}
		if seen[key] {
			t.Errorf("preset %s: duplicate target %s", name, key)
		}
		seen[key] = true
	}
	if targets == 0 || (name != presets.Default && name != "tasks" && targets > maxThemedTargets) {
		t.Errorf("preset %s: %d targets, want 1-%d", name, targets, maxThemedTargets)
	}
	if name == presets.Default && targets != defaultTargets {
		t.Errorf("preset %s: %d targets, want exactly %d", name, targets, defaultTargets)
	}
}

func TestLoadConfigDefaultsAndSeparator(t *testing.T) {
	cfg, err := LoadConfig([]byte(`
devices:
  - name: " router "
  - ip: "192.0.2.1"
  - name: "---"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CurrentInterval() != time.Second || cfg.Jitter != defaultJitter {
		t.Errorf("defaults = %v / %v", cfg.CurrentInterval(), cfg.Jitter)
	}
	d := cfg.Devices
	if d[0].Name != "router" || d[0].isSep || !d[0].Loading {
		t.Errorf("name-only device = %+v", d[0])
	}
	if d[1].IP != "192.0.2.1" || d[1].isSep {
		t.Errorf("ip-only device = %+v", d[1])
	}
	if !d[2].isSep || d[2].Loading {
		t.Errorf("separator = %+v", d[2])
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := map[string]string{
		"bad interval":   "interval: soon\ndevices: [{ip: 192.0.2.1}]",
		"tiny interval":  "interval: 10ms\ndevices: [{ip: 192.0.2.1}]",
		"bad jitter":     "jitter: 1.5\ndevices: [{ip: 192.0.2.1}]",
		"no devices":     "interval: 1s",
		"empty device":   "devices: [{name: ''}]",
		"invalid ip":     "devices: [{name: a, ip: 999.1.1.1}]",
		"malformed yaml": "devices: [",
	}
	for name, in := range cases {
		if _, err := LoadConfig([]byte(in)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLoadConfigIgnoresUnknownKeys(t *testing.T) {
	if _, err := LoadConfig([]byte("scale: 10\ndevices: [{ip: 192.0.2.1}]")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigHost(t *testing.T) {
	cfg, err := LoadConfig([]byte(`
devices:
  - {name: "Steam store", host: " store.example.com "}
  - {host: "only-host.example.com"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if d := cfg.Devices[0]; d.Name != "Steam store" || d.Host != "store.example.com" {
		t.Errorf("name+host = %q / %q", d.Name, d.Host)
	}
	if d := cfg.Devices[1]; d.Name != "only-host.example.com" {
		t.Errorf("host-only name = %q", d.Name)
	}
	for _, bad := range []string{
		`devices: [{name: x, ip: 192.0.2.1, host: x.example}]`, // ip or host, not both
		`devices: [{name: "---", host: x.example}]`,            // a separator cannot have a target
		`devices: [{host: "---"}]`,                             // a separator cannot be written in host
		`devices: [{name: "---", ip: 192.0.2.1}]`,
	} {
		if _, err := LoadConfig([]byte(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}

func TestSeparatorLabelsAndPalette(t *testing.T) {
	cfg, err := LoadConfig([]byte(`
palette: colorblind
devices:
  - name: "--- Tier-1 backbone"
  - name: a
    ip: 192.0.2.1
  - name: "---"
  - name: "------ Cloud edge  "
`))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices
	if !d[0].IsSeparator() || d[0].SeparatorLabel() != "Tier-1 backbone" {
		t.Errorf("labelled separator: sep=%v label=%q", d[0].IsSeparator(), d[0].SeparatorLabel())
	}
	if d[1].IsSeparator() || d[1].SeparatorLabel() != "" {
		t.Error("a target is not a separator")
	}
	if !d[2].IsSeparator() || d[2].SeparatorLabel() != "" {
		t.Error("a plain --- separator has no label")
	}
	if d[3].SeparatorLabel() != "Cloud edge" {
		t.Errorf("label is trimmed: %q", d[3].SeparatorLabel())
	}
	if cfg.Palette != "colorblind" {
		t.Errorf("palette = %q", cfg.Palette)
	}

	cfg, err = LoadConfig([]byte("devices:\n  - name: a\n    ip: 192.0.2.1\n"))
	if err != nil || cfg.Palette != DefaultPalette {
		t.Fatalf("default palette: %q, %v", cfg.Palette, err)
	}
	if _, err := LoadConfig([]byte("palette: neon\ndevices:\n  - name: a\n    ip: 192.0.2.1\n")); err == nil || !strings.Contains(err.Error(), "palette") {
		t.Errorf("unknown palette must fail, got %v", err)
	}
	if _, err := LoadConfig([]byte("devices:\n  - name: \"--- x\"\n    ip: 192.0.2.1\n")); err == nil {
		t.Error("a labelled separator still cannot carry an ip")
	}
}

func TestDashNamedTargetIsNotSeparator(t *testing.T) {
	cfg, err := LoadConfig([]byte("devices:\n  - name: \"---router\"\n    ip: 192.0.2.1\n  - name: \"--\"\n    ip: 192.0.2.2\n"))
	if err != nil {
		t.Fatalf("names that merely start with dashes are targets: %v", err)
	}
	for _, d := range cfg.Devices {
		if d.IsSeparator() {
			t.Errorf("%q must not be a separator", d.Name)
		}
	}
	for name, want := range map[string]bool{"---": true, "------": true, "--- Cloud": true, "---\tCloud": true, "---router": false, "--": false, "-- x": false, "router": false} {
		if got := isSeparatorName(name); got != want {
			t.Errorf("isSeparatorName(%q) = %v, want %v", name, got, want)
		}
	}
}

// The removed glyphs: key must not fail loading; it is reported as an unknown key.
func TestRemovedGlyphsKey(t *testing.T) {
	const devs = "devices:\n  - name: a\n    ip: 192.0.2.1\n"
	for _, v := range []string{"auto", "unicode", "ascii", "emoji"} {
		data := []byte("glyphs: " + v + "\n" + devs)
		if _, err := LoadConfig(data); err != nil {
			t.Errorf("glyphs: %s must still load: %v", v, err)
		}
		if got := UnknownKeys(data); len(got) != 1 || got[0].Key != "glyphs" {
			t.Errorf("glyphs: %s: UnknownKeys = %v, want [glyphs]", v, got)
		}
	}
}

func TestUnknownKeys(t *testing.T) {
	data := []byte(`
description: test
intervall: 5s
time-out: 2s
devices:
  - name: a
    hostname: example.com
  - ip: 192.0.2.1
  - {name: "---"}
  - name: b
    host: example.org
    ipp: 192.0.2.2
`)
	if _, err := LoadConfig(data); err != nil {
		t.Fatalf("unknown keys must not stop LoadConfig: %v", err)
	}
	got := UnknownKeys(data)
	want := []UnknownKey{
		{Key: "intervall", Line: 3},
		{Key: "time-out", Line: 4},
		{Key: "hostname", Line: 7, Device: 1},
		{Key: "ipp", Line: 12, Device: 4},
	}
	if !slices.Equal(got, want) {
		t.Errorf("UnknownKeys = %v, want %v", got, want)
	}
	if s := want[0].String(); s != "intervall (line 3)" {
		t.Errorf("String() = %q", s)
	}
	if s := want[2].String(); s != "hostname (device 1, line 7)" {
		t.Errorf("String() = %q", s)
	}
}

// Runtime fields (yaml:"-") cannot be set from a config file: keys like loss: are unknown and must not touch Device.Loss.
func TestRuntimeFieldsNotConfigurable(t *testing.T) {
	data := []byte("devices:\n  - name: a\n    ip: 192.0.2.1\n    loss: 5\n    snt: 9\n    history: [1]\n")
	got := UnknownKeys(data)
	want := []UnknownKey{
		{Key: "loss", Line: 4, Device: 1},
		{Key: "snt", Line: 5, Device: 1},
		{Key: "history", Line: 6, Device: 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("UnknownKeys = %v, want %v", got, want)
	}
	cfg, err := LoadConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if d := cfg.Devices[0]; d.Loss != 0 || d.Snt != 0 || d.HistCount != 0 {
		t.Errorf("runtime fields were decoded from YAML: loss %d snt %d hist %d", d.Loss, d.Snt, d.HistCount)
	}
}

func TestUnknownKeysNone(t *testing.T) {
	for _, data := range []string{
		"",
		"devices: [",
		"- just a list",
		"devices: not-a-list",
		"interval: 2s\njitter: 0.2\npalette: classic\ntimeout: 1s\nsize: 64\ndf: true\ndevices:\n  - {name: a, ip: 192.0.2.1}\n  - {name: b, host: example.com}\n",
		"devices:\n  - &d {name: a}\n  - <<: *d\n    ip: 192.0.2.1\n",
	} {
		if got := UnknownKeys([]byte(data)); len(got) != 0 {
			t.Errorf("%q: UnknownKeys = %v, want none", data, got)
		}
	}
}

func TestUnknownKeysPresetsClean(t *testing.T) {
	for _, name := range presets.Names() {
		data, err := presets.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := UnknownKeys(data); len(got) != 0 {
			t.Errorf("preset %s: unknown keys %v", name, got)
		}
	}
}
