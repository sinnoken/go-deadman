package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/sinnoken/go-deadman/internal/monitor"
	"github.com/sinnoken/go-deadman/presets"
)

func TestChoosePreset(t *testing.T) {
	cases := []struct {
		flag, exe, want string
	}{
		{"", `C:\tools\go-deadman.exe`, presets.Default},
		{"", `C:\tools\go-deadman-tasks.exe`, "tasks"},
		{"", "/usr/local/bin/go-deadman-TASKS", "tasks"},
		{"", "/usr/local/bin/go-deadman-internet", "internet"},
		{"", "/usr/local/bin/tasks", presets.Default}, // must end with -<preset>
		{"internet", `C:\tools\go-deadman-tasks.exe`, "internet"},
		{"custom", "go-deadman", "custom"}, // unknown name is left to presets.Get to report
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
	// one line per preset, descriptions start in the same column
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
		{"v1.2.3", "v9.9.9", "v1.2.3"},                                   // ldflags win
		{devVersion, "v1.4.0", "v1.4.0"},                                 // build info has a release version
		{"", "v1.4.0", "v1.4.0"},                                         // empty string counts as unset
		{devVersion, "(devel)", devVersion},                              // build without VCS info
		{devVersion, "", devVersion},                                     // build info unavailable
		{devVersion, "v0.0.0-20261208-abcdef", "v0.0.0-20261208-abcdef"}, // pseudo-version is used as is
	}
	for _, c := range cases {
		if got := resolveVersion(c.ldflags, c.buildInfo); got != c.want {
			t.Errorf("resolveVersion(%q, %q) = %q, want %q", c.ldflags, c.buildInfo, got, c.want)
		}
	}
}

func TestPresetFromExeEveryName(t *testing.T) {
	// every preset must be selectable by its exe name even if another name is its suffix (dns vs root-dns)
	for _, n := range presets.Names() {
		for _, exe := range []string{"go-deadman-" + n + ".exe", "/usr/local/bin/go-deadman-" + n, `C:\tools\GO-DEADMAN-` + strings.ToUpper(n) + ".EXE"} {
			if got := choosePreset("", exe); got != n {
				t.Errorf("choosePreset(%q) = %q, want %q", exe, got, n)
			}
		}
	}
}

// runResult is the outcome of one run; views holds the screens ui received (rendered at a fixed size), nil if ui was not called.
type runResult struct {
	code           int
	stdout, stderr string
	views          []string
}

// runWith runs run with a fake ui that returns uiErr immediately, without starting the real TUI.
func runWith(t *testing.T, uiErr error, args ...string) runResult {
	t.Helper()
	var out, errOut strings.Builder
	var r runResult
	ui := func(m tea.Model) (tea.Model, error) {
		m, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
		r.views = append(r.views, m.View())
		return m, uiErr
	}
	// give workers time to stop so no goroutine leaks into later tests
	r.code = run(args, "go-deadman", &out, &errOut, ui, 10*time.Second)
	r.stdout, r.stderr = out.String(), errOut.String()
	return r
}

// writeConfig writes a config with only documentation-reserved addresses (no name resolution); workers are cancelled when ui returns at once.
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
	if r.code != 1 || !strings.Contains(r.stderr, "cannot read config file "+p+": ") || r.views != nil {
		t.Errorf("%+v", r)
	}
}

func TestRunConfigInvalid(t *testing.T) {
	p := writeConfig(t, "devices: [")
	r := runWith(t, nil, "-config", p)
	if r.code != 1 || !strings.Contains(r.stderr, "invalid config ("+p+"): ") || r.views != nil {
		t.Errorf("%+v", r)
	}
	p = writeConfig(t, "devices: []\n")
	if r := runWith(t, nil, "-config", p); r.code != 1 || !strings.Contains(r.stderr, "invalid config ("+p+"): ") {
		t.Errorf("empty devices: %+v", r)
	}
}

func TestRunConfigOverridesPreset(t *testing.T) {
	p := writeConfig(t, testConfig)
	// a nonexistent -preset is irrelevant: -config skips presets
	r := runWith(t, nil, "-preset", "no-such-preset", "-config", p)
	if r.code != 0 || r.stderr != "" || len(r.views) != 1 {
		t.Fatalf("%+v", r)
	}
	if v := r.views[0]; !strings.Contains(v, "doc-target") || !strings.Contains(v, "192.0.2.1") {
		t.Errorf("ui did not receive the config:\n%s", v)
	}
}

// Positional args: one .yaml/.yml file is treated as -config and later flags still apply; any other leftover is rejected with exit code 2 (issue #20).
func TestRunPositionalConfig(t *testing.T) {
	p := writeConfig(t, testConfig)
	for _, args := range [][]string{{p}, {p, "-size", "128"}, {"-size", "128", p}, {"--", p}} {
		r := runWith(t, nil, args...)
		if r.code != 0 || r.stderr != "" || len(r.views) != 1 || !strings.Contains(r.views[0], "doc-target") {
			t.Errorf("%v: %+v", args, r)
		}
	}
	if r := runWith(t, nil, p, "-size", "128"); len(r.views) != 1 || !strings.Contains(footerOf(r.views[0]), " | 128B | ") {
		t.Errorf("flags after the config file must still apply: %+v", r)
	}

	yml := filepath.Join(t.TempDir(), "Targets.YML")
	if err := os.WriteFile(yml, []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := runWith(t, nil, yml); r.code != 0 || len(r.views) != 1 {
		t.Errorf(".YML: %+v", r)
	}

	// a missing file is reported like -config, not by running the default preset
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	if r := runWith(t, nil, missing); r.code != 1 || !strings.Contains(r.stderr, "cannot read config file "+missing) || r.views != nil {
		t.Errorf("missing: %+v", r)
	}
}

func TestRunRejectsLeftoverArgs(t *testing.T) {
	p := writeConfig(t, testConfig)
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"1.1.1.1"}, `unexpected argument "1.1.1.1"`},
		{[]string{"1.1.1.1", "8.8.8.8"}, `unexpected argument "1.1.1.1"`},
		{[]string{"-preset", "dns", "extra"}, `unexpected argument "extra"`},
		{[]string{p, "other.yaml"}, `unexpected argument "other.yaml"`},
		{[]string{p, "-size", "128", "x"}, `unexpected argument "x"`},
		{[]string{"-config", p, p}, "config file given twice"},
		{[]string{p, "-config", p}, "config file given twice"},
	}
	for _, c := range cases {
		r := runWith(t, nil, c.args...)
		if r.code != 2 || !strings.Contains(r.stderr, c.want) || r.views != nil {
			t.Errorf("%v: %+v, want code 2 and %q", c.args, r, c.want)
		}
	}
	if r := runWith(t, nil, "x"); !strings.Contains(r.stderr, "-h") {
		t.Errorf("leftover argument error should point at -h: %q", r.stderr)
	}
	// flag errors after the config file behave like ordinary flag errors
	if r := runWith(t, nil, p, "-no-such-flag"); r.code != 2 || !strings.Contains(r.stderr, "-no-such-flag") || r.views != nil {
		t.Errorf("bad flag after the config file: %+v", r)
	}
	if r := runWith(t, nil, p, "-h"); r.code != 0 || !strings.Contains(r.stderr, "[config.yaml]") || r.views != nil {
		t.Errorf("-h after the config file: %+v", r)
	}
}

// Unknown keys in a user config: loaded as usual, warned on stderr before the TUI starts (issue #25).
func TestRunWarnsUnknownKeys(t *testing.T) {
	p := writeConfig(t, "intervall: 5s\ndevices:\n  - name: doc-target\n    ip: \"192.0.2.1\"\n    hostname: x\n")
	var stderrAtUI, viewAtUI string
	var errOut strings.Builder
	ui := func(m tea.Model) (tea.Model, error) {
		stderrAtUI = errOut.String()
		sized, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 30})
		viewAtUI = ansi.Strip(sized.View())
		return m, nil
	}
	if code := run([]string{"-config", p}, "go-deadman", io.Discard, &errOut, ui, 10*time.Second); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errOut.String())
	}
	want := "warning: " + p + ": ignoring unknown keys: intervall (line 1), hostname (device 1, line 5)\n"
	if stderrAtUI != want {
		t.Errorf("stderr before the UI = %q, want %q", stderrAtUI, want)
	}
	// printed again after the TUI exits; the status line shows a short hint
	if got := errOut.String(); got != want+want {
		t.Errorf("stderr after exit = %q, want the warning twice", got)
	}
	if !strings.Contains(viewAtUI, "2 unknown config keys") {
		t.Errorf("notice missing from the view: %q", viewAtUI)
	}
	if unknownKeysNotice(1) != "warning: 1 unknown config key (listed on exit)" {
		t.Errorf("singular notice = %q", unknownKeysNotice(1))
	}
	// embedded presets do not warn; neither does a config without unknown keys
	if r := runWith(t, nil, "-preset", "dns"); r.code != 0 || r.stderr != "" {
		t.Errorf("preset: %+v", r)
	}
	if r := runWith(t, nil, "-config", writeConfig(t, testConfig)); r.code != 0 || r.stderr != "" {
		t.Errorf("clean config: %+v", r)
	}
}

func TestRunWarningNotReprintedAfterSwitch(t *testing.T) {
	p := writeConfig(t, "intervall: 5s\ndevices:\n  - name: doc-target\n    ip: \"192.0.2.1\"\n")
	steps := []func(tea.Model) (tea.Model, error){
		func(m tea.Model) (tea.Model, error) { return pickPreset(t, m, "dns"), nil },
		func(m tea.Model) (tea.Model, error) { return pickPreset(t, m, "root-dns"), nil },
		func(m tea.Model) (tea.Model, error) { return m, nil },
	}
	code, stderr, _, _ := switchRun(t, steps, "-config", p)
	if code != 0 {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
	if n := strings.Count(stderr, "ignoring unknown keys"); n != 2 {
		t.Errorf("warning printed %d times, want 2: %q", n, stderr)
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
	// -h prints usage and exits 0, like flag.ExitOnError
	if r := runWith(t, nil, "-h"); r.code != 0 || !strings.Contains(r.stderr, "Usage of go-deadman") || r.views != nil {
		t.Errorf("-h: %+v", r)
	}
}

func TestRunUIError(t *testing.T) {
	p := writeConfig(t, testConfig)
	r := runWith(t, errors.New("no tty"), "-config", p)
	if r.code != 1 || r.stderr != "UI error: no tty\n" || len(r.views) != 1 {
		t.Errorf("%+v", r)
	}
}

func TestWaitTimeout(t *testing.T) {
	if !waitTimeout(func() {}, time.Second) {
		t.Error("a wait that returns should finish in time")
	}
	// stuck worker: must still return after the timeout so the program can exit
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
		want string // palette name at the end of the footer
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
		if f := footerOf(r.views[0]); !strings.HasSuffix(f, " | "+c.want+" ") {
			t.Errorf("%s: footer %q should end with %q", c.name, f, c.want)
		}
	}
}

func TestRunPaletteInvalid(t *testing.T) {
	p := writeConfig(t, "palette: classic\n"+testConfig)
	for _, v := range []string{"rainbow", "", "Classic"} {
		r := runWith(t, nil, "-config", p, "-palette", v)
		want := fmt.Sprintf("invalid -palette %q: must be one of %s\n", v, strings.Join(monitor.Palettes, ", "))
		if r.code != 1 || r.stderr != want || r.views != nil {
			t.Errorf("-palette %q: %+v, want stderr %q", v, r, want)
		}
	}
	// -h lists the available palettes
	r := runWith(t, nil, "-h")
	if !strings.Contains(r.stderr, "-palette") || !strings.Contains(r.stderr, strings.Join(monitor.Palettes, ", ")) {
		t.Errorf("help should list palettes: %q", r.stderr)
	}
}

// footerOf returns the last screen line (the footer).
func footerOf(view string) string {
	return view[strings.LastIndex(view, "\n")+1:]
}

func TestRunProbeFlags(t *testing.T) {
	plain := writeConfig(t, testConfig)
	withProbe := writeConfig(t, "size: 300\ndf: true\n"+testConfig)
	cases := []struct {
		name string
		args []string
		want string // packet settings in the footer
	}{
		{"default", []string{"-config", plain}, " | 56B | "},
		{"flags", []string{"-config", plain, "-size", "1472", "-df"}, " | 1472B DF | "},
		{"config", []string{"-config", withProbe}, " | 300B DF | "},
		{"size 0 keeps config", []string{"-config", withProbe, "-size", "0"}, " | 300B DF | "},
		{"flags override config", []string{"-config", withProbe, "-size", "128", "-df=false"}, " | 128B | "},
		{"bounds", []string{"-config", plain, "-size", strconv.Itoa(monitor.MaxSize)}, " | 65500B | "},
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
		want := fmt.Sprintf("invalid -size %d: must be between %d and %d\n", size, monitor.MinSize, monitor.MaxSize)
		if r.code != 1 || r.stderr != want || r.views != nil {
			t.Errorf("-size %d: %+v, want stderr %q", size, r, want)
		}
	}
	// non-numeric values are reported by the flag package, exit code 2
	if r := runWith(t, nil, "-config", p, "-size", "big"); r.code != 2 || !strings.Contains(r.stderr, "-size") || r.views != nil {
		t.Errorf("-size big: %+v", r)
	}
}

func TestApplyProbeFlagsSetProbeError(t *testing.T) {
	// Config not passed through LoadConfig: size is valid but SetProbe fails
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	if err := applyProbeFlags(monitor.Config{}, fs, 128, false, 0); err == nil || !strings.Contains(err.Error(), "cannot apply -size/-df/-timeout: ") {
		t.Errorf("err = %v", err)
	}
}

// ---------------------------------------------------------
// Preset switching at runtime
// ---------------------------------------------------------

// pickPreset opens the preset menu in the UI, moves to name, presses Enter and returns the final model.
func pickPreset(t *testing.T, m tea.Model, name string) tea.Model {
	t.Helper()
	idx := slices.Index(presets.Names(), name)
	if idx < 0 {
		t.Fatalf("no preset %s", name)
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("o")})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyHome})
	for range idx {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("Enter on %s did not quit", name)
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("Enter on %s did not quit", name)
	}
	return m
}

// keys sends character keys in order.
func keys(m tea.Model, ks ...string) tea.Model {
	for _, k := range ks {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
	}
	return m
}

// switchRun runs run through a series of steps: the i-th ui call executes steps[i] (given the model rendered at 200x40).
// It returns the exit code, stderr, the screens each ui call received and the shutdown result (whether workers stopped in time).
func switchRun(t *testing.T, steps []func(tea.Model) (tea.Model, error), args ...string) (code int, stderr string, views []string, waits []bool) {
	t.Helper()
	prev := shutdown
	t.Cleanup(func() { shutdown = prev })
	shutdown = func(wait func(), timeout time.Duration) bool {
		ok := prev(wait, timeout)
		waits = append(waits, ok)
		return ok
	}
	ui := func(m tea.Model) (tea.Model, error) {
		if len(views) >= len(steps) {
			t.Fatalf("ui called %d times, want %d", len(views)+1, len(steps))
		}
		m, _ = m.Update(tea.WindowSizeMsg{Width: 200, Height: 60})
		views = append(views, m.View())
		return steps[len(views)-1](m)
	}
	var out, errOut strings.Builder
	code = run(args, "go-deadman", &out, &errOut, ui, 10*time.Second)
	return code, errOut.String(), views, waits
}

// markedPreset returns the preset marked as current in the menu, or "" if none.
func markedPreset(t *testing.T, m tea.Model) string {
	t.Helper()
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("o")})
	for _, l := range strings.Split(m.View(), "\n") {
		if i := strings.Index(l, "* "); i >= 0 {
			return strings.Fields(l[i+2:])[0]
		}
	}
	return ""
}

func TestRunSwitchesPresets(t *testing.T) {
	p := writeConfig(t, testConfig)
	var marks []string
	steps := []func(tea.Model) (tea.Model, error){
		func(m tea.Model) (tea.Model, error) {
			marks = append(marks, markedPreset(t, m))
			// palette, packet size, DF and interval changed at runtime must carry over (P and d clear stats, so press twice)
			m = keys(m, "c", "P", "P", "d", "d", "i")
			return pickPreset(t, m, "root-dns"), nil
		},
		func(m tea.Model) (tea.Model, error) {
			marks = append(marks, markedPreset(t, m))
			return pickPreset(t, m, "dns"), nil
		},
		func(m tea.Model) (tea.Model, error) {
			marks = append(marks, markedPreset(t, m))
			return keys(m, "q"), nil
		},
	}
	code, stderr, views, waits := switchRun(t, steps, "-config", p, "-size", "1472", "-palette", "classic")
	if code != 0 || stderr != "" || len(views) != 3 {
		t.Fatalf("code %d stderr %q views %d", code, stderr, len(views))
	}
	// every UI exit stops workers and waits
	if len(waits) != 3 || slices.Contains(waits, false) {
		t.Errorf("shutdown waits = %v, want 3 completed", waits)
	}
	// no current preset with -config; afterwards the preset switched to is marked
	if want := []string{"", "root-dns", "dns"}; !slices.Equal(marks, want) {
		t.Errorf("current presets = %q, want %q", marks, want)
	}
	if !strings.Contains(views[0], "doc-target") || strings.Contains(views[1], "doc-target") || !strings.Contains(views[1], "198.41.0.4") {
		t.Errorf("second run should show root-dns targets:\n%s", views[1])
	}
	// first run: command-line -size/-palette; later: runtime c, P, d, i carry over to every preset
	want1 := []string{"1472B ", "classic "}
	wantNext := []string{"1400B DF", monitor.Palettes[2] + " ", " " + nextStep(time.Second) + " "}
	for _, w := range want1 {
		if f := footerOf(views[0]); !strings.Contains(f, w) {
			t.Errorf("first footer %q lacks %q", f, w)
		}
	}
	for _, v := range views[1:] {
		for _, w := range wantNext {
			if f := footerOf(v); !strings.Contains(f, w) {
				t.Errorf("footer after switching %q lacks %q", f, w)
			}
		}
	}
}

// nextStep is the next interval after cur in monitor.IntervalSteps (the first longer step).
func nextStep(cur time.Duration) string {
	for _, s := range monitor.IntervalSteps {
		if s > cur {
			return s.String()
		}
	}
	return monitor.IntervalSteps[0].String()
}

func TestRunSwitchReappliesFlags(t *testing.T) {
	steps := []func(tea.Model) (tea.Model, error){
		func(m tea.Model) (tea.Model, error) { return pickPreset(t, m, "root-dns"), nil },
		func(m tea.Model) (tea.Model, error) { return pickPreset(t, m, "ix"), nil },
		func(m tea.Model) (tea.Model, error) { return m, nil },
	}
	code, stderr, views, waits := switchRun(t, steps, "-preset", "dns", "-size", "512", "-df", "-palette", "colorblind")
	if code != 0 || stderr != "" || len(views) != 3 || len(waits) != 3 {
		t.Fatalf("code %d stderr %q views %d waits %v", code, stderr, len(views), waits)
	}
	for i, v := range views {
		f := footerOf(v)
		if !strings.Contains(f, "512B DF") || !strings.Contains(f, "colorblind ") || !strings.Contains(f, " 1s ") {
			t.Errorf("run %d: footer %q should keep the flag settings", i, f)
		}
	}
}

func TestRunSwitchUIError(t *testing.T) {
	steps := []func(tea.Model) (tea.Model, error){
		func(m tea.Model) (tea.Model, error) { return pickPreset(t, m, "root-dns"), nil },
		func(m tea.Model) (tea.Model, error) { return m, errors.New("no tty") },
	}
	code, stderr, views, waits := switchRun(t, steps, "-preset", "dns")
	if code != 1 || stderr != "UI error: no tty\n" || len(views) != 2 || len(waits) != 2 {
		t.Errorf("code %d stderr %q views %d waits %v", code, stderr, len(views), waits)
	}
}

func TestRuntimeSettingsApplyErrors(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	if err := (runtimeSettings{probe: monitor.ProbeOptions{Size: 1}, interval: time.Second}).apply(&cfg); err == nil || !strings.Contains(err.Error(), "cannot keep the probe settings: ") {
		t.Errorf("bad probe: %v", err)
	}
	if err := (runtimeSettings{probe: monitor.ProbeOptions{Size: 56}, interval: time.Nanosecond}).apply(&cfg); err == nil || !strings.Contains(err.Error(), "cannot keep the probe interval: ") {
		t.Errorf("bad interval: %v", err)
	}
	s := runtimeSettings{palette: "classic", glyphs: "ascii", probe: monitor.ProbeOptions{Size: 128, DF: true}, interval: 2 * time.Second}
	if err := s.apply(&cfg); err != nil || cfg.Palette != "classic" || cfg.Glyphs != "ascii" || cfg.Probe() != s.probe || cfg.CurrentInterval() != s.interval {
		t.Errorf("apply: %v %+v", err, cfg)
	}
}

func TestTimeoutFlag(t *testing.T) {
	cfg, err := monitor.LoadConfig([]byte("timeout: 3s\n" + testConfig))
	if err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	if err := applyProbeFlags(cfg, fs, 0, false, 0); err != nil || cfg.Probe().Timeout != 3*time.Second {
		t.Fatalf("-timeout 0 keeps the config: %v, %s", err, cfg.Probe().Timeout)
	}
	if err := applyProbeFlags(cfg, fs, 0, false, 2*time.Second); err != nil || cfg.Probe().Timeout != 2*time.Second {
		t.Fatalf("-timeout overrides the config: %v, %s", err, cfg.Probe().Timeout)
	}

	p := writeConfig(t, testConfig)
	if r := runWith(t, nil, "-config", p, "-timeout", "2s"); r.code != 0 || r.stderr != "" {
		t.Errorf("-timeout 2s: %+v", r)
	}
	for _, bad := range []string{"50ms", "2m"} {
		r := runWith(t, nil, "-config", p, "-timeout", bad)
		if r.code != 1 || !strings.Contains(r.stderr, "invalid -timeout ") || r.views != nil {
			t.Errorf("-timeout %s: %+v", bad, r)
		}
	}
	if r := runWith(t, nil, "-config", p, "-timeout", "soon"); r.code != 2 {
		t.Errorf("-timeout soon: %+v", r)
	}
}

// fakeResolveGlyphs makes auto resolve to the given name and records every input
func fakeResolveGlyphs(t *testing.T, auto string) *[]string {
	t.Helper()
	prev := resolveGlyphs
	t.Cleanup(func() { resolveGlyphs = prev })
	var seen []string
	resolveGlyphs = func(mode string) string {
		seen = append(seen, mode)
		if mode == monitor.DefaultGlyphs {
			return auto
		}
		return mode
	}
	return &seen
}

// glyphsOf infers the glyph set from the rule under the header.
func glyphsOf(view string) string {
	lines := strings.Split(view, "\n")
	switch {
	case len(lines) > 2 && strings.HasPrefix(lines[2], "───"):
		return "unicode"
	case len(lines) > 2 && strings.HasPrefix(lines[2], "---"):
		return "ascii"
	}
	return "?"
}

func TestRunGlyphsFlag(t *testing.T) {
	plain := writeConfig(t, testConfig)
	withASCII := writeConfig(t, "glyphs: ascii\n"+testConfig)
	withUnicode := writeConfig(t, "glyphs: unicode\n"+testConfig)
	cases := []struct {
		name, auto string
		args       []string
		resolved   string // value passed to resolveGlyphs
		want       string
	}{
		{"default auto (resolves to ascii)", "ascii", []string{"-config", plain}, "auto", "ascii"},
		{"default auto (resolves to unicode)", "unicode", []string{"-config", plain}, "auto", "unicode"},
		{"flag", "ascii", []string{"-config", plain, "-glyphs", "unicode"}, "unicode", "unicode"},
		{"config", "unicode", []string{"-config", withASCII}, "ascii", "ascii"},
		{"flag overrides config", "unicode", []string{"-config", withASCII, "-glyphs=unicode"}, "unicode", "unicode"},
		{"flag auto overrides config", "ascii", []string{"-config", withUnicode, "-glyphs", "auto"}, "auto", "ascii"},
	}
	for _, c := range cases {
		seen := fakeResolveGlyphs(t, c.auto)
		r := runWith(t, nil, c.args...)
		if r.code != 0 || r.stderr != "" || len(r.views) != 1 {
			t.Errorf("%s: %+v", c.name, r)
			continue
		}
		if got := glyphsOf(r.views[0]); got != c.want {
			t.Errorf("%s: glyphs %s, want %s:\n%s", c.name, got, c.want, r.views[0])
		}
		if !slices.Equal(*seen, []string{c.resolved}) {
			t.Errorf("%s: resolveGlyphs got %q, want [%q]", c.name, *seen, c.resolved)
		}
	}
}

func TestRunGlyphsInvalid(t *testing.T) {
	p := writeConfig(t, "glyphs: ascii\n"+testConfig)
	for _, v := range []string{"emoji", "", "ASCII"} {
		r := runWith(t, nil, "-config", p, "-glyphs", v)
		want := fmt.Sprintf("invalid -glyphs %q: must be one of %s\n", v, strings.Join(monitor.GlyphModes, ", "))
		if r.code != 1 || r.stderr != want || r.views != nil {
			t.Errorf("-glyphs %q: %+v, want stderr %q", v, r, want)
		}
	}
	r := runWith(t, nil, "-h")
	if !strings.Contains(r.stderr, "-glyphs") || !strings.Contains(r.stderr, strings.Join(monitor.GlyphModes, ", ")) {
		t.Errorf("help should list glyph modes: %q", r.stderr)
	}
}

// The glyph set is fixed at first load and kept across preset switches (embedded presets have no glyphs:)
func TestRunSwitchKeepsGlyphs(t *testing.T) {
	fakeResolveGlyphs(t, "unicode")
	p := writeConfig(t, "glyphs: ascii\n"+testConfig)
	steps := []func(tea.Model) (tea.Model, error){
		func(m tea.Model) (tea.Model, error) { return pickPreset(t, m, "root-dns"), nil },
		func(m tea.Model) (tea.Model, error) { return pickPreset(t, m, "dns"), nil },
		func(m tea.Model) (tea.Model, error) { return m, nil },
	}
	code, stderr, views, _ := switchRun(t, steps, "-config", p)
	if code != 0 || stderr != "" || len(views) != 3 {
		t.Fatalf("code %d stderr %q views %d", code, stderr, len(views))
	}
	for i, v := range views {
		if got := glyphsOf(v); got != "ascii" {
			t.Errorf("run %d: glyphs %s, want ascii", i, got)
		}
	}
}
