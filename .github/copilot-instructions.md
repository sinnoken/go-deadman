# Copilot instructions

## Build, test, and lint

Requires Go 1.26+ (`go.mod`: `go 1.26.0`); `go.mod` and `go.sum` are
committed, so no setup step is needed. Every
`presets/*.yaml` is embedded and chosen at runtime:

```sh
go build -trimpath -ldflags="-s -w" -o go-deadman ./cmd/go-deadman
./go-deadman -preset tasks        # default: internet (or go-deadman-<preset> exe name)
./go-deadman -config other.yaml   # external file instead of a preset
```

Validation (mirrors CI in `.github/workflows/build.yml`):

```sh
go mod tidy -diff
gofmt -l .
go vet ./... && GOOS=windows go vet ./... && GOOS=darwin go vet ./...
go test -race -shuffle=on -count=1 -cover ./...   # CI gates: internal/monitor >= 80%, internal/tui >= 90%
golangci-lint run --timeout=5m   # linters configured in .golangci.yml
govulncheck ./...
gosec ./...
```

Run a single test with `go test ./internal/monitor -run '^TestName$' -count=1`.

CI jobs run in parallel: "Test (race, coverage)" (tidy, gofmt, then race
tests and the coverage gate in a single `go test`), "Lint and security scan"
(golangci-lint, which also runs govet, for linux/darwin/windows; govulncheck
and gosec, whose binaries are cached by tool and Go version) and "Test on
windows-latest". The gate job "Test, lint and security scan" aggregates the first
two; it and "Test on windows-latest" are the required checks in the `main`
ruleset, so change the ruleset before renaming either. macOS tests have their
own workflow (`macos.yml`), so a missing macOS runner (GitHub cancels the job
after 15 minutes) does not fail the CI run. It runs on pushes to main that touch
Go code, modules or presets, on tags and on manual dispatch; it is not a
required check, and releases do not wait for it (darwin binaries are
cross-compiled on ubuntu; waiting once held a release for hours). Pull requests
only lint macOS-specific code (`icmp_darwin.go`) with GOOS=darwin; before merging
a change to it, run `gh workflow run macOS --ref <branch>`. OS tests are separate named jobs, not
a matrix: a matrix job skipped by `if` reports an unexpanded name that never
matches a required check.
Pull requests have no `paths-ignore` (a skipped required check would block
docs-only PRs), concurrency cancels superseded PR runs, and every job sets
`timeout-minutes`. A weekly `schedule` run on main executes only test, lint
(govulncheck) and the gate; OS tests, build and release skip it.

On `v*` tags or manual dispatch CI builds one zip per platform (Windows amd64,
macOS arm64, Linux amd64/arm64; `CGO_ENABLED=0`). Release builds pin an exact
Go patch version in `setup-go` (test/lint jobs follow `stable`); bump it
deliberately after CI passes on that version. The tag is injected via
`-X main.version` and `go-winres make --in winres/winres.json --out
cmd/go-deadman/rsrc --product-version/--file-version`;
binaries get a build-provenance attestation only for tags and `main` (dispatch
from another branch builds without attesting); tags must be reachable from
`origin/main` or build and release fail. Tag-derived values reach `run:`
scripts only through `env:`, never `${{ }}` inside the script. Without ldflags `main.version`
stays the sentinel `dev` and `resolveVersion` falls back to the module version
from `runtime/debug` build info: inside a git checkout that is Go's VCS
pseudo-version (with `+dirty` for uncommitted changes); without VCS info it is
`(devel)` and the result stays `dev`. Releases need no code change. The module
path is `github.com/sinnoken/go-deadman`, so
`go install github.com/sinnoken/go-deadman/cmd/go-deadman@latest` works and
reports the module version from build info.

## Architecture

- `cmd/go-deadman` — flags (`-preset`, `-config`, `-list-presets`,
  `-size`, `-df`, `-timeout`, `-palette`, the deprecated no-op `-glyphs`,
  `-version`), `choosePreset` (flag > `go-deadman-<preset>` exe name >
  `presets.Default`), `monitor.LoadConfig`, `cfg.Start(ctx)`, `tui.New`.
  `parseArgs` accepts one leftover `.yaml`/`.yml` argument as `-config`
  (flags after it are parsed again) and rejects any other leftover argument,
  or a second config file, with exit code 2. For a `-config` file,
  `loadConfig` returns `monitor.UnknownKeys` (top-level and per-device keys not
  in the `Config`/`Device` yaml tags; runtime fields are tagged `yaml:"-"` and
  count as unknown); `run` prints the warning on stderr before the TUI starts,
  pins a short ASCII notice in the status line via `tui.WithNotice` for the
  whole run (first load only), and prints the warning again after the TUI
  exits; the file still loads. Embedded presets are checked strictly by
  `presets/rules_test.go` instead.
- Language: code comments are English and concise (say why, not what; keep
  invariants); README, TUI text, `-h` and every user-facing CLI/config error
  or warning are English. Preset YAML header comments stay Chinese.
- `cmd/go-deadman` `writePresetList` — `-list-presets` prints name, target count
  and `description`, aligned.
- `presets` — embeds `*.yaml` (22 presets: `internet` overview, `tasks` LAN
  template, 20 themed lists); `Names()`, `Get(name)`, `Default`.
- `internal/monitor`
  - `config.go` — `LoadConfig` parses, defaults and validates, marks entries
    whose name starts with `---` as separators (`"--- Cloud edge"` carries the
    group name returned by `SeparatorLabel`; `presets/rules_test.go` requires
    labels to be short printable ASCII, unique, and all-or-none per preset).
    `palette:` is `relative` (default), `classic` or `colorblind`. Optional top-level `description`; a device needs
    `name`, `ip` or `host` (`host` = hostname to resolve, `name` then is only
    the label; `ip` and `host` are mutually exclusive). `Config.Start(ctx)` launches one worker per target
    and returns a `wait` func. `main` cancels the context on quit, which stops
    pingers, `ping` child processes and DNS retries.
    Anything the renderer reads without the lock must be set here, before
    workers start.
  - `stats.go` — `Device.UpdateStats` is the only place probe results are
    recorded (loss, SNT, last RTT/`LastOK`, moving average, jitter, history).
    `Device.Snapshot` gives the renderer a consistent copy;
    `Snapshot.WindowLossRate` computes loss over the last `WindowSize` (50)
    settled probes from `History` (a compile-time check enforces
    `HistSize >= WindowSize`); `Updates()` signals data changes.
  - Workers, split by responsibility: `worker.go` (`runDevice`,
    `deviceWorker`, staggering, `sleepCtx`, `probeTimeout`, native-retry
    backoff, `waitNext`), `resolve.go` (DNS resolve/refresh, reverse lookup,
    `lookupIP`/`lookupAddr` seams), `native.go` (`echoSession`, pro-bing
    session, `probeTracker`, `runNative`, `effectiveDF`) and `fallback.go`
    (system `ping`: `pingArgs`, `pingName`, `runPing`, `fallbackWorker`,
    `parsePing`/`parseRTT`).
    `Config.Start` builds one `worker{d, jitter, probe}` per target;
    `runDevice`, `deviceWorker`, `runNative`, `fallbackWorker`, `waitNext`
    and `pingUntilChanged` are its methods. `runDevice` parses the address
    once into a `netip.Addr` (resolved addresses are unmapped to plain IPv4),
    and the session constructors (`newEchoSession`), `runPing`, `pingArgs`,
    `pingName` and `effectiveDF` take that `netip.Addr`; `Device.IP` stays a
    string, and `LoadConfig` still validates it with `net.ParseIP` (which
    rejects zones).
    `runDevice` fills a missing name (reverse DNS) or IP (resolving
    `host`, else `name`, retrying with backoff; `preferIPv4` picks the first
    IPv4 because Windows non-admin has a native path only for IPv4). An
    IP-only target starts probing at once; `fillNameByPTR` runs the reverse
    lookup in its own goroutine, capped by `reverseLookupTimeout` (2 s), and
    `runDevice` waits for it before returning. Resolved targets are looked up
    again every `dnsRefresh` (5 min; `followAddress`/`waitAddressChange`): when
    the current address is no longer anywhere in the answer (a rotated
    multi-A answer is not a change), the worker is cancelled and restarted on
    the new IP (`Device.IP` updated, statistics and epoch kept); a failed
    re-resolve keeps the old address and does not set `DNSFail`. Then `deviceWorker` runs `runNative`: an
    `echoSession` (pro-bing in infinite mode) whose send/receive callbacks share
    one channel into `probeTracker`, which settles each sequence number exactly
    once (reply → success, `probeTimeout` → loss, late reply → ignored). pro-bing
    v0.9.1 does not advance the sequence after a failed send and re-sends the
    same seq next round, so `probeTracker.sent` settles a still-pending seq as
    a loss when it is sent again (a repeat within half an interval is the same
    probe). On
    Windows, IPv4 sessions use `IcmpSendEcho` (no admin needed, RTT timed with
    `QueryPerformanceCounter`, because `time.Now` is too coarse for loopback
    and LAN; `icmp_windows.go`). `IcmpSendEcho` blocks until timeout and
    cannot be interrupted, so each call runs in its own goroutine: `Stop`
    makes `Run` return at once and that goroutine closes the handle after
    the call ends. Windows-only code compiles and runs only on Windows
    (local or the windows-latest CI job). If the
    session can't start or stops on its own, `fallbackWorker` shells out to
    `ping` (`pingArgs` per OS) and parses output with `parseRTT`. macOS
    `ping` is IPv4-only, so `pingName` picks `ping6` for IPv6 there; it has
    no timeout flag (its `-W`/`-t` are node-information queries), so
    `pingArgs` passes only `-c 1 -s <size>` and `systemPing`'s context
    timeout (timeout + 500 ms) ends it. When `Run` failed
    transiently (`nativeFailed`, e.g. the first send fails because the
    network is not up yet), the fallback returns `fallbackRetryNative` after a
    backoff (`nextNativeRetry`, 30 s doubling to 2 min, checked at the start of
    a round) and `deviceWorker` tries native again; failing to open the ICMP
    socket (`permanentNativeError`) or create the session is not retried until
    the probe settings change.
  - Seams for tests: `newEchoSession`, `runPing` (defaults to `systemPing`,
    which `ping_system_test.go` runs for real against 127.0.0.1 and a
    blackhole on every CI OS), `lookupIP`, `lookupAddr`,
    `dnsRetryMin/Max`, `dnsRefresh` are package variables. Timed worker tests run inside
    `testing/synctest` (fake time, no sleeps): replace seams on the outer `t`
    so they are restored only after `synctest.Test` returns and every bubble
    goroutine has exited; start workers in the bubble with `goWorker`. Call
    `LoadConfig` inside the bubble (its change signals must belong to
    the bubble); tests that skip `LoadConfig` pass `newTestProbe(interval)`, also
    built inside the bubble (workers have no nil-probe path). Give test devices a `name` (an IP-only device does a real
    reverse lookup). `newEchoSession`, `runPing` and `pingArgs` take the
    current `ProbeOptions`.
  - Every native (re)build — start-up, SetInterval, SetProbe — and overdue
    fallback rounds after an interval change first wait a random offset up to
    min(interval, 1s) (`staggerWait`, seam `staggerDelay`), so targets never
    fire in one burst.
  - Interval: `Config.SetInterval` changes the probe interval at runtime and
    closes `intervalChanged` without bumping the generation, so sessions
    rebuild with the new interval but statistics and in-flight results are
    kept (probes left unanswered by the stopped session are dropped, not
    counted as loss); the fallback keeps looping and recomputes its wait.
  - Timeout: `ProbeOptions.Timeout` (`timeout:` / `-timeout`, 100ms-60s) is
    fixed when set; otherwise `probeTimeout` = clamp(interval, 1s, 5s), so
    60 s / 300 s intervals still detect loss within 5 s.
  - Probe options (`probe.go`): `Config.SetProbe` stores `{Size, DF, Timeout}`, cancels
    the generation context (`genCtx`; a fallback ping stops via
    `context.AfterFunc`, no watcher goroutine) and bumps each device's probe epoch while resetting its
    stats. Workers rebuild their native session (or cancel an in-flight
    system ping) on the change; results go through `Device.record(epoch, …)`
    so anything measured under the old options is dropped. The epoch only
    moves forward: `resetForProbe` ignores a generation not newer than the
    device's, so a late reset from an older `SetProbe` cannot strand the
    target at SNT 0. DF applies to IPv4
    only. pro-bing sets DF on Linux only. Windows uses its own `IcmpSendEcho`
    session and macOS its own unprivileged ICMP datagram session
    (`icmp_darwin.go`, `IP_DONTFRAG`, 256 KiB socket buffers so EMSGSIZE means
    DF, random ID + 64-bit token to tell its replies apart, packet code in the
    untagged `icmp_echo.go`); other OSes (e.g. FreeBSD), or a native session
    that cannot open, fall back to the system ping for an IPv4 DF target
    (`-D` on macOS, `-f` on Windows, `-M do` on Linux; busybox has no `-M`). Windows native passes `IP_OPTION_INFORMATION{Flags: IP_FLAG_DF}`
    and reads status 11009 as frag-needed; pro-bing's EMSGSIZE send error and
    the system ping's ASCII "frag needed / message too long / needs to be
    fragmented / mtu=" (`parsePing`, only when DF is on) record FRAG via
    `RecordFragNeeded`. pro-bing logs through `NoopLogger` so it cannot write
    to the TUI.
- `internal/tui`
  - `bindings.go` — the single `bindings` table: each row has its keys, help
    row, optional footer hint and one handler (`run`, `confirm` for
    destructive keys, or `scroll`). `handleKey`, `scrollTo` (shared with the
    menu cursor), the help rows and the footer hints all come from it; add a
    key here, not in `handleKey`. `global` rows (quit) work on every screen.
    Screen-specific keys (Esc in help, Enter/Esc/o in the menu) and the
    menu/help/confirm footers stay in `helpKey`, `menuKey` and `footer`.
  - `screen.go` — `m.screen()` (`screenRows` / `screenHelp` / `screenMenu`)
    is the one place that ranks the modes (menu over help over rows); keys,
    the mouse wheel, `View` and the footer switch on it. `frame` draws the
    status line, header, rule and footer around a `body` (header text, lines,
    scroll info) from `rowsBody`, `helpBody` or `menuBody`; a new pane is one
    more screen and body provider. Frozen (`z`) is not a screen: it only
    swaps the rows' data source and adds a status item.
  - `tui.go` — Bubble Tea model, `handleKey`, `View`, `renderRow`. Redraws on
    `monitor.Updates()`, throttled to `renderFPS`; rows beyond
    `height - chromeRows` (5) scroll via `offset`. `c` cycles the palette
    (no reset); `-palette` / `palette:` set the start value. On
    `WindowSizeMsg` the width goes through `layoutWidth`: with
    `spareLastColumn` (default on Windows only) the screen is laid out one
    column narrower, so nothing is written to the last column, where legacy
    conhost wraps at once and one wide glyph would scroll the screen (#83).
    Tests switch the variable to cover both widths on every OS.
  - `chrome.go` — the top status line (` go-deadman <ver> · <host> · <probe
    mode>` on the left, `N targets · L with loss · D down` on the right,
    dropped item by item when narrow), group headers for labelled separators
    (`── Name ───`, plain `---` stays a dashed line), and the two-zone footer
    (key hints left; `Rows · Sort · interval · size[ DF] · window · ms ·
    palette` right-aligned, dropped by importance before keys are cut).
    The status line and footer have no ambiguous-width characters: their
    fixed texts are ASCII (`Up/Dn`, `+/-10%`, `Sort: RTT desc`), and
    `stripAmbiguous` replaces East Asian Ambiguous runes (wide CJK stays) in
    hostname, version and notice. They span the full width, so a glyph drawn
    2 cells wide wraps the last line and scrolls the screen (#83).
    `TestChromeIsASCII` checks every `forEachModeView` mode.
  - `layout.go` — `colMode` (`Tab`: HOSTNAME+ADDRESS → HOSTNAME → ADDRESS) and
    `computeLayout(width, colMode, lossW)`, which assigns widths by priority so
    no line exceeds the terminal width. Columns drop in the order HISTORY, JIT,
    AVG, ADDRESS, LOSS; the first column and RTT always stay.
  - `format.go` — `lossMode` (`l`: `LOSS50` → `LOSS` → `LOST/SNT`),
    `formatLoss`, `lossStyle`, `lossCellStyle` (`LOSS50` is dim until the window
    holds `WindowSize` probes), `compactCount`, `fmtMs`.
  - `history.go` — `renderHistory`, `barLevel`, palettes. `relative`
    (default) and `colorblind` compare each sample with the target's own
    baseline (median successful RTT in History): slow = > 1.5× baseline and
    > max(3×jitter, 10 ms) above it; normal/slow are green/yellow or
    teal (73)/violet (177). `classic` keeps absolute <50/<150 ms
    green/yellow/red. Loss, FAIL and FRAG are red in every palette. The
    baseline is computed once per row per frame (`paintFor`).
  - `glyphs.go` — the single `glyphs` table defines every non-ASCII glyph on
    screen (`▁…█`, `─│┌┐└┘`, `▼▲`, `↑↓`, `—`); they are East Asian
    Ambiguous width, so never write these runes directly. Box corners are
    square because Windows console fonts lack the arc corners and fall back to
    a wide font that wraps menu rows (issue #63). The ASCII glyph set was
    removed in v1.23.0 (#67); `-glyphs` stays as a deprecated no-op that warns
    for `ascii`, and a `glyphs:` config key is reported as an unknown key.
    `forEachModeView` (in the tui tests) enumerates every screen mode for the width tests.
  - `alert.go` — on each `dataMsg`, `trackStates` compares every target's
    up/down state with the last one: a change (or a first result that is a
    failure) reverses the row for `flashDur` (red going down, green on
    recovery), and the terminal tab title shows `go-deadman — N down`. Ticks
    (`flashEndMsg`) are scheduled only while a flash is active, so the
    dashboard stays redraw-on-change otherwise. Tests inject a clock via
    `model.now`.
  - `sort.go` — `s` / `S` step forward / back through config order → LOSS ▼
    → LOSS ▲ → RTT ▼ → RTT ▲ → AVG ▼ → AVG ▲ → JIT ▼ → JIT ▲ (`nextSort`);
    `▼` is worst first with no-value rows on top, `▲` best first with those
    rows last. LOSS uses the current loss mode. Tie-breakers: LOSS→AVG,
    RTT→AVG, AVG→LOSS, JIT→AVG, then config order (stable sort); AVG rather
    than the last RTT so equal-loss rows do not reorder every second.
    Sorting works on Snapshots in `View`, never reorders `cfg.Devices`, and
    hides separators.
  - `help.go` — `?` replaces the rows with the key list; `?`/Esc close it and
    other keys except quit and the scroll keys are ignored while it is open.
    `helpLines` wraps descriptions (`wrapText`) onto continuation lines aligned
    with the description column, never truncating; below ~45 columns the key
    sits on its own line. The help scrolls by `model.helpOff` with the same
    keys as the rows (`scrollTo`, shared with the menu cursor) and the footer
    shows `Lines a-b/n` (issue #24). `forEachModeView` covers the scrolled help.
  - `confirm.go` — keys that wipe statistics (bindings with `confirm`: `r`,
    `p`, `P`, `d`) need a second press of the same key within `confirmWindow`
    (2 s): the first press stores `model.confirm` and the footer shows the
    prompt (e.g. `Press p again for 256B (resets statistics)`); any other key
    cancels. One `confirmEndMsg` tick (matched by `seq`) is scheduled per
    prompt, so nothing redraws on a timer otherwise. A step key already at the
    end of its list does nothing and does not prompt (issue #21).
  - `spinner.go` — targets resolving or awaiting their first result animate
    `|/-\` at 10 fps; the tick runs only while such a target exists.
  - `syncout.go` — `NewSyncOutput` wraps stdout for `realUI`: every Write
    goes out as one `CSI ?2026h … ?2026l` (synchronized output) so supporting
    terminals show whole frames; it forwards Read/Write/Close/Fd only (do not
    embed `*os.File`, whose `WriteString` would bypass the brackets) so tea
    still detects the TTY.
  - HISTORY is painted in runs of equal colour (`tone`), one `Render` per run;
    `BenchmarkView` (31 / 254 / 1000 targets) reports ns, allocs and
    bytes per frame.
  - `keys.go` — `normalizeKey` maps input-method keys before dispatch:
    full-width ASCII (U+FF01–FF5E, U+3000) to half-width and single Zhuyin
    symbols to the Daqian-layout key. Safe because the app has no text input;
    revisit if a text field (e.g. menu filtering) is added.
  - `z` freezes the display: `model.frozen` holds each target's Snapshot from
    the key press and `rows()` renders those (probing continues, flashes are
    suppressed, the spinner stops, the status line shows `FROZEN (z)`). Mouse
    capture is off by default (`realUI` does not enable it) so text can be
    selected; `m` toggles it with `tea.EnableMouseCellMotion` / `tea.DisableMouse`.
  - `r` (pressed twice, see `confirm.go`) calls `monitor.(*Device).ResetStats`
    on every target; the mouse wheel scrolls 3 rows (only after `m` turns
    mouse capture on).
  - `i` / `I` step through `monitor.IntervalSteps` (500ms 1s 2s 5s 1m 5m) via
    `Config.SetInterval`: no stats reset; the footer shows
    `Config.CurrentInterval()`. `p` / `P` (`SizeSteps`) and `i` / `I` clamp at
    the ends of their lists (`nextStep` returns the current value) instead of
    wrapping around.
  - `menu.go` — `o` opens a centered "Presets" box drawn over the dimmed
    dashboard (`overlay` cuts lines with `charmbracelet/x/ansi`, so colours
    and CJK widths survive); below 50 columns or 12 rows it falls back to a
    full-screen list. Enter on another preset quits the program with
    `tui.NextPreset`; `cmd/go-deadman` `run` then loops: cancel + 2 s wait,
    load the next preset, re-apply `-size/-df/-timeout/-palette`, carry over
    the runtime palette, size/DF and interval, start again. `tui.New` takes
    `WithPresets(list, current)`.

## Conventions

- Record results from both ping paths only through `Device.UpdateStats`; guard
  shared `Device` fields with its mutex and read them via `Snapshot()`.
  `isSep` is set before workers start and read-only afterwards, so
  `IsSeparator()` takes no lock. A new runtime field on `Device` must be tagged
  `yaml:"-"`, or it counts as an unknown config key.
- Any state change that alters the screen must call `signalUpdate()` (redraw
  is on demand: `signalUpdate()` -> `monitor.Updates()` -> `dataMsg`, throttled
  by `renderFPS`). Animations (flashes, spinner, confirm prompt) schedule ticks
  only while active; never add an always-on redraw timer.
- New waits or blocking calls must be interruptible by the context (`sleepCtx`,
  `CommandContext`, context-aware `DefaultResolver`); `main` cancels and waits
  up to 2 s on exit.
- Metric definitions are fixed (see README "Columns"; update it and the tests
  together): non-zero loss never renders as `0%` nor rounds up to `100%`;
  non-zero loss is yellow < 5%, red ≥ 5%; RTT is colored by latency like HISTORY
  (default `relative` palette: compared with the target's own usual RTT, the
  median of successful RTTs in History; slow = more than 1.5x that and more than
  max(3x jitter, 10 ms) over it, yellow, else green; `colorblind` uses the same
  rule in teal/violet; `classic` uses absolute < 50 ms green, < 150 ms yellow,
  else red); a failed latest probe shows
  `FAIL`; RTT/AVG/JIT use 3/2/1/0 decimals below 1/10/100 ms and above
  (`numW` = 6); jitter pairs only adjacent successful probes; SNT counts
  settled probes and appears only in `LOST/SNT`.
- Measure text with `lipgloss.Width` / `truncWidth` / `fitWidth`, not `len`, so
  CJK names lay out correctly (`TestViewFitsWidth` checks widths 20–200,
  `TestViewFitsWidthAllModes` every `colMode` × `lossMode`).
- Keep presets on the same schema; `TestLoadConfigPresets` validates every one
  and `checkPresetContent` requires a `description`, no duplicate targets and
  1–16 targets per themed preset (`internet` and `tasks` exempt).
- Preset targets: use `ip` only when the address is the service itself (public
  DNS, root and TLD servers, backbone routers), and put the operator's name for
  it on the same line (`ip: "8.8.8.8"  # dns.google`; it must match by forward or
  reverse lookup). Write `# AS4760` only when there is no name. Use `host` for
  everything else, because a domain follows its operator. The same target has the
  same name in every preset. A target must answer ping from most networks around
  the world (from its region for a regional preset), because nobody knows who runs
  the tool; never add one that rate-limits ICMP. `internet`, the default, has
  exactly 35 targets: replace what you remove, preferably with a target from a
  themed preset. Each YAML starts with a Chinese comment, a verification-date
  comment and `description:`; update the README "Presets" table when adding or
  removing one.
- Reviewing presets: `presets.yml` runs `.github/scripts/check_presets.py` every
  month (or `gh workflow run presets.yml`). It checks every address against its
  official name and every domain for redirects, pings every target through
  Globalping (GitHub runners block ICMP; the free quota is 250 tests an hour, so a
  run can wait an hour), and writes the result to #60, which is open while
  something needs fixing. Pull requests that change presets get the same check but
  ping only the targets they add. Findings are warnings, not failures, and it is
  not a required check. It cannot see a coming shutdown or a company rename, so
  search for announcements too. Fix everything in one pull request per review.
- To monitor IPv6, write the IPv6 address in `ip`; hostnames resolve to IPv4
  first.
- CI pins actions to commit SHAs and tools to versions; keep coverage at
  `internal/monitor` ≥ 80% and `internal/tui` ≥ 90% (CI gates). Tests run with
  `-shuffle=on`, so they must not depend on order. The release build job
  smoke-tests the linux-amd64 binary (`-version` matches the tag,
  `-list-presets` lists every embedded preset).
- `presets/rules_test.go` enforces preset conventions: lowercase names, no
  unknown YAML keys, a Chinese header and a `# 驗證：YYYY-MM-DD，` line (except
  `internet` and `tasks`), no duplicate targets after normalising, one name per
  target across presets, an official name or AS number beside every public
  address, IPv6 literals in `ipv6`, and a README Presets table that matches the
  YAML.
- `parseRTT` is locale- and encoding-independent: non-English Windows `ping`
  writes in the console code page (CP950, CP936, CP932, CP949…), not UTF-8,
  so it matches only ASCII. `rttPattern` finds `=N ms` / `<N ms`; the first
  line with exactly one match wins if it contains `TTL=` (any case) or has no
  space between `=`/`<` and the number. That accepts IPv6 replies without TTL
  (`Reply from ::1: time<1ms`, macOS `ping6`'s `hlim=64 time=… ms`) and rejects
  statistics lines (`Minimum = 0ms, …`, `rtt min/avg/max/mdev = …`) and
  unreachable/timeout output. Add raw code-page byte cases to `parse_test.go`
  for any new format. `parsePing(out, df)` wraps it and adds the frag-needed
  result; localized (non-ASCII) Windows frag messages count as plain loss.
