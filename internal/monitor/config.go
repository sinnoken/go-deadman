// Package monitor loads configuration, runs ping workers and keeps per-target statistics.
package monitor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultInterval = "1s"
	defaultJitter   = 0.1
	minInterval     = 100 * time.Millisecond
	separatorName   = "---"

	// DefaultPalette is the latency palette used when none is set.
	DefaultPalette = "relative"
)

// Palettes lists the latency palettes in the order the c key cycles them.
var Palettes = []string{"relative", "classic", "colorblind"}

// Config is the content of a preset or -config file, parsed and validated by LoadConfig.
type Config struct {
	Description string    `yaml:"description"` // optional; shown by -list-presets
	Interval    string    `yaml:"interval"`
	Jitter      float64   `yaml:"jitter"`
	Palette     string    `yaml:"palette"` // latency palette: relative (default), classic, colorblind
	Timeout     string    `yaml:"timeout"` // loss timeout; empty means clamp(interval, 1s, 5s)
	Size        int       `yaml:"size"`    // ICMP payload bytes; 0 means DefaultSize
	DF          bool      `yaml:"df"`      // don't fragment
	Devices     []*Device `yaml:"devices"`

	probe *probeState // runtime probe settings and interval; Interval, Timeout, Size and DF are only the initial values
}

// LoadConfig parses YAML, applies defaults and validates; every Device is ready for a worker afterwards.
// Unknown keys are ignored; the caller lists them with UnknownKeys for -config.
func LoadConfig(data []byte) (Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("invalid YAML: %w", err)
	}

	if cfg.Interval == "" {
		cfg.Interval = defaultInterval
	}
	itv, err := time.ParseDuration(cfg.Interval)
	if err != nil {
		return cfg, fmt.Errorf("invalid interval %q: %w", cfg.Interval, err)
	}
	if itv < minInterval {
		return cfg, fmt.Errorf("interval %s is below the minimum %s", itv, minInterval)
	}

	if cfg.Jitter == 0 {
		cfg.Jitter = defaultJitter
	}
	if cfg.Jitter < 0 || cfg.Jitter >= 1 {
		return cfg, fmt.Errorf("jitter %v must be at least 0 and less than 1", cfg.Jitter)
	}

	if cfg.Palette == "" {
		cfg.Palette = DefaultPalette
	}
	if !slices.Contains(Palettes, cfg.Palette) {
		return cfg, fmt.Errorf("palette %q must be one of %s", cfg.Palette, strings.Join(Palettes, ", "))
	}

	if cfg.Size == 0 {
		cfg.Size = DefaultSize
	}
	opts := ProbeOptions{Size: cfg.Size, DF: cfg.DF}
	if cfg.Timeout != "" {
		to, err := time.ParseDuration(cfg.Timeout)
		if err != nil {
			return cfg, fmt.Errorf("invalid timeout %q: %w", cfg.Timeout, err)
		}
		opts.Timeout = to
	}
	if err := opts.Validate(); err != nil {
		return cfg, err
	}
	cfg.probe = newProbeState(opts, itv)

	if len(cfg.Devices) == 0 {
		return cfg, errors.New("devices must not be empty")
	}
	for i, d := range cfg.Devices {
		if d == nil {
			return cfg, fmt.Errorf("device %d is an empty entry", i+1)
		}
		d.Name = strings.TrimSpace(d.Name)
		d.IP = strings.TrimSpace(d.IP)
		d.Host = strings.TrimSpace(d.Host)
		if isSeparatorName(d.Name) || d.Host == separatorName {
			if d.IP != "" || d.Host != "" {
				return cfg, fmt.Errorf("device %d is a separator (%q) and cannot have ip or host", i+1, separatorName)
			}
			d.isSep = true
			// "--- Tier-1 backbone" has the group name "Tier-1 backbone"; a bare "---" has none.
			d.sepLabel = strings.TrimSpace(strings.TrimLeft(d.Name, "-"))
			continue
		}
		if d.Name == "" && d.IP == "" && d.Host == "" {
			return cfg, fmt.Errorf("device %d needs name, ip or host", i+1)
		}
		if d.IP != "" && d.Host != "" {
			return cfg, fmt.Errorf("device %d (%s): set either ip or host, not both", i+1, cmp.Or(d.Name, d.Host))
		}
		if d.Name == "" {
			d.Name = d.Host
		}
		if d.IP != "" && net.ParseIP(d.IP) == nil {
			return cfg, fmt.Errorf("device %d (%s): ip %q is not a valid IP address", i+1, d.Name, d.IP)
		}
		d.Loading = true
	}
	return cfg, nil
}

// Start launches one worker goroutine per non-separator target; workers stop on ctx cancel
// (including the pinger and system-ping child); the returned wait blocks until all have exited.
func (c Config) Start(ctx context.Context) (wait func()) {
	var wg sync.WaitGroup
	for _, d := range c.Devices {
		if !d.isSep {
			wg.Go(func() { worker{d: d, jitter: c.Jitter, probe: c.probe}.runDevice(ctx) })
		}
	}
	return wg.Wait
}

// isSeparatorName: three or more "-", optionally followed by a space and a group name ("---", "--- Cloud edge").
// Plain names that merely start with a hyphen, such as "---router", do not count, so existing configs aren't misread.
func isSeparatorName(name string) bool {
	rest := strings.TrimLeft(name, "-")
	return len(name)-len(rest) >= len(separatorName) && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

// configKeys and deviceKeys are the keys Config and Device accept by yaml tag, for UnknownKeys;
// derived from tags so new fields need no separate list.
var (
	configKeys = yamlKeys(reflect.TypeFor[Config]())
	deviceKeys = yamlKeys(reflect.TypeFor[Device]())
)

// yamlKeys returns the yaml-tagged field names of t.
func yamlKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

// UnknownKey is a key LoadConfig doesn't recognise and ignores (e.g. a typo such as intervall:).
type UnknownKey struct {
	Key    string
	Line   int // 1-based line number
	Device int // 1-based device index; 0 means top level
}

// String returns the user-facing description, e.g. "intervall (line 2)", "hostname (device 3, line 9)".
func (k UnknownKey) String() string {
	if k.Device > 0 {
		return fmt.Sprintf("%s (device %d, line %d)", k.Key, k.Device, k.Line)
	}
	return fmt.Sprintf("%s (line %d)", k.Key, k.Line)
}

// UnknownKeys lists unknown keys in the top level and each device, in order of appearance. LoadConfig ignores them silently,
// so the caller warns about a user's -config file; embedded presets are checked strictly by presets/rules_test.go.
// Returns nil on a YAML parse error (LoadConfig reports it). Merge keys (<<) are not expanded.
func UnknownKeys(data []byte) []UnknownKey {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	var out []UnknownKey
	eachKey(doc.Content[0], func(k, v *yaml.Node) {
		switch {
		case !configKeys[k.Value]:
			out = append(out, UnknownKey{Key: k.Value, Line: k.Line})
		case k.Value == "devices" && v.Kind == yaml.SequenceNode:
			for i, d := range v.Content {
				eachKey(d, func(k, _ *yaml.Node) {
					if !deviceKeys[k.Value] {
						out = append(out, UnknownKey{Key: k.Value, Line: k.Line, Device: i + 1})
					}
				})
			}
		}
	})
	return out
}

// eachKey calls fn for every key/value pair of a mapping node, skipping merge keys (<<); no-op if n is not a mapping.
func eachKey(n *yaml.Node, fn func(k, v *yaml.Node)) {
	if n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "<<" {
			fn(n.Content[i], n.Content[i+1])
		}
	}
}
