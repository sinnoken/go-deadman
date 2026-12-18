// Package monitor 負責設定載入、ping worker 與每個目標的統計。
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

	// DefaultPalette 是未指定 palette 時的延遲配色
	DefaultPalette = "relative"

	// DefaultGlyphs 是未指定 glyphs 時的字元集：自動判斷
	DefaultGlyphs = "auto"
)

// Palettes 是可用的延遲配色，依畫面上 c 鍵循環的順序排列
var Palettes = []string{"relative", "classic", "colorblind"}

// GlyphModes 是可用的字元集：auto 在傳統 Windows CJK 主控台改用 ascii，其他情況用 unicode
var GlyphModes = []string{"auto", "unicode", "ascii"}

// Config 是一份 preset 或 -config 檔的內容；由 LoadConfig 解析並驗證
type Config struct {
	Description string    `yaml:"description"` // 選填；-list-presets 顯示用
	Interval    string    `yaml:"interval"`
	Jitter      float64   `yaml:"jitter"`
	Palette     string    `yaml:"palette"` // 延遲配色：relative（預設）、classic、colorblind
	Glyphs      string    `yaml:"glyphs"`  // 畫面字元集：auto（預設）、unicode、ascii
	Timeout     string    `yaml:"timeout"` // 判定丟包的逾時；空白表示 clamp(interval, 1s, 5s)
	Size        int       `yaml:"size"`    // ICMP payload 位元組數；0 表示 DefaultSize
	DF          bool      `yaml:"df"`      // 不可分段
	Devices     []*Device `yaml:"devices"`

	interval time.Duration // 由 Interval 解析而來，經 LoadConfig 驗證
	probe    *probeState   // 執行中可變更的 Size／DF；Size、DF 欄位只是初始值
}

// LoadConfig 解析 YAML、套用預設值並驗證；通過後每個 Device 都已可交給 worker。
// 未知的鍵會被忽略；-config 由呼叫端以 UnknownKeys 列出並警告。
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
	cfg.interval = itv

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

	if cfg.Glyphs == "" {
		cfg.Glyphs = DefaultGlyphs
	}
	if !slices.Contains(GlyphModes, cfg.Glyphs) {
		return cfg, fmt.Errorf("glyphs %q must be one of %s", cfg.Glyphs, strings.Join(GlyphModes, ", "))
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
	cfg.probe = newProbeState(opts)
	cfg.probe.interval = cfg.interval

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
			// "--- Tier-1 backbone" 的群組名稱是 "Tier-1 backbone"；只寫 "---" 則沒有名稱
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

// Start 為每個非分隔列的目標啟動一個 worker goroutine；ctx 取消後 worker 會停止
// （含 pinger 與系統 ping 子行程），回傳的 wait 會等到全部 worker 結束。
func (c Config) Start(ctx context.Context) (wait func()) {
	var wg sync.WaitGroup
	for _, d := range c.Devices {
		if !d.isSep {
			wg.Go(func() { runDevice(ctx, d, c.interval, c.Jitter, c.probe) })
		}
	}
	return wg.Wait
}

// isSeparatorName：三個以上的 "-"，可再接空白與群組名稱（"---"、"--- Cloud edge"）。
// "---router" 這類以連字號開頭的一般名稱不算，避免既有設定被誤判成分隔列。
func isSeparatorName(name string) bool {
	rest := strings.TrimLeft(name, "-")
	return len(name)-len(rest) >= len(separatorName) && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

// configKeys、deviceKeys 是 Config 與 Device 由 yaml 標籤認得的鍵，供 UnknownKeys 比對；
// 從標籤取得，新增欄位時不必另外維護清單
var (
	configKeys = yamlKeys(reflect.TypeFor[Config]())
	deviceKeys = yamlKeys(reflect.TypeFor[Device]())
)

// yamlKeys 回傳 t 中帶 yaml 標籤的欄位名稱
func yamlKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

// UnknownKey 是設定檔中 LoadConfig 不認得、會被忽略的鍵（例如拼錯的 intervall:）
type UnknownKey struct {
	Key    string
	Line   int // 1 起算的行號
	Device int // 在第幾個 device 之下（1 起算）；0 表示頂層
}

// String 回傳給使用者看的描述，例如 "intervall (line 2)"、"hostname (device 3, line 9)"
func (k UnknownKey) String() string {
	if k.Device > 0 {
		return fmt.Sprintf("%s (device %d, line %d)", k.Key, k.Device, k.Line)
	}
	return fmt.Sprintf("%s (line %d)", k.Key, k.Line)
}

// UnknownKeys 依出現順序列出 data 頂層與 devices 各項中不認得的鍵。LoadConfig 會靜默忽略它們，
// 所以使用者的 -config 檔由呼叫端以此警告；內嵌 preset 另由 presets/rules_test.go 嚴格檢查。
// YAML 無法解析時回傳 nil，錯誤留給 LoadConfig 回報。合併鍵 << 不展開檢查。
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

// eachKey 對 mapping 節點的每一組鍵值呼叫 fn，略過合併鍵 <<；n 不是 mapping 時不做事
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
