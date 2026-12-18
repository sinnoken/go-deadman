// go-deadman：多目標 ICMP 延遲、jitter 與丟包監控 TUI
package main

//go:generate go-winres make --in ../../winres/winres.json --product-version=git-tag --file-version=git-tag

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
	"github.com/sinnoken/go-deadman/internal/tui"
	"github.com/sinnoken/go-deadman/presets"
)

// version 於 CI 建置時以 -ldflags "-X main.version=..." 覆寫為 tag 名稱；
// 未覆寫時保持 devVersion，由 resolveVersion 改用 build info 的模組版本
var version = devVersion

const devVersion = "dev"

// resolveVersion：ldflags 有設定就用；否則採用 build info 的模組版本——
// 在 git checkout 內建置時是 Go 由 VCS 產生的 pseudo-version（有未提交改動時帶 +dirty）；
// 沒有 VCS 資訊（-buildvcs=false、原始碼壓縮檔）時為 "(devel)"，與空字串一樣改回 dev
func resolveVersion(ldflags, buildInfo string) string {
	if ldflags != "" && ldflags != devVersion {
		return ldflags
	}
	if buildInfo != "" && buildInfo != "(devel)" {
		return buildInfo
	}
	return devVersion
}

// buildInfoVersion 回傳執行檔內嵌的主模組版本，讀不到時回傳空字串
func buildInfoVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return ""
}

// presetFromExe 讓改名為 go-deadman-<preset>(.exe) 的執行檔預設使用該 preset，
// 方便在 Windows 上直接雙擊執行不同清單。多個名稱都符合時取最長者，
// 否則 go-deadman-root-dns 會被 dns 搶先比對到
func presetFromExe(exe string, names []string) string {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(exe), filepath.Ext(exe)))
	best := ""
	for _, n := range names {
		if strings.HasSuffix(base, "-"+n) && len(n) > len(best) {
			best = n
		}
	}
	return best
}

// choosePreset 的優先順序：-preset 參數 > 執行檔名稱 > presets.Default
func choosePreset(flagValue, exe string) string {
	if flagValue != "" {
		return flagValue
	}
	if n := presetFromExe(exe, presets.Names()); n != "" {
		return n
	}
	return presets.Default
}

// presetInfos 載入每個內嵌的 preset，回傳名稱、目標數與說明；-list-presets 與畫面的 preset 選單共用
func presetInfos() ([]tui.PresetInfo, error) {
	names := presets.Names()
	out := make([]tui.PresetInfo, 0, len(names))
	for _, n := range names {
		data, err := presets.Get(n)
		if err != nil {
			return nil, err
		}
		cfg, err := monitor.LoadConfig(data)
		if err != nil {
			return nil, fmt.Errorf("preset %s: %w", n, err)
		}
		targets := 0
		for _, d := range cfg.Devices {
			if !d.IsSeparator() {
				targets++
			}
		}
		out = append(out, tui.PresetInfo{Name: n, Targets: targets, Description: cfg.Description})
	}
	return out, nil
}

// writePresetList 輸出「名稱  目標數  說明」，名稱欄依最長名稱對齊
func writePresetList(w io.Writer) error {
	infos, err := presetInfos()
	if err != nil {
		return err
	}
	width := 0
	for _, p := range infos {
		width = max(width, len(p.Name))
	}
	for _, p := range infos {
		if _, err := fmt.Fprintf(w, "%-*s %3d  %s\n", width, p.Name, p.Targets, p.Description); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Args[0], os.Stdout, os.Stderr, realUI, 2*time.Second))
}

// realUI 以全螢幕模式執行畫面，直到使用者離開，回傳結束時的 model
func realUI(m tea.Model) (tea.Model, error) {
	// 預設不開滑鼠回報，終端機可直接拖曳選取文字；需要滾輪時在畫面中按 m 開啟。
	// 輸出包上同步輸出序列，支援的終端機整批呈現每個畫面、不會撕裂（見 tui.SyncOutput）
	return tea.NewProgram(m, tea.WithAltScreen(), tea.WithOutput(tui.NewSyncOutput(os.Stdout))).Run()
}

// shutdown 等待 worker 停止，最多 timeout；測試替換它以確認每次切換 preset 都有等待
var shutdown = waitTimeout

// run 是 main 的本體，回傳結束代碼；參數與輸出都由呼叫端提供以便測試。
// ui 負責執行畫面並阻塞到結束，回傳結束時的 model；shutdownTimeout 是每次停止 worker 時等待的上限。
// 使用者在畫面中選了另一個 preset 時，停止目前的 worker、載入該 preset 後再次執行 ui。
func run(args []string, exe string, stdout, stderr io.Writer, ui func(tea.Model) (tea.Model, error), shutdownTimeout time.Duration) int {
	// 參數說明、錯誤與警告訊息都與畫面、README 一致使用英文
	fs := flag.NewFlagSet(exe, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "Usage of %s:\n  %s [flags] [config.yaml]\n", fs.Name(), fs.Name())
		fs.PrintDefaults()
	}
	presetFlag := fs.String("preset", "", "built-in target list ("+strings.Join(presets.Names(), ", ")+"); default "+presets.Default)
	configPath := fs.String("config", "", "path to an external YAML config; overrides -preset")
	listPresets := fs.Bool("list-presets", false, "list the built-in presets and exit")
	showVersion := fs.Bool("version", false, "print the version and exit")
	sizeFlag := fs.Int("size", 0, fmt.Sprintf("ICMP payload size in bytes, %d-%d; 0 keeps the config's size (default %d)", monitor.MinSize, monitor.MaxSize, monitor.DefaultSize))
	dfFlag := fs.Bool("df", false, "set Don't Fragment on IPv4 probes (oversized probes show FRAG); -df=false overrides df: true in the config")
	timeoutFlag := fs.Duration("timeout", 0, "probe timeout before a probe counts as lost, 100ms-60s; 0 keeps the config's timeout (default clamp(interval, 1s, 5s))")
	paletteFlag := fs.String("palette", "", "latency colors ("+strings.Join(monitor.Palettes, ", ")+"); overrides palette: in the config (default "+monitor.DefaultPalette+")")
	glyphsFlag := fs.String("glyphs", "", "screen glyphs ("+strings.Join(monitor.GlyphModes, ", ")+"); auto uses ascii in a legacy Windows console with a CJK code page; overrides glyphs: in the config (default "+monitor.DefaultGlyphs+")")
	if code, ok := parseArgs(fs, args, configPath, stderr); !ok {
		return code
	}
	version = resolveVersion(version, buildInfoVersion())

	switch {
	case *showVersion:
		_, _ = fmt.Fprintf(stdout, "go-deadman %s\n", version)
		return 0
	case *listPresets:
		if err := writePresetList(stdout); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}

	// 每次載入（含執行中切換 preset）都重新套用命令列的 -size／-df／-palette／-glyphs，
	// 並把 glyphs 的 auto 解析成具體的字元集
	// 未知鍵的警告：載入時印在 stderr、顯示在畫面狀態列（notice），畫面結束後再印一次，
	// 因為全螢幕畫面關閉後 stderr 的第一次輸出早已被捲走
	var warning, notice string
	load := func(path, preset string) (monitor.Config, error) {
		cfg, keys, err := loadConfig(path, preset)
		if err != nil {
			return cfg, err
		}
		if len(keys) > 0 {
			warning = formatUnknownKeys(path, keys)
			notice = unknownKeysNotice(len(keys))
			_, _ = fmt.Fprint(stderr, warning)
			warning = "" // 切換到 preset 後設定檔已不在使用，不再重印
		}
		if err := applyProbeFlags(cfg, fs, *sizeFlag, *dfFlag, *timeoutFlag); err != nil {
			return cfg, err
		}
		if err := applyPaletteFlag(&cfg, fs, *paletteFlag); err != nil {
			return cfg, err
		}
		if err := applyGlyphsFlag(&cfg, fs, *glyphsFlag); err != nil {
			return cfg, err
		}
		cfg.Glyphs = resolveGlyphs(cfg.Glyphs)
		return cfg, nil
	}

	preset := ""
	if *configPath == "" {
		preset = choosePreset(*presetFlag, exe)
	}
	cfg, err := load(*configPath, preset)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	hostname, _ := os.Hostname()
	for {
		ctx, cancel := context.WithCancel(context.Background())
		wait := cfg.Start(ctx)

		final, runErr := ui(tui.New(cfg, hostname, version, tui.WithPresets(presetInfos, preset), tui.WithNotice(notice)))
		notice = "" // 只對 -config 檔有意義；切換到 preset 後不再顯示
		if warning != "" {
			_, _ = fmt.Fprint(stderr, warning)
			warning = "" // 切換到 preset 後設定檔已不在使用，不再重印
		}

		// 停止所有 worker（含 pinger 與 ping 子行程）；最多等 shutdownTimeout
		cancel()
		shutdown(wait, shutdownTimeout)

		if runErr != nil {
			_, _ = fmt.Fprintf(stderr, "UI error: %v\n", runErr)
			return 1
		}
		next, ok := tui.NextPreset(final)
		if !ok {
			return 0
		}
		// 執行中以 c、p／P／d、i／I 改變的設定沿用到新的 preset；統計從頭開始
		keep := runtimeSettings{palette: tui.Palette(final), glyphs: tui.Glyphs(final), probe: cfg.Probe(), interval: cfg.CurrentInterval()}
		preset = next
		if cfg, err = load("", preset); err == nil {
			err = keep.apply(&cfg)
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}
}

// parseArgs 解析命令列；ok 為 false 時 run 應以 code 結束。
// 與 flag.ExitOnError 相同：-h 結束代碼 0，其餘參數錯誤為 2（說明已由 fs 印出）。
// 剩下的參數只接受一個 .yaml／.yml 檔，視同 -config（沿用 upa/deadman 以位置參數給設定檔的習慣）；
// flag 遇到第一個非旗標參數就停止解析，所以檔名之後的旗標（go-deadman my.yaml -size 128）再解析一次。
// 其他剩餘參數一律拒絕，以免悄悄改跑預設 preset
func parseArgs(fs *flag.FlagSet, args []string, configPath *string, stderr io.Writer) (code int, ok bool) {
	parse := func(args []string) bool {
		err := fs.Parse(args)
		if errors.Is(err, flag.ErrHelp) {
			code = 0
		} else if err != nil {
			code = 2
		}
		return err == nil
	}
	if !parse(args) {
		return code, false
	}
	positional := ""
	if rest := fs.Args(); len(rest) > 0 && isConfigFile(rest[0]) {
		positional = rest[0]
		if !parse(rest[1:]) {
			return code, false
		}
	}
	if rest := fs.Args(); len(rest) > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q: the only positional argument is a .yaml/.yml config file (run with -h for usage)\n", rest[0])
		return 2, false
	}
	if positional != "" {
		if *configPath != "" {
			_, _ = fmt.Fprintf(stderr, "config file given twice (-config %s and %s); use one\n", *configPath, positional)
			return 2, false
		}
		*configPath = positional
	}
	return 0, true
}

// isConfigFile 判斷位置參數是否為 YAML 設定檔（副檔名不分大小寫）
func isConfigFile(arg string) bool {
	ext := strings.ToLower(filepath.Ext(arg))
	return ext == ".yaml" || ext == ".yml"
}

// formatUnknownKeys 組出未知鍵的警告（含結尾換行），例如 "warning: my.yaml: ignoring unknown keys: intervall (line 2)"
func formatUnknownKeys(path string, keys []monitor.UnknownKey) string {
	list := make([]string, len(keys))
	for i, k := range keys {
		list[i] = k.String()
	}
	return fmt.Sprintf("warning: %s: ignoring unknown keys: %s\n", path, strings.Join(list, ", "))
}

// unknownKeysNotice 是畫面狀態列上的簡短提示（純 ASCII，兩種字元集都安全）；完整清單在結束後的 stderr
func unknownKeysNotice(n int) string {
	if n == 1 {
		return "warning: 1 unknown config key (listed on exit)"
	}
	return fmt.Sprintf("warning: %d unknown config keys (listed on exit)", n)
}

// loadConfig 讀取 path 指定的設定檔，path 為空時讀取內嵌的 preset，並驗證內容。
// 使用者的設定檔驗證通過後，一併回傳它不認得的鍵，由呼叫端警告（stderr、畫面狀態列、結束後再印一次）；
// 內嵌 preset 由 presets/rules_test.go 嚴格檢查，不回報
func loadConfig(path, preset string) (monitor.Config, []monitor.UnknownKey, error) {
	var data []byte
	source := path
	if path != "" {
		// #nosec G304 G703 -- 路徑由執行者以 -config 明確指定，讀取使用者指定的檔案正是此參數的用途
		b, err := os.ReadFile(path)
		if err != nil {
			return monitor.Config{}, nil, fmt.Errorf("cannot read config file %s: %w", path, err)
		}
		data = b
	} else {
		b, err := presets.Get(preset)
		if err != nil {
			return monitor.Config{}, nil, err
		}
		data, source = b, "preset "+preset
	}
	cfg, err := monitor.LoadConfig(data)
	if err != nil {
		return cfg, nil, fmt.Errorf("invalid config (%s): %w", source, err)
	}
	if path != "" {
		return cfg, monitor.UnknownKeys(data), nil
	}
	return cfg, nil, nil
}

// runtimeSettings 是執行中可在畫面上改變、切換 preset 時沿用的設定
type runtimeSettings struct {
	palette  string
	glyphs   string // 啟動時解析出的字元集；新的 preset 沿用，不重新偵測
	probe    monitor.ProbeOptions
	interval time.Duration
}

// apply 把沿用的設定套到新載入、尚未啟動的 cfg；覆寫新 preset 自己的 palette:、glyphs:、size:、df:、interval:
func (s runtimeSettings) apply(cfg *monitor.Config) error {
	if s.palette != "" {
		cfg.Palette = s.palette
	}
	if s.glyphs != "" {
		cfg.Glyphs = s.glyphs
	}
	if err := cfg.SetProbe(s.probe); err != nil {
		return fmt.Errorf("cannot keep the probe settings: %w", err)
	}
	if err := cfg.SetInterval(s.interval); err != nil {
		return fmt.Errorf("cannot keep the probe interval: %w", err)
	}
	return nil
}

// applyProbeFlags 以 -size／-df／-timeout 覆寫設定檔的 size:／df:／timeout:，須在 cfg.Start 之前呼叫。
// -size 0 與 -timeout 0 表示沿用設定檔；-df 只有在命令列明確給出時才覆寫，所以 -df=false 能關掉設定檔的 df: true
func applyProbeFlags(cfg monitor.Config, fs *flag.FlagSet, size int, df bool, timeout time.Duration) error {
	o := cfg.Probe()
	if size != 0 {
		o.Size = size
	}
	if timeout != 0 {
		o.Timeout = timeout
		if err := (monitor.ProbeOptions{Size: monitor.DefaultSize, Timeout: timeout}).Validate(); err != nil {
			return fmt.Errorf("invalid -timeout %s: %w", timeout, err)
		}
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "df" {
			o.DF = df
		}
	})
	if o.Size < monitor.MinSize || o.Size > monitor.MaxSize {
		return fmt.Errorf("invalid -size %d: must be between %d and %d", size, monitor.MinSize, monitor.MaxSize)
	}
	if err := cfg.SetProbe(o); err != nil {
		return fmt.Errorf("cannot apply -size/-df/-timeout: %w", err)
	}
	return nil
}

// applyPaletteFlag 以 -palette 覆寫設定檔的 palette:。與 -df 相同，只有在命令列明確給出時才覆寫，
// 所以明確給出的空字串也會被當成無效值，而不是悄悄沿用設定檔
func applyPaletteFlag(cfg *monitor.Config, fs *flag.FlagSet, palette string) error {
	set := false
	fs.Visit(func(f *flag.Flag) {
		set = set || f.Name == "palette"
	})
	if !set {
		return nil
	}
	if !slices.Contains(monitor.Palettes, palette) {
		return fmt.Errorf("invalid -palette %q: must be one of %s", palette, strings.Join(monitor.Palettes, ", "))
	}
	cfg.Palette = palette
	return nil
}

// applyGlyphsFlag 以 -glyphs 覆寫設定檔的 glyphs:；與 -palette 相同，只有在命令列明確給出時才覆寫
func applyGlyphsFlag(cfg *monitor.Config, fs *flag.FlagSet, glyphs string) error {
	set := false
	fs.Visit(func(f *flag.Flag) {
		set = set || f.Name == "glyphs"
	})
	if !set {
		return nil
	}
	if !slices.Contains(monitor.GlyphModes, glyphs) {
		return fmt.Errorf("invalid -glyphs %q: must be one of %s", glyphs, strings.Join(monitor.GlyphModes, ", "))
	}
	cfg.Glyphs = glyphs
	return nil
}

// resolveGlyphs 把 auto 解析成 unicode 或 ascii（偵測終端機）；測試替換它以免結果隨執行環境改變
var resolveGlyphs = tui.ResolveGlyphs

// waitTimeout 等待 wait 返回，最多等 timeout；回傳是否在時限內完成。
// 逾時時 wait 仍在背景執行，程式隨即結束，不再等待
func waitTimeout(wait func(), timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}
