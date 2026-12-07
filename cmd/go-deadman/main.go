// go-deadman：多目標 ICMP 延遲、jitter 與丟包監控 TUI
package main

//go:generate go-winres make --in ../../winres/winres.json --product-version=git-tag --file-version=git-tag

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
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
	// 參數說明與畫面、README 一致使用英文；錯誤訊息維持中文
	presetFlag := flag.String("preset", "", "built-in target list ("+strings.Join(presets.Names(), ", ")+"); default "+presets.Default)
	configPath := flag.String("config", "", "path to an external YAML config; overrides -preset")
	listPresets := flag.Bool("list-presets", false, "list the built-in presets and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	version = resolveVersion(version, buildInfoVersion())

	switch {
	case *showVersion:
		fmt.Printf("go-deadman %s\n", version)
		return
	case *listPresets:
		if err := writePresetList(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	var data []byte
	var source string
	if *configPath != "" {
		// #nosec G304 -- 路徑由執行者以 -config 明確指定
		b, err := os.ReadFile(*configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "讀取設定檔 %s 失敗：%v\n", *configPath, err)
			os.Exit(1)
		}
		data, source = b, *configPath
	} else {
		name := choosePreset(*presetFlag, os.Args[0])
		b, err := presets.Get(name)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		data, source = b, "preset "+name
	}

	cfg, err := monitor.LoadConfig(data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "設定檔（%s）無效：%v\n", source, err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	wait := cfg.Start(ctx)

	hostname, _ := os.Hostname()
	p := tea.NewProgram(tui.New(cfg, hostname, version), tea.WithAltScreen())
	_, runErr := p.Run()

	// 停止所有 worker（含 pinger 與 ping 子行程）；最多等 2 秒
	cancel()
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "畫面執行失敗：%v\n", runErr)
		os.Exit(1)
	}
}
