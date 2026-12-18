// Package monitor 負責設定載入、ping worker 與每個目標的統計。
package monitor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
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
// 未知的鍵（例如 preset 中的 scale）會被忽略。
func LoadConfig(data []byte) (Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("YAML 格式錯誤: %w", err)
	}

	if cfg.Interval == "" {
		cfg.Interval = defaultInterval
	}
	itv, err := time.ParseDuration(cfg.Interval)
	if err != nil {
		return cfg, fmt.Errorf("interval %q 格式錯誤: %w", cfg.Interval, err)
	}
	if itv < minInterval {
		return cfg, fmt.Errorf("interval %s 小於下限 %s", itv, minInterval)
	}
	cfg.interval = itv

	if cfg.Jitter == 0 {
		cfg.Jitter = defaultJitter
	}
	if cfg.Jitter < 0 || cfg.Jitter >= 1 {
		return cfg, fmt.Errorf("jitter %v 必須介於 0 與 1 之間", cfg.Jitter)
	}

	if cfg.Palette == "" {
		cfg.Palette = DefaultPalette
	}
	if !slices.Contains(Palettes, cfg.Palette) {
		return cfg, fmt.Errorf("palette %q 必須是 %s 之一", cfg.Palette, strings.Join(Palettes, "、"))
	}

	if cfg.Glyphs == "" {
		cfg.Glyphs = DefaultGlyphs
	}
	if !slices.Contains(GlyphModes, cfg.Glyphs) {
		return cfg, fmt.Errorf("glyphs %q 必須是 %s 之一", cfg.Glyphs, strings.Join(GlyphModes, "、"))
	}

	if cfg.Size == 0 {
		cfg.Size = DefaultSize
	}
	opts := ProbeOptions{Size: cfg.Size, DF: cfg.DF}
	if cfg.Timeout != "" {
		to, err := time.ParseDuration(cfg.Timeout)
		if err != nil {
			return cfg, fmt.Errorf("timeout %q 格式錯誤: %w", cfg.Timeout, err)
		}
		opts.Timeout = to
	}
	if err := opts.Validate(); err != nil {
		return cfg, err
	}
	cfg.probe = newProbeState(opts)
	cfg.probe.interval = cfg.interval

	if len(cfg.Devices) == 0 {
		return cfg, errors.New("devices 不可為空")
	}
	for i, d := range cfg.Devices {
		if d == nil {
			return cfg, fmt.Errorf("第 %d 個 device 是空項目", i+1)
		}
		d.Name = strings.TrimSpace(d.Name)
		d.IP = strings.TrimSpace(d.IP)
		d.Host = strings.TrimSpace(d.Host)
		if isSeparatorName(d.Name) || d.Host == separatorName {
			if d.IP != "" || d.Host != "" {
				return cfg, fmt.Errorf("第 %d 個 device 是分隔列（%q），不可再帶 ip 或 host", i+1, separatorName)
			}
			d.isSep = true
			// "--- Tier-1 backbone" 的群組名稱是 "Tier-1 backbone"；只寫 "---" 則沒有名稱
			d.sepLabel = strings.TrimSpace(strings.TrimLeft(d.Name, "-"))
			continue
		}
		if d.Name == "" && d.IP == "" && d.Host == "" {
			return cfg, fmt.Errorf("第 %d 個 device 需要 name、ip 或 host", i+1)
		}
		if d.IP != "" && d.Host != "" {
			return cfg, fmt.Errorf("第 %d 個 device（%s）的 ip 與 host 只能擇一", i+1, cmp.Or(d.Name, d.Host))
		}
		if d.Name == "" {
			d.Name = d.Host
		}
		if d.IP != "" && net.ParseIP(d.IP) == nil {
			return cfg, fmt.Errorf("第 %d 個 device（%s）的 ip %q 不是合法 IP", i+1, d.Name, d.IP)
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
