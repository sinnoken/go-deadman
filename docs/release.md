# Release and screenshots

## Release

Pushing a `v*` tag triggers the build (one zip per platform), build-provenance attestation and the GitHub Release. The tag is injected into `main.version` and the Windows resources (winres), so a release needs no code change.

- `main.version` defaults to the sentinel `dev`. Without ldflags, `resolveVersion` uses the module version from build info: a VCS pseudo-version inside a git checkout (possibly with `+dirty`), or `dev` when there is no VCS info. `go install github.com/sinnoken/go-deadman/cmd/go-deadman@latest` reports the module version this way.
- The release build job pins Go to an exact patch version (test and lint follow `stable`). Bump it deliberately, and only after CI passes on that version.
- The executable inside the Windows zip is always named `go-deadman.exe`, matching winres `OriginalFilename`; do not rename it.
- Tags must be reachable from `origin/main`. More detail on the workflow is in `.github/copilot-instructions.md`.

## Screenshots

`docs/screenshot.png` (relative palette), `docs/screenshot-classic.png`, `docs/screenshot-colorblind.png` and `docs/screenshot-menu.png` come from one real run. Go is not run locally, so CI compiles the generator and the run happens on the maintainer's Mac (real ICMP; GitHub runners block ICMP).

1. Create a throwaway branch `tmp/screenshot` from `main`. Add two temporary files; never merge them:
   - `cmd/screenshot/main.go`: loads the `internet` preset, probes for 90 s (`-for`), cancels and waits for the workers, then renders `View()` at 132x48 (tall enough for every row of `internet`) with the TrueColor profile (`lipgloss.SetColorProfile(termenv.TrueColor)`) and hostname `demo-host`, once per entry of `monitor.Palettes` (`screenshot.ansi` for the default palette, `screenshot-<palette>.ansi` otherwise). It also builds a model with `tui.WithPresets` (listing every embedded preset with its target count and description), sends the `o` key and writes `screenshot-menu.ansi`.
   - `.github/workflows/screenshot-tmp.yml`: triggered by `push` on `tmp/screenshot`; on ubuntu it builds the generator with `GOOS=darwin GOARCH=arm64 CGO_ENABLED=0` and uploads it as artifact `screenshot-darwin-arm64` (retention 1 day). Pin actions to commit SHAs like the other workflows.
2. Push the branch, then download the binary: `gh run download <run-id> -n screenshot-darwin-arm64 -D <scratch dir>`. Make it executable and clear the quarantine attribute if macOS blocks it.
3. Run it locally: `./screenshot -out <scratch dir>/ansi`. If a target shows a whole-row outage in the output, run it again.
4. Convert each `.ansi` file with the prebuilt `charmbracelet/freeze` release binary (verify its checksum; keep it in a scratch directory, not in the repo): `freeze --language ansi --window --padding 20 --width 1180 -o docs/<name>.png <name>.ansi`. Block characters are wider in freeze's default font, so keep `--width` generous.
5. Commit the PNGs on a normal feature branch and open a PR as usual, then delete `tmp/screenshot` (`git push origin --delete tmp/screenshot`).
