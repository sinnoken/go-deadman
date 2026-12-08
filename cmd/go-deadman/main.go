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

	"go-deadman/internal/monitor"
	"go-deadman/internal/tui"
	"go-deadman/presets"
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

// writePresetList 輸出「名稱  目標數  說明」，名稱欄依最長名稱對齊
func writePresetList(w io.Writer) error {
	names := presets.Names()
	width := 0
	for _, n := range names {
		width = max(width, len(n))
	}
	for _, n := range names {
		data, err := presets.Get(n)
		if err != nil {
			return err
		}
		cfg, err := monitor.LoadConfig(data)
		if err != nil {
			return fmt.Errorf("preset %s: %w", n, err)
		}
		targets := 0
		for _, d := range cfg.Devices {
			if !d.IsSeparator() {
				targets++
			}
		}
		if _, err := fmt.Fprintf(w, "%-*s %3d  %s\n", width, n, targets, cfg.Description); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Args[0], os.Stdout, os.Stderr, realUI, 2*time.Second))
}

// realUI 以全螢幕模式執行畫面，直到使用者離開
func realUI(m tea.Model) error {
	// 開啟滑鼠回報以支援滾輪捲動；部分終端機因此需按住 Shift（macOS 為 Option）才能選取文字
	_, err := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion()).Run()
	return err
}

// run 是 main 的本體，回傳結束代碼；參數與輸出都由呼叫端提供以便測試。
// ui 負責執行畫面並阻塞到結束；shutdownTimeout 是結束時等待 worker 停止的上限。
func run(args []string, exe string, stdout, stderr io.Writer, ui func(tea.Model) error, shutdownTimeout time.Duration) int {
	// 參數說明與畫面、README 一致使用英文；錯誤訊息維持中文
	fs := flag.NewFlagSet(exe, flag.ContinueOnError)
	fs.SetOutput(stderr)
	presetFlag := fs.String("preset", "", "built-in target list ("+strings.Join(presets.Names(), ", ")+"); default "+presets.Default)
	configPath := fs.String("config", "", "path to an external YAML config; overrides -preset")
	listPresets := fs.Bool("list-presets", false, "list the built-in presets and exit")
	showVersion := fs.Bool("version", false, "print the version and exit")
	sizeFlag := fs.Int("size", 0, fmt.Sprintf("ICMP payload size in bytes, %d-%d; 0 keeps the config's size (default %d)", monitor.MinSize, monitor.MaxSize, monitor.DefaultSize))
	dfFlag := fs.Bool("df", false, "set Don't Fragment on IPv4 probes (oversized probes show FRAG); -df=false overrides df: true in the config")
	paletteFlag := fs.String("palette", "", "latency colors ("+strings.Join(monitor.Palettes, ", ")+"); overrides palette: in the config (default "+monitor.DefaultPalette+")")
	if err := fs.Parse(args); err != nil {
		// 與 flag.ExitOnError 相同：-h 結束代碼 0，其餘參數錯誤為 2（說明已由 fs 印出）
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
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

	var data []byte
	var source string
	if *configPath != "" {
		// #nosec G304 G703 -- 路徑由執行者以 -config 明確指定，讀取使用者指定的檔案正是此參數的用途
		b, err := os.ReadFile(*configPath)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "讀取設定檔 %s 失敗：%v\n", *configPath, err)
			return 1
		}
		data, source = b, *configPath
	} else {
		name := choosePreset(*presetFlag, exe)
		b, err := presets.Get(name)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		data, source = b, "preset "+name
	}

	cfg, err := monitor.LoadConfig(data)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "設定檔（%s）無效：%v\n", source, err)
		return 1
	}

	if err := applyProbeFlags(cfg, fs, *sizeFlag, *dfFlag); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if err := applyPaletteFlag(&cfg, fs, *paletteFlag); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	wait := cfg.Start(ctx)

	hostname, _ := os.Hostname()
	runErr := ui(tui.New(cfg, hostname, version))

	// 停止所有 worker（含 pinger 與 ping 子行程）；最多等 shutdownTimeout
	cancel()
	waitTimeout(wait, shutdownTimeout)

	if runErr != nil {
		_, _ = fmt.Fprintf(stderr, "畫面執行失敗：%v\n", runErr)
		return 1
	}
	return 0
}

// applyProbeFlags 以 -size／-df 覆寫設定檔的 size:／df:，須在 cfg.Start 之前呼叫。
// -size 0 表示沿用設定檔；-df 只有在命令列明確給出時才覆寫，所以 -df=false 能關掉設定檔的 df: true
func applyProbeFlags(cfg monitor.Config, fs *flag.FlagSet, size int, df bool) error {
	o := cfg.Probe()
	if size != 0 {
		o.Size = size
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "df" {
			o.DF = df
		}
	})
	if o.Size < monitor.MinSize || o.Size > monitor.MaxSize {
		return fmt.Errorf("-size %d 無效：必須介於 %d 與 %d 之間", size, monitor.MinSize, monitor.MaxSize)
	}
	if err := cfg.SetProbe(o); err != nil {
		return fmt.Errorf("無法套用 -size／-df：%w", err)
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
		return fmt.Errorf("-palette %q 無效：必須是 %s 之一", palette, strings.Join(monitor.Palettes, "、"))
	}
	cfg.Palette = palette
	return nil
}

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
