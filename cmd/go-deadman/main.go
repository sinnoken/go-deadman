// go-deadman: multi-target ICMP latency, jitter and loss monitor TUI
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

// version is overridden at CI build time via -ldflags "-X main.version=...";
// when left at devVersion, resolveVersion falls back to the build-info module version.
var version = devVersion

const devVersion = "dev"

// resolveVersion prefers ldflags; otherwise the build-info module version (a VCS
// pseudo-version in a git checkout, with +dirty for uncommitted changes).
// "(devel)" (no VCS info) and "" fall back to dev.
func resolveVersion(ldflags, buildInfo string) string {
	if ldflags != "" && ldflags != devVersion {
		return ldflags
	}
	if buildInfo != "" && buildInfo != "(devel)" {
		return buildInfo
	}
	return devVersion
}

// buildInfoVersion returns the embedded main module version, or "" if unavailable.
func buildInfoVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return ""
}

// presetFromExe selects a preset from an executable renamed go-deadman-<preset>(.exe),
// so Windows users can double-click per-list copies. The longest match wins,
// otherwise go-deadman-root-dns would match dns first.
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

// choosePreset priority: -preset flag > executable name > presets.Default.
func choosePreset(flagValue, exe string) string {
	if flagValue != "" {
		return flagValue
	}
	if n := presetFromExe(exe, presets.Names()); n != "" {
		return n
	}
	return presets.Default
}

// presetInfos loads every embedded preset (name, target count, description); shared by -list-presets and the TUI menu.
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

// writePresetList prints "name  targets  description", aligning the name column.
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

// realUI runs the full-screen TUI until the user quits and returns the final model.
func realUI(m tea.Model) (tea.Model, error) {
	// Mouse reporting is off by default so terminal text selection works; press m in the UI for the wheel.
	// Output is wrapped in synchronized-output sequences so supporting terminals do not tear (see tui.SyncOutput).
	return tea.NewProgram(m, tea.WithAltScreen(), tea.WithOutput(tui.NewSyncOutput(os.Stdout))).Run()
}

// shutdown waits up to timeout for workers to stop; tests replace it to verify every preset switch waits.
var shutdown = waitTimeout

// run is the body of main and returns the exit code; args and streams are injected for tests.
// ui runs the TUI and blocks until exit, returning the final model; shutdownTimeout bounds each worker stop.
// If the user picks another preset in the UI, stop the workers, load it and run ui again.
func run(args []string, exe string, stdout, stderr io.Writer, ui func(tea.Model) (tea.Model, error), shutdownTimeout time.Duration) int {
	// Help, errors and warnings are English, consistent with the UI and README.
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
	glyphsFlag := fs.String("glyphs", "", "screen glyphs ("+strings.Join(monitor.GlyphModes, ", ")+"); auto is unicode; overrides glyphs: in the config (default "+monitor.DefaultGlyphs+")")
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

	// Every load (including preset switches) reapplies -size/-df/-palette/-glyphs and resolves glyphs auto to a concrete set.
	// Unknown-key warning: printed to stderr on load and shown in the status line (notice), then printed again
	// after the TUI exits because the first stderr output is scrolled away by the alt screen.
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
		notice = "" // only meaningful for -config; cleared after switching to a preset
		if warning != "" {
			_, _ = fmt.Fprint(stderr, warning)
			warning = "" // the config file is no longer in use; do not reprint
		}

		// Stop all workers (including pinger and ping child processes), waiting up to shutdownTimeout.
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
		// Settings changed at runtime (c, p/P, d, i/I) carry over to the new preset; stats restart.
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

// parseArgs parses the command line; when ok is false, run exits with code.
// Like flag.ExitOnError: -h exits 0, other errors exit 2 (fs already printed the usage).
// The only accepted positional argument is one .yaml/.yml file, treated as -config (as upa/deadman does);
// flag stops at the first non-flag, so flags after the file name are parsed again.
// Any other leftover argument is rejected rather than silently running the default preset.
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

// isConfigFile reports whether a positional argument is a YAML config file (extension is case-insensitive).
func isConfigFile(arg string) bool {
	ext := strings.ToLower(filepath.Ext(arg))
	return ext == ".yaml" || ext == ".yml"
}

// formatUnknownKeys builds the unknown-key warning (with trailing newline), e.g. "warning: my.yaml: ignoring unknown keys: intervall (line 2)".
func formatUnknownKeys(path string, keys []monitor.UnknownKey) string {
	list := make([]string, len(keys))
	for i, k := range keys {
		list[i] = k.String()
	}
	return fmt.Sprintf("warning: %s: ignoring unknown keys: %s\n", path, strings.Join(list, ", "))
}

// unknownKeysNotice is the short status-line hint (pure ASCII, safe for both glyph sets); the full list goes to stderr after exit.
func unknownKeysNotice(n int) string {
	if n == 1 {
		return "warning: 1 unknown config key (listed on exit)"
	}
	return fmt.Sprintf("warning: %d unknown config keys (listed on exit)", n)
}

// loadConfig reads the file at path, or the embedded preset when path is empty, and validates it.
// For a user file it also returns the unknown keys so the caller can warn; embedded presets are checked strictly by presets/rules_test.go and report none.
func loadConfig(path, preset string) (monitor.Config, []monitor.UnknownKey, error) {
	var data []byte
	source := path
	if path != "" {
		// #nosec G304 G703 -- the path is explicitly given via -config; reading it is the flag's purpose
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

// runtimeSettings are settings changeable in the UI that carry over across preset switches.
type runtimeSettings struct {
	palette  string
	glyphs   string // glyph set resolved at startup; kept by new presets, not re-detected
	probe    monitor.ProbeOptions
	interval time.Duration
}

// apply overlays the carried settings on a freshly loaded, not yet started cfg, overriding the new preset's own palette:, glyphs:, size:, df: and interval:.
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

// applyProbeFlags overrides size:/df:/timeout: from -size/-df/-timeout; call before cfg.Start.
// -size 0 and -timeout 0 keep the file's value; -df overrides only when explicitly given, so -df=false can turn off df: true.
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

// applyPaletteFlag overrides palette: from -palette, only when explicitly given (like -df);
// an explicit empty string is therefore invalid rather than silently ignored.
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

// applyGlyphsFlag overrides glyphs: from -glyphs, only when explicitly given (like -palette).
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

// resolveGlyphs maps auto to unicode; tests replace it to exercise both sets
var resolveGlyphs = tui.ResolveGlyphs

// waitTimeout waits for wait to return, up to timeout, and reports whether it finished in time.
// On timeout wait keeps running in the background and the program exits anyway.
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
