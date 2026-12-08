package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"go-deadman/internal/monitor"
	"go-deadman/presets"
)

func TestChoosePreset(t *testing.T) {
	cases := []struct {
		flag, exe, want string
	}{
		{"", `C:\tools\go-deadman.exe`, presets.Default},
		{"", `C:\tools\go-deadman-tasks.exe`, "tasks"},
		{"", "/usr/local/bin/go-deadman-TASKS", "tasks"},
		{"", "/usr/local/bin/go-deadman-internet", "internet"},
		{"", "/usr/local/bin/tasks", presets.Default}, // 必須是 -<preset> 結尾
		{"internet", `C:\tools\go-deadman-tasks.exe`, "internet"},
		{"custom", "go-deadman", "custom"}, // 不存在的名稱交給 presets.Get 回報錯誤
	}
	for _, c := range cases {
		if got := choosePreset(c.flag, c.exe); got != c.want {
			t.Errorf("choosePreset(%q, %q) = %q, want %q", c.flag, c.exe, got, c.want)
		}
	}
}

func TestWritePresetList(t *testing.T) {
	var b strings.Builder
	if err := writePresetList(&b); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	names := presets.Names()
	if len(lines) != len(names) {
		t.Fatalf("%d lines for %d presets", len(lines), len(names))
	}
	// 每行依序對應一個 preset，且說明都從同一欄開始
	col := -1
	for i, l := range lines {
		data, _ := presets.Get(names[i])
		cfg, err := monitor.LoadConfig(data)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(l, names[i]+" ") || cfg.Description == "" || !strings.HasSuffix(l, cfg.Description) {
			t.Fatalf("line %d = %q, want preset %s with its description", i, l, names[i])
		}
		at := len(l) - len(cfg.Description)
		if col == -1 {
			col = at
		} else if at != col {
			t.Errorf("description of %s starts at column %d, want %d", names[i], at, col)
		}
	}
}

func TestResolveVersion(t *testing.T) {
	cases := []struct {
		ldflags, buildInfo, want string
	}{
		{"v1.2.3", "v9.9.9", "v1.2.3"},                                   // ldflags 優先
		{devVersion, "v1.4.0", "v1.4.0"},                                 // build info 帶有正式版本
		{"", "v1.4.0", "v1.4.0"},                                         // 空字串視同未設定
		{devVersion, "(devel)", devVersion},                              // 沒有 VCS 資訊的建置
		{devVersion, "", devVersion},                                     // 讀不到 build info
		{devVersion, "v0.0.0-20261208-abcdef", "v0.0.0-20261208-abcdef"}, // pseudo-version 照用
	}
	for _, c := range cases {
		if got := resolveVersion(c.ldflags, c.buildInfo); got != c.want {
			t.Errorf("resolveVersion(%q, %q) = %q, want %q", c.ldflags, c.buildInfo, got, c.want)
		}
	}
}

func TestPresetFromExeEveryName(t *testing.T) {
	// 每個 preset 都要能由執行檔名選到自己，即使另一個名稱是它的後綴（dns 之於 root-dns）
	for _, n := range presets.Names() {
		for _, exe := range []string{"go-deadman-" + n + ".exe", "/usr/local/bin/go-deadman-" + n, `C:\tools\GO-DEADMAN-` + strings.ToUpper(n) + ".EXE"} {
			if got := choosePreset("", exe); got != n {
				t.Errorf("choosePreset(%q) = %q, want %q", exe, got, n)
			}
		}
	}
}

// runResult 是一次 run 的結果；views 記錄 ui 收到的畫面（以固定大小渲染），nil 表示 ui 沒被呼叫
type runResult struct {
	code           int
	stdout, stderr string
	views          []string
}

// runWith 以假的 ui 執行 run：ui 立即返回 uiErr，不啟動真正的畫面
func runWith(t *testing.T, uiErr error, args ...string) runResult {
	t.Helper()
	var out, errOut strings.Builder
	var r runResult
	ui := func(m tea.Model) error {
		m, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
		r.views = append(r.views, m.View())
		return uiErr
	}
	// 給足時間讓 worker 確實停止，避免殘留 goroutine 影響之後的測試
	r.code = run(args, "go-deadman", &out, &errOut, ui, 10*time.Second)
	r.stdout, r.stderr = out.String(), errOut.String()
	return r
}

// writeConfig 寫出只含文件保留位址（不會解析名稱）的設定檔；worker 啟動後會因 ui 立即返回而被取消
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "targets.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const testConfig = "devices:\n  - name: doc-target\n    ip: \"192.0.2.1\"\n"

func TestRunVersion(t *testing.T) {
	want := "go-deadman " + resolveVersion(version, buildInfoVersion()) + "\n"
	for _, args := range [][]string{{"-version"}, {"-version", "-list-presets"}, {"-list-presets", "-version"}} {
		r := runWith(t, nil, args...)
		if r.code != 0 || r.stdout != want || r.stderr != "" || r.views != nil {
			t.Errorf("%v: %+v, want stdout %q", args, r, want)
		}
	}
}

func TestRunListPresets(t *testing.T) {
	r := runWith(t, nil, "-list-presets")
	if r.code != 0 || r.stderr != "" || r.views != nil {
		t.Fatalf("%+v", r)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	names := presets.Names()
	if len(lines) != len(names) {
		t.Fatalf("%d lines for %d presets:\n%s", len(lines), len(names), r.stdout)
	}
	for i, n := range names {
		if !strings.HasPrefix(lines[i], n+" ") {
			t.Errorf("line %d = %q, want preset %s", i, lines[i], n)
		}
	}
}

func TestRunConfigMissing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "missing.yaml")
	r := runWith(t, nil, "-config", p)
	if r.code != 1 || !strings.Contains(r.stderr, "讀取設定檔 "+p+" 失敗：") || r.views != nil {
		t.Errorf("%+v", r)
	}
}

func TestRunConfigInvalid(t *testing.T) {
	p := writeConfig(t, "devices: [")
	r := runWith(t, nil, "-config", p)
	if r.code != 1 || !strings.Contains(r.stderr, "設定檔（"+p+"）無效：") || r.views != nil {
		t.Errorf("%+v", r)
	}
	p = writeConfig(t, "devices: []\n")
	if r := runWith(t, nil, "-config", p); r.code != 1 || !strings.Contains(r.stderr, "設定檔（"+p+"）無效：") {
		t.Errorf("empty devices: %+v", r)
	}
}

func TestRunConfigOverridesPreset(t *testing.T) {
	p := writeConfig(t, testConfig)
	// -preset 指向不存在的名稱也不影響：有 -config 時不讀 preset
	r := runWith(t, nil, "-preset", "no-such-preset", "-config", p)
	if r.code != 0 || r.stderr != "" || len(r.views) != 1 {
		t.Fatalf("%+v", r)
	}
	if v := r.views[0]; !strings.Contains(v, "doc-target") || !strings.Contains(v, "192.0.2.1") {
		t.Errorf("ui did not receive the config:\n%s", v)
	}
}

func TestRunUnknownPreset(t *testing.T) {
	r := runWith(t, nil, "-preset", "no-such-preset")
	if r.code != 1 || !strings.Contains(r.stderr, `"no-such-preset"`) || r.views != nil {
		t.Fatalf("%+v", r)
	}
	for _, n := range presets.Names() {
		if !strings.Contains(r.stderr, n) {
			t.Errorf("error should list preset %s: %q", n, r.stderr)
		}
	}
}

func TestRunBadFlag(t *testing.T) {
	r := runWith(t, nil, "-no-such-flag")
	if r.code != 2 || !strings.Contains(r.stderr, "-no-such-flag") || !strings.Contains(r.stderr, "-preset") || r.views != nil {
		t.Errorf("%+v", r)
	}
	// -h 與 flag.ExitOnError 相同：印出說明、結束代碼 0
	if r := runWith(t, nil, "-h"); r.code != 0 || !strings.Contains(r.stderr, "Usage of go-deadman") || r.views != nil {
		t.Errorf("-h: %+v", r)
	}
}

func TestRunUIError(t *testing.T) {
	p := writeConfig(t, testConfig)
	r := runWith(t, errors.New("no tty"), "-config", p)
	if r.code != 1 || r.stderr != "畫面執行失敗：no tty\n" || len(r.views) != 1 {
		t.Errorf("%+v", r)
	}
}

func TestWaitTimeout(t *testing.T) {
	if !waitTimeout(func() {}, time.Second) {
		t.Error("a wait that returns should finish in time")
	}
	// 卡住的 worker：逾時後仍要返回，不能讓程式無法結束
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	start := time.Now()
	if waitTimeout(func() { <-release }, 20*time.Millisecond) {
		t.Error("a blocked wait should time out")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("timed out after %v", d)
	}
}

func TestRunPaletteFlag(t *testing.T) {
	plain := writeConfig(t, testConfig)
	withPalette := writeConfig(t, "palette: classic\n"+testConfig)
	cases := []struct {
		name string
		args []string
		want string // 頁尾結尾的配色名稱
	}{
		{"default", []string{"-config", plain}, monitor.DefaultPalette},
		{"flag", []string{"-config", plain, "-palette", "colorblind"}, "colorblind"},
		{"config", []string{"-config", withPalette}, "classic"},
		{"flag overrides config", []string{"-config", withPalette, "-palette=relative"}, "relative"},
	}
	for _, c := range cases {
		r := runWith(t, nil, c.args...)
		if r.code != 0 || r.stderr != "" || len(r.views) != 1 {
			t.Errorf("%s: %+v", c.name, r)
			continue
		}
		if f := footerOf(r.views[0]); !strings.HasSuffix(f, " · "+c.want+" ") {
			t.Errorf("%s: footer %q should end with %q", c.name, f, c.want)
		}
	}
}

func TestRunPaletteInvalid(t *testing.T) {
	p := writeConfig(t, "palette: classic\n"+testConfig)
	for _, v := range []string{"rainbow", "", "Classic"} {
		r := runWith(t, nil, "-config", p, "-palette", v)
		want := fmt.Sprintf("-palette %q 無效：必須是 %s 之一\n", v, strings.Join(monitor.Palettes, "、"))
		if r.code != 1 || r.stderr != want || r.views != nil {
			t.Errorf("-palette %q: %+v, want stderr %q", v, r, want)
		}
	}
	// -h 列出可用的配色
	r := runWith(t, nil, "-h")
	if !strings.Contains(r.stderr, "-palette") || !strings.Contains(r.stderr, strings.Join(monitor.Palettes, ", ")) {
		t.Errorf("help should list palettes: %q", r.stderr)
	}
}

// footerOf 回傳畫面最後一行（頁尾）
func footerOf(view string) string {
	return view[strings.LastIndex(view, "\n")+1:]
}

func TestRunProbeFlags(t *testing.T) {
	plain := writeConfig(t, testConfig)
	withProbe := writeConfig(t, "size: 300\ndf: true\n"+testConfig)
	cases := []struct {
		name string
		args []string
		want string // 頁尾中的封包設定
	}{
		{"default", []string{"-config", plain}, " · 56B · "},
		{"flags", []string{"-config", plain, "-size", "1472", "-df"}, " · 1472B DF · "},
		{"config", []string{"-config", withProbe}, " · 300B DF · "},
		{"size 0 keeps config", []string{"-config", withProbe, "-size", "0"}, " · 300B DF · "},
		{"flags override config", []string{"-config", withProbe, "-size", "128", "-df=false"}, " · 128B · "},
		{"bounds", []string{"-config", plain, "-size", strconv.Itoa(monitor.MaxSize)}, " · 65500B · "},
	}
	for _, c := range cases {
		r := runWith(t, nil, c.args...)
		if r.code != 0 || r.stderr != "" || len(r.views) != 1 {
			t.Errorf("%s: %+v", c.name, r)
			continue
		}
		if f := footerOf(r.views[0]); !strings.Contains(f, c.want) {
			t.Errorf("%s: footer %q lacks %q", c.name, f, c.want)
		}
	}
}

func TestRunSizeInvalid(t *testing.T) {
	p := writeConfig(t, testConfig)
	for _, size := range []int{-1, monitor.MinSize - 1, monitor.MaxSize + 1} {
		r := runWith(t, nil, "-config", p, "-size", strconv.Itoa(size))
		want := fmt.Sprintf("-size %d 無效：必須介於 %d 與 %d 之間\n", size, monitor.MinSize, monitor.MaxSize)
		if r.code != 1 || r.stderr != want || r.views != nil {
			t.Errorf("-size %d: %+v, want stderr %q", size, r, want)
		}
	}
	// 非數字由 flag 套件回報，結束代碼 2
	if r := runWith(t, nil, "-config", p, "-size", "big"); r.code != 2 || !strings.Contains(r.stderr, "-size") || r.views != nil {
		t.Errorf("-size big: %+v", r)
	}
}

func TestApplyProbeFlagsSetProbeError(t *testing.T) {
	// 未經 LoadConfig 的 Config：大小合法但 SetProbe 失敗
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	if err := applyProbeFlags(monitor.Config{}, fs, 128, false); err == nil || !strings.Contains(err.Error(), "無法套用 -size／-df：") {
		t.Errorf("err = %v", err)
	}
}
