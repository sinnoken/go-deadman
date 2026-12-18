# 💀 go-deadman

![screenshot](docs/screenshot.png)

> A terminal dashboard that tracks **ICMP latency, jitter and packet loss** for many targets at once — a single executable with its target list built in.

![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go)
![Platform](https://img.shields.io/badge/platform-Windows%20%7C%20Linux%20%7C%20macOS-lightgrey)
[![License](https://img.shields.io/badge/license-MIT-green)](LICENSE)

Inspired by [upa/deadman](https://github.com/upa/deadman).

---

## ✨ Features

- **Responsive TUI** (Bubble Tea + Lipgloss) — columns adapt to the terminal width, CJK-aware, never overflow
- **Socket-reuse ping engine** (`pro-bing`, infinite-send mode) — every probe tracked by sequence number
- **Metrics** — loss % (recent window or total, `l` to switch), last RTT, moving-average RTT, jitter, sparkline history
- **Sort, reset and help** — sort by LOSS, RTT, AVG or JIT in either direction (`s`/`S` cycle through the orders), reset all statistics (`r`, pressed twice so a slip cannot wipe hours of history), list every key (`?`); mouse-wheel scrolling
- **Latency colors relative to each target** — a bar turns yellow when a target is slower than *its own* usual RTT, so red means loss; `c` switches to absolute (`classic`) or colorblind-friendly colors
- **Fallback** to the OS `ping` command when raw ICMP is unavailable
- **DNS resolution** — give a hostname, an IP, or a display name plus `host`; hostnames prefer IPv4
- **22 embedded presets** (DNS, cloud, CDN, backbone, gaming, streaming, …) chosen at runtime (`-preset`), or an external `-config` file
- **Redraws only when data changes** (max 20 fps)

---

## 📦 Download

Grab a zip from [Releases](https://github.com/sinnoken/go-deadman/releases), or with Go 1.26+ installed:

```bash
go install github.com/sinnoken/go-deadman/cmd/go-deadman@latest
```

Release zips:

| Asset | Platform |
|---|---|
| `go-deadman-windows-amd64.zip` | Windows x64 |
| `go-deadman-darwin-arm64.zip` | macOS Apple Silicon (M-series, MacBook Neo) |
| `go-deadman-linux-amd64.zip` | Linux x64 (static binary) |
| `go-deadman-linux-arm64.zip` | Linux ARM64 (static binary) |

Each binary contains every [preset](#-presets) — pick one with `-preset`.

On macOS the binary is ad-hoc signed but not notarized, so Gatekeeper blocks it after a browser download. Clear the quarantine flag once:

```bash
xattr -d com.apple.quarantine ./go-deadman
./go-deadman
```

Each release ships `SHA256SUMS.txt`, and every binary has a GitHub build-provenance attestation, so you can prove it was built by this repository's CI from a specific commit:

```bash
gh attestation verify go-deadman.exe --repo sinnoken/go-deadman   # Windows
gh attestation verify ./go-deadman --repo sinnoken/go-deadman     # macOS / Linux
```

---

## 🚀 Usage

```bash
go-deadman                     # embedded "internet" preset
go-deadman -preset tasks       # another embedded preset
go-deadman -list-presets       # name, target count, description
go-deadman -config my.yaml     # an external config instead
go-deadman my.yaml             # same: a single .yaml/.yml argument is the config file
go-deadman -size 1472 -df      # probe size in bytes and Don't Fragment (override size:/df: in the config)
go-deadman -palette classic    # latency colors: relative (default), classic, colorblind (overrides palette:)
go-deadman -timeout 2s         # fixed probe timeout, 100ms-60s (default clamp(interval, 1s, 5s); overrides timeout:)
go-deadman -glyphs ascii       # screen glyphs: auto (default), unicode, ascii (overrides glyphs:; see Windows below)
go-deadman -version
```

Any other positional argument (for example an IP address) is rejected with exit code 2 rather than ignored; ad-hoc targets go in a config file.

Without `-preset`, a binary renamed to `go-deadman-<preset>` (e.g. `go-deadman-tasks.exe`) starts with that preset, which is handy for double-clicking on Windows.

| Key | Action |
|---|---|
| `↑` `↓` / `k` `j` | Scroll one row |
| `PgUp` `PgDn` / `b` `f` / `Space` | Scroll one page |
| `Home` `End` / `g` `G` | Jump to top / bottom |
| Mouse wheel | Scroll three rows per notch, once `m` has turned mouse capture on |
| `Tab` | Cycle name columns: HOSTNAME + ADDRESS → HOSTNAME only → ADDRESS only (frees width for HISTORY) |
| `l` | Cycle the loss column: `LOSS50` (last 50 probes) → `LOSS` (since start) → `LOST/SNT` (counts) |
| `s` / `S` | Next / previous sort: config order → LOSS `▼` → LOSS `▲` → RTT `▼` → RTT `▲` → AVG `▼` → AVG `▲` → JIT `▼` → JIT `▲` → config order. `▼` is worst first (highest value first; for RTT, AVG and JIT, failed or not-yet-measured targets on top), `▲` best first (those targets at the bottom). LOSS follows the current loss column; a target with no probes yet counts as 0% loss. Ties are broken by AVG (by loss when sorting by AVG), in the same direction as the sort; AVG changes slowly, so the many 0%-loss rows do not reshuffle every second. Remaining ties keep config order. The marker sits on the sorted column's header (`v` / `^` with ASCII glyphs), and separator rows are hidden while sorted |
| `r` | Reset the statistics of every target (loss, SNT, RTT, AVG, JIT, HISTORY); names, addresses and the probe mode stay. Press it twice: the first press only asks in the footer (`Press r again to reset all statistics`), and a second `r` within 2 seconds resets. Any other key, or waiting, cancels |
| `p` / `P` | Next / previous probe size: 56 → 128 → 256 → 512 → 1024 → 1400 → 1472 bytes, stopping at either end (no wrap-around); from a size not in this list (e.g. `-size 300`) it moves to the next larger / smaller step. Resets the statistics, since results of different sizes do not mix, so like `r` it needs a second press within 2 seconds (the footer names the new size); at the end of the list it does nothing |
| `d` | Toggle Don't Fragment (IPv4): oversized probes fail as `FRAG`. Resets the statistics, so like `r` it needs a second press within 2 seconds |
| `i` / `I` | Next / previous probe interval: 500 ms → 1 s → 2 s → 5 s → 1 min → 5 min, stopping at either end (no wrap-around); from an interval not in this list (e.g. `interval: 1.5s`) it moves to the next longer / shorter step. Statistics are kept, and the footer shows the interval in use |
| `c` | Cycle the latency colors: `relative` → `classic` → `colorblind` (see [Columns](#-columns)). Statistics are kept |
| `z` | Freeze / resume the display. Probing and statistics continue; the top line shows `FROZEN (z)`. Handy for copying values or taking screenshots |
| `m` | Mouse capture on / off. It is off by default, so the terminal selects and copies text with a plain drag; turn it on to scroll with the mouse wheel (selecting then needs a modifier, usually `Shift`, or `Option` in macOS Terminal and iTerm2) |
| `o` | Open the preset menu, a box over the dashboard listing every embedded preset (name, target count, description; the running one is marked `*`). `↑` `↓` / `k` `j`, `PgUp` `PgDn`, `Home` `End` move, `Enter` switches, `Esc` or `o` closes; other keys except `q` are ignored while it is open. On a very small terminal the list replaces the target rows instead |
| `?` | Show the help screen in place of the target list. Long descriptions wrap instead of being cut; when the help is taller than the terminal it scrolls with the same keys as the list (`↑` `↓` / `k` `j`, `PgUp` `PgDn`, `Home` `End`, the mouse wheel) and the footer shows `Lines a-b/n`. `?` or `Esc` closes it, and other keys except `q` are ignored while it is open |
| `q` / `Ctrl+C` | Quit (stops all probes and `ping` child processes) |

The top line shows the version, hostname and probe mode on the left, and on the right how many targets there are, how many have loss in the last 50 probes (yellow when non-zero) and how many are down (red when non-zero). The footer has the main keys on the left and the current settings on the right: interval, probe size (`56B`, or `1472B DF` with Don't Fragment on), `window 50`, the unit `ms` and the color palette; the list scrolls when it is taller than the terminal, and the footer then also shows `Rows a-b/n` (and `Sort: …` while sorted). On narrow terminals the settings are dropped, least important first, before the keys are cut. Mouse capture is off by default, so you can select and copy text with a plain drag; press `z` to freeze the display while you select, and `m` if you prefer scrolling with the mouse wheel. Keys also work with a Chinese input method on: full-width letters, and Zhuyin symbols on the Daqian layout, are mapped back to the key they sit on (except `q`, `r`, `p` and `d`, so another Zhuyin layout can never quit or reset by accident); while the input method is composing, though, it does not pass keys to the program, so switch to English. A target that is still resolving or waiting for its first reply shows a small spinner at the start of its row. When a target goes down its row flashes red for a second (green when it recovers), and the terminal tab title shows `go-deadman — N down`, so a background tab still tells you something is wrong (`go-deadman - N down` with ASCII glyphs). Targets whose hostname fails to resolve show `unresolved` as the address and `DNS RESOLVE FAILED, retrying` in HISTORY, and are retried with backoff (5 s doubling to 60 s), so they start pinging on their own once DNS works.

### Native ICMP vs fallback

| OS | Native mode needs |
|---|---|
| **Windows** | Nothing extra for IPv4 (uses the `IcmpSendEcho` API, timed with `QueryPerformanceCounter`); IPv6 targets need **Administrator** |
| **Linux** | Unprivileged ICMP: your group must be in `net.ipv4.ping_group_range` (enabled on most distros; check with `sysctl net.ipv4.ping_group_range`) |
| **macOS** | Nothing extra |

Without it, each target **falls back** to the OS `ping` command automatically. The top line shows `native`, `fallback` or `mixed (n/m native)`. If native ICMP failed only temporarily (for example the network was not up yet at start-up), the target retries native ICMP after 30 s, backing off to every 2 minutes.

### Windows console and CJK code pages

Windows Terminal (the default on Windows 11) is recommended. The legacy console window (conhost) with a Chinese, Japanese or Korean code page (`chcp` 950, 936, 932 or 949) and its default CJK font draws line, block and arrow characters such as `─ ▇ █ ▼ ↑` two cells wide, which pushes every line past the window edge. go-deadman detects that case (Windows, not inside Windows Terminal or VS Code, CJK console code page) and switches to ASCII glyphs: `-` and `|` lines, `+` box corners, `v` / `^` sort markers, and a `_ . : - = + *` HISTORY ramp with `X` for a lost probe. Force either style with `-glyphs unicode` / `-glyphs ascii` or `glyphs:` in the config.

### Probe size and Don't Fragment

`size` is the ICMP payload in bytes (default 56, like the system `ping`; 24–65500), set with `size:` in the config, `-size`, or `p` / `P` at runtime. With `df` (`df:`, `-df`, or `d`) probes carry the IPv4 Don't Fragment flag, so a probe larger than the path MTU fails and the RTT column shows `FRAG` instead of `FAIL`. 1472 bytes plus the 28-byte IP and ICMP headers is exactly a 1500-byte Ethernet MTU, so `-size 1472 -df` checks whether a full-size packet gets through unfragmented. DF applies to IPv4 only (IPv6 routers never fragment). On macOS, DF probes use go-deadman's own unprivileged ICMP socket (pro-bing cannot set DF there); sizes up to the path MTU work and larger ones show `FRAG`. Changing the size or DF resets all statistics. Limits: BusyBox `ping` has no DF option (its DF probes count as loss), localized Windows `ping` messages are not recognised as `FRAG` (Windows normally uses its native path for IPv4 anyway), and on macOS with DF off, sizes above about 8 KB fail (pro-bing's default socket buffer).

---

## 🗺️ Presets

Every binary embeds all of these. `internet` is the default overview and `tasks` is a template for your own LAN; the rest are themed lists of at most 16 targets.

| Preset | Monitors | Targets |
|---|---|---:|
| `internet` | Overview: backbone, cloud, IX, DNS and Taiwan ISPs (default) | 31 |
| `tasks` | LAN template: public DNS, home gateway and 192.168.77.x hosts | 28 |
| `asia-pacific` | Major Asia-Pacific carriers (their public DNS / core hosts) | 11 |
| `backbone` | Tier-1 and major international backbone carriers | 11 |
| `cdn` | CDN providers (nearest edge as resolved from your network) | 12 |
| `china` | Mainland China carriers, DNS and major sites | 12 |
| `cloud` | Public cloud entry points and Asia-Pacific regions | 10 |
| `continents` | Latency map across continents (Vultr ping endpoints) | 16 |
| `dev` | Developer services and package registries | 16 |
| `dns` | Public recursive DNS resolvers | 16 |
| `gaming` | Game platforms and stores | 12 |
| `ipv6` | IPv6 reachability (on Windows these need Administrator for native mode) | 9 |
| `ix` | Internet exchange operators (their web front-ends, not peering LANs) | 11 |
| `ntp` | Public NTP time servers | 9 |
| `root-dns` | DNS root servers a-m (g-root drops ICMP) | 12 |
| `saas` | Office SaaS and AI services | 14 |
| `social` | Social networks and messaging | 15 |
| `streaming` | Video and music streaming services | 11 |
| `taiwan` | Taiwan ISPs (their public DNS servers) | 9 |
| `taiwan-infra` | Taiwan Internet infrastructure and public services | 9 |
| `tld-dns` | Authoritative name servers of major TLDs | 16 |
| `transpacific` | Trans-Pacific path: East Asia, Pacific and US West (Vultr ping endpoints) | 9 |

Choose one in any of three ways:

```bash
go-deadman -preset dns          # flag
go-deadman-gaming.exe           # binary renamed to go-deadman-<preset> (used when -preset is absent)
go-deadman -list-presets        # see what is available
```

```text
$ go-deadman -list-presets
asia-pacific  11  Major Asia-Pacific carriers (their public DNS / core hosts)
backbone      11  Tier-1 and major international backbone carriers
cdn           12  CDN providers (nearest edge as resolved from your network)
...
transpacific   9  Trans-Pacific path: East Asia, Pacific and US West (Vultr ping endpoints)
```

You can also switch presets while running: press `o`, pick one and press `Enter`. The probes of the old list stop and the new list starts with fresh statistics; the palette, glyphs, probe size, Don't Fragment, timeout and interval in use (including changes made with `c`, `p`/`P`, `d` and `i`/`I`) carry over, so `-size`, `-df`, `-timeout`, `-palette` and `-glyphs` keep applying. When started with `-config`, switching replaces the file's targets with the preset.

![preset menu](docs/screenshot-menu.png)

**What these numbers mean.** A reply to ICMP echo shows the network path to that address is up; it does not prove the service behind it works. Many service targets (some SaaS, game and streaming entries in particular) resolve to a CDN edge near you, so you are measuring that edge, not the origin. Services that block or rate-limit ICMP were left out. Every target was checked from Taiwan (each YAML records the date); results from other networks may differ.

---

## ⚙️ Configuration

Presets live in [`presets/`](presets/) and share one schema:

```yaml
description: "My targets"   # optional, shown by -list-presets
interval: 1s       # probe interval, Go duration, >= 100ms (default 1s)
jitter: 0.1        # ±10% random spacing in fallback mode (shown as `1s ±10%` in the footer), 0 < jitter < 1 (default 0.1)
timeout: 2s        # optional: probe timeout, 100ms-60s (default clamp(interval, 1s, 5s)); -timeout overrides it
size: 56           # ICMP payload in bytes, 24-65500 (default 56); -size overrides it
df: false          # Don't Fragment on IPv4 probes (default false); -df overrides it
palette: relative  # latency colors: relative, classic or colorblind (default relative); -palette overrides it
glyphs: auto       # screen glyphs: auto, unicode or ascii (default auto: ascii only in a legacy Windows CJK console); -glyphs overrides it
devices:
  - name: "--- Public DNS"  # group header "── Public DNS ───"
  - name: "Cloudflare"
    ip: "1.1.1.1"
  - name: "---"          # plain separator row
  - name: "nas.lan"      # name only → IP resolved via DNS
  - ip: "192.168.1.1"    # IP only → name via reverse DNS
  - name: "Steam store"  # display name + hostname to resolve
    host: "store.steampowered.com"
```

Each entry under `devices` needs at least one of `name`, `ip` or `host`; `ip` and `host` are mutually exclusive. When a hostname resolves to several addresses, the first **IPv4** address is used, because Windows has a non-admin native path only for IPv4. To monitor IPv6, write the IPv6 address in `ip` (as the `ipv6` preset does).

Hostnames (`host`, or a `name` without `ip`) are resolved again every 5 minutes; if the current address is no longer in the answer (a CDN or anycast record moved; a merely rotated answer is ignored), the target switches to the new address, the ADDRESS column follows, and its statistics carry on. A failed re-resolve keeps pinging the old address. An IP-only entry starts pinging at once; its name is filled in by reverse DNS in the background (shown as `resolving...` for at most 2 seconds, then the IP if there is no PTR record).

The file is validated at startup (interval, jitter range, size range, each entry has a name, host or valid IP). Invalid files exit with a message. Unknown keys (for example a misspelt `intervall:` or `hostname:`) are ignored, but for a `-config` file they are listed in a warning on stderr, with line numbers, before the screen starts. The screen also pins a one-line `warning: N unknown config keys` notice in the status line until you switch preset, and the full warning is printed to stderr again when the screen exits (once).

---

## 📊 Columns

| Column | Meaning |
|---|---|
| **LOSS50** / **LOSS** / **LOST/SNT** | One column, cycled with `l`. `LOSS50` (default): loss over the last 50 settled probes. `LOSS`: lost ÷ SNT since start. `LOST/SNT`: the raw counts (shortened to `k`/`M`/`G`… past 100 000). Non-zero loss is never shown as `0%` (`<0.1%`, one decimal below 10%), and is never rounded up to `100%`. Yellow below 5%, red from 5% (the counts view is colored by total loss); `LOSS50` stays dim until 50 probes have settled, since early percentages rest on few samples |
| **RTT** | Most recent successful RTT, colored like HISTORY (see the palettes below); **`FAIL`** (row in red) when the latest probe failed, or **`FRAG`** (same red row) when it failed because Don't Fragment was set and the probe is larger than the path MTU |
| **AVG** | Mean of the last 50 successful RTTs |
| **JIT** | Mean absolute difference between RTTs of *adjacent successful* probes (last 50 pairs); a lost probe breaks the pair, and JIT shows `-` until there is a pair. Same rule in native and fallback mode |
| **HISTORY** | Newest on the left. Bar height is log-scaled RTT (`▁` ≈ 1 ms … `▇` ≥ ~190 ms); color follows the palette below. A full red block `█` is a lost probe. With ASCII glyphs the seven heights are `_ . : - = + *` and a lost probe is a red `X` |

RTT and HISTORY colors depend on the palette (`palette:` in the config, `-palette`, or `c` at runtime); loss, `FAIL` and `FRAG` are red in every palette:

| Palette | Colors |
|---|---|
| `relative` (default) | Each target is compared with its own baseline, the median of the successful RTTs in its history. A probe is *slow* when it is more than 1.5 × the baseline **and** more than max(3 × JIT, 10 ms) above it; slow is yellow, anything else green. A steady 250 ms intercontinental target stays green, a 3 ms LAN host jumping to 40 ms turns yellow. Red is never used for latency, so red always means loss |
| `classic` | Absolute latency: green < 50 ms, yellow < 150 ms, red ≥ 150 ms |
| `colorblind` | Same rule as `relative`, with teal for normal and violet for slow instead of green and yellow |

The same 90 seconds of data in each palette (captured over a phone hotspot, so latency is higher and noisier than a wired line). In `classic` the intercontinental rows are solid red even though nothing is wrong; in `relative` and `colorblind` red appears only where a probe was actually lost.

| `relative` (default) | `classic` | `colorblind` |
|---|---|---|
| ![relative palette](docs/screenshot.png) | ![classic palette](docs/screenshot-classic.png) | ![colorblind palette](docs/screenshot-colorblind.png) |

**SNT** (shown in `LOST/SNT`) counts settled probes (replied or timed out); each sequence number counts once and replies arriving after the timeout are ignored. RTT, AVG and JIT are in milliseconds: three decimals below 1 ms, two below 10 ms, one below 100 ms, whole numbers above.

Probe timeout is `clamp(interval, 1s, 5s)` in both modes, so long intervals (`60s`, `300s`) still count a lost probe within 5 s; set `timeout:` (or `-timeout`, 100ms–60s) to fix it regardless of the interval. On narrow terminals columns drop in this order: HISTORY, JIT, AVG, ADDRESS, LOSS — the first column (HOSTNAME, or ADDRESS in address-only mode) and RTT always stay.

---

## 🛠️ Building

Requires Go 1.26+.

```bash
go build -trimpath -ldflags="-s -w" -o go-deadman ./cmd/go-deadman
```

Inside a git checkout, a plain build reports the pseudo-version Go derives from git (e.g. `v1.16.1-0.20261207171957-ac7cd3bee9d9`, with `+dirty` for uncommitted changes); without VCS info (`-buildvcs=false`, a source archive) it reports `dev`. Release builds inject the tag with `-ldflags "-X main.version=vX.Y.Z"`.

Every `presets/*.yaml` is embedded; adding a file there adds a preset. Each needs a `description:`, and `TestLoadConfigPresets` rejects duplicate targets and themed presets with more than 16 targets.

Windows icon and version info (optional):

```bash
go install github.com/tc-hib/go-winres@v0.3.3
go-winres make --in winres/winres.json --out cmd/go-deadman/rsrc --product-version 1.2.3 --file-version 1.2.3
```

### Project layout

| Path | Contents |
|---|---|
| `cmd/go-deadman/` | Entry point: flags, config source, program start |
| `internal/monitor/` | Config loading/validation, ping workers (`probeTracker`, Windows `IcmpSendEcho`, fallback), per-target statistics |
| `internal/tui/` | Bubble Tea model, width-aware layout, scrolling, sorting, help, state-change alerts, rendering |
| `presets/` | Target lists (`*.yaml`), all embedded and selected at runtime |
| `winres/` | Windows icon and version-info manifest |

### Tests and checks

```bash
go vet ./...
go test ./...                     # add -race where cgo is available
go test ./internal/monitor -run '^TestProbeTracker$' -count=1
```

CI (`.github/workflows/build.yml`) runs a tidy check, gofmt, race tests in shuffled order, coverage gates (`internal/monitor` ≥ 80%, `internal/tui` ≥ 90%), golangci-lint (which also runs `go vet`) for Linux, macOS and Windows, govulncheck and gosec (tool binaries cached) on every push and PR, plus `go test` on a Windows runner (and on macOS for pushes to `main`, tags and manual runs; PRs skip it and releases do not wait for it, because macOS runners queue for a long time; the macOS binary is cross-compiled on Linux). All actions are pinned to commit SHAs and tools to fixed versions (Dependabot proposes updates). Pushing a `v*` tag builds every platform, attests the binaries and publishes a release; the tag becomes the app version and the Windows file version.

The ping workers are unit-tested without network access: `newEchoSession`, `runPing` and the DNS lookups are package variables that tests replace with fakes.

---

## 📄 License

[MIT](LICENSE)
