package main

import (
	"strings"
	"testing"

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
