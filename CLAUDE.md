# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

go-deadman 是以 Bubble Tea 製作的 TUI，持續對一組目標發送 ICMP ping（pro-bing），顯示每個目標的丟包率、RTT、移動平均、jitter 與 sparkline 歷史。程式註解以繁體中文為主；README、畫面文字、命令列參數說明（`-h`）以及使用者會看到的錯誤與警告訊息（命令列與設定檔驗證）為英文。

完整的建置／測試指令、各套件職責與慣例都寫在 [.github/copilot-instructions.md](.github/copilot-instructions.md)，修改前先讀那份。以下只列出容易踩到的重點。

要把工作分派給多個 agent 時，依 [docs/agent-workflow.md](docs/agent-workflow.md) 的通用方法規劃角色與流程。

## 指令

```sh
go build -trimpath -ldflags="-s -w" -o go-deadman ./cmd/go-deadman   # 內嵌所有 presets/*.yaml
go vet ./... && GOOS=windows go vet ./... && GOOS=darwin go vet ./...
go test -count=1 ./...
go test ./internal/monitor -run '^TestName$' -count=1
```

- 本機不安裝、也不下載 Go：改動推到分支，由 GitHub Actions 編譯與驗證。
- `-race` 需要 cgo；本機沒有 cgo（例如 Windows）就交給 CI 跑。CI 的 race 測試與 `internal/monitor` 覆蓋率門檻是同一次 `go test`。
- CI 會執行 `go mod tidy -diff` 與 `gofmt -l .`，go.mod 沒 tidy 或沒跑 gofmt 都會失敗。
- CI 的 action 都鎖 commit SHA、工具都鎖版本；更新時一併更新註解中的版本號。golangci-lint 的 linter 設定在 `.golangci.yml`。
- main 的 ruleset 要求的必要檢查是彙總 job「Test, lint and security scan」（`gate`）與「Test on windows-latest」，改名前要先改 ruleset。macOS 測試是獨立 job、PR 不跑（runner 常排很久；macOS 專屬的 `icmp_darwin.go` 由 lint job 以 GOOS=darwin 檢查），只在 push 到 main、tag 與手動觸發時跑，發版的 build 不等它（darwin 執行檔在 ubuntu 交叉編譯，等 macOS runner 曾讓 Release 卡住數小時）；OS 測試不要寫成 matrix，因為被 `if` 略過的 matrix job 名稱不會展開，對不上必要檢查。PR 觸發不可加 `paths-ignore`，否則只改文件的 PR 永遠等不到必要檢查。每個 job 都要設 `timeout-minutes`。

## 架構重點

- 結構：`cmd/go-deadman`（進入點）、`internal/monitor`（設定、worker、統計）、`internal/tui`（畫面）、`presets`（內嵌所有 YAML，執行時以 `-preset` 選擇；執行檔名為 `go-deadman-<preset>` 時自動選該 preset）。
- Windows 的 IPv4 native 走 `icmp_windows.go` 的 `IcmpSendEcho`（不需系統管理員），RTT 用 `QueryPerformanceCounter` 計時，因為 Windows 上 `time.Now` 的解析度不足以量 loopback／區網。這段只有在 Windows 上才會編譯與測試（本機與 CI 的 windows-latest）。`IcmpSendEcho` 會阻塞到逾時且無法中斷，所以每次呼叫放在獨立 goroutine，`Stop` 時 `Run` 立即返回，handle 由該 goroutine 在呼叫結束後關閉。系統 `ping` 的輸出在非英文 Windows 是主控台代碼頁（非 UTF-8），`parseRTT` 只比對 ASCII（見 copilot-instructions）。
- 命令列：剩下的位置參數只接受一個 `.yaml`／`.yml` 檔，視同 `-config`（檔名後的旗標再解析一次）；其他位置參數、或同時給 `-config`，以結束代碼 2 拒絕（`parseArgs`）。
- 設定：`-config` 檔中不認得的鍵（頂層與 device 下）由 `monitor.UnknownKeys` 列出，在畫面啟動前印成 stderr 警告、以 `tui.WithNotice` 在狀態列釘上一行簡短提示（整個執行期間，切換 preset 後消失）、畫面結束後再印一次完整警告；檔案照常載入。認得的鍵取自 `Config`／`Device` 的 yaml 標籤，`Device` 的執行期欄位一律標 `yaml:"-"`（新增欄位時也要標，否則設定檔能寫入它）。內嵌 preset 不警告，由 `presets/rules_test.go` 嚴格檢查。頂層可選 `description`（`-list-presets` 顯示「名稱、目標數、說明」）；device 可寫 `name`、`ip`、`host` 任一，`host` 是要解析的主機名稱（此時 `name` 只當顯示名稱），與 `ip` 擇一；只寫 `name` 時解析 `name`，只寫 `ip` 時以反解補名稱。只寫 `ip` 時立即開始探測，反解在另一個 goroutine 以 `reverseLookupTimeout`（2 秒）為上限（`fillNameByPTR`），不延遲第一個探測；`runDevice` 等它結束才返回。名稱解析的目標每 `dnsRefresh`（5 分鐘，測試替換點）重新解析（`followAddress`），優先位址改變時取消並以新位址重建 worker、更新 IP，統計與 epoch 不變；重新解析失敗時繼續探測原位址、不標記 DNSFail（issue #22）。
- 名稱解析經 `ping.go` 的 `preferIPv4` 優先取 IPv4，因為 Windows 一般權限只有 IPv4 有 native 路徑；要測 IPv6 必須在 `ip` 直接寫 IPv6 位址（見 `ipv6` preset）。
- macOS 的 IPv4 DF 走自己的 `icmp_darwin.go`（一般權限 ICMP datagram socket、`IP_DONTFRAG`），因為 pro-bing 在 macOS 不能設 DF；其他情況仍用 pro-bing。
- `LoadConfig` 負責驗證與標記分隔列（名稱以 `---` 開頭；`--- Cloud edge` 的群組名稱由 `SeparatorLabel()` 取得，畫面顯示成群組標題）。`isSep` 在 worker 啟動前設定、之後唯讀，所以 `IsSeparator()` 不需加鎖；其他 Device 欄位一律經 `mu` 存取，畫面透過 `Snapshot()` 讀取。
- 兩條 ping 路徑的結果都只能經 `Device.UpdateStats` 寫入。native 路徑以 `probeTracker` 讓每個序號只結算一次；`OnSend` 與 `OnRecv` 共用同一個 channel，以保證處理順序。pro-bing 送出失敗時不遞增序號、下一輪重送同一序號，所以 `probeTracker.sent` 把仍在途的同序號記為丟包（issue #17）。
- native 暫時失敗（`Run` 自行結束且不是開不了 socket）時，fallback 依退避（30 秒倍增到 2 分鐘）回到 `deviceWorker` 重試 native；開不了 socket 或建不了 session 則不重試，直到探測設定變更（issue #18）。
- worker 的生命週期由 `main` 控制：`cfg.Start(ctx)` 啟動，結束時 cancel 並等待（最多 2 秒）。新增任何會等待或阻塞的程式碼，都要能被 ctx 中斷（用 `sleepCtx`、`CommandContext`、`DefaultResolver` 的 ctx 版本）。
- 封包大小與 DF（`probe.go`）：`Config.SetProbe` 變更後 worker 會重建 session、統計重設，舊設定的結果以 probe epoch 丟棄；DF 只對 IPv4 有效：Linux 由 pro-bing 設定，Windows 與 macOS 用自己的 native session，其他平台（例如 FreeBSD）或 native 無法開啟時改走系統 ping。細節見 copilot-instructions。
- 測試替換點：`newEchoSession`、`runPing`（皆帶 `ProbeOptions`）、`lookupIP`、`lookupAddr`、`dnsRetryMin/Max`、`dnsRefresh`。有計時的 worker 測試在 `testing/synctest` 的假時間中執行；`LoadConfig` 也要在 bubble 內呼叫；替換點要在外層 `t` 上替換，等 `synctest.Test` 結束、所有 goroutine 都退出後才還原（bubble 內的 worker 用 `goWorker` 啟動），否則 CI 的 `-race` 會抓到。覆蓋率門檻：`internal/monitor` ≥ 80%、`internal/tui` ≥ 90%（CI 檢查）；測試以 `-shuffle=on` 執行，不可依賴執行順序。preset 規則（檔頭、未知的鍵、README 表格一致）由 `presets/rules_test.go` 檢查。
- 終端輸出：`realUI` 以 `tui.NewSyncOutput(os.Stdout)` 包住輸出，每次 Write 都以同步更新模式（DEC 2026，`CSI ?2026h … ?2026l`）包起來、且成對在同一次 Write 送出，支援的終端機會整幀一次顯示、不撕裂；不可嵌入 `*os.File`（它的 `WriteString` 會繞過包裝）。HISTORY 以「同色連續區段」為單位上色（`renderHistory`），一段只呼叫一次 `Render`，輸出量與重繪時間約減半；`BenchmarkView` 可量測。
- 字元集（`glyphs.go`，issue #12）：畫面上的非 ASCII 符號（`▁…█`、`─│╭╮╰╯`、`▼▲`、`↑↓`、`±`、`—`）都是東亞寬度不明確字元，傳統 conhost 在 CJK 代碼頁會畫成 2 格而折行，所以一律經 `glyphSet` 取得，不可在程式中直接寫這些字元；`ascii` 字元集只用 ASCII。`glyphs: auto|unicode|ascii`／`-glyphs`（旗標優先），`auto` 由 main 經 `tui.ResolveGlyphs` 解析（Windows、沒有 `WT_SESSION` 與 `TERM_PROGRAM`、主控台輸出代碼頁為 932／936／949／950 時為 ascii），`tui.New` 不偵測；切換 preset 時沿用。偵測的替換點為 `hostOS`、`getenv`、`consoleOutputCP`；`TestASCIIViewFitsAmbiguousWide` 照常以 1 格輸出畫面，再以 `uniseg.StringWidth`（`EastAsianAmbiguousWidth = 2`）量寬（`conhostWidth`）模擬；`lipgloss.Width` 不看這個設定（x/ansi 改用 displaywidth）。新增畫面符號時兩個字元集都要加，並讓 `forEachModeView` 涵蓋。
- 重繪是按需觸發：`signalUpdate()` → `monitor.Updates()` → tui 的 `dataMsg`，再以 `renderFPS` 節流。新增會改變畫面的狀態時，記得呼叫 `signalUpdate()`。動畫（`alert.go` 的閃爍）只在進行中排 tick，不可常駐計時重繪。
- 列數超過 `height - chromeRows` 時以 `offset` 捲動；欄寬由 `computeLayout(width, colMode, lossW)` 分配，變窄時依序捨棄 HISTORY、JIT、AVG、ADDRESS、LOSS，第一欄與 RTT 永遠保留。`Tab` 切換名稱欄（`colMode`）、`l` 切換 LOSS 欄（`lossMode`）、`s`／`S` 依序循環排序（不排、LOSS▼▲、RTT▼▲、AVG▼▲、JIT▼▲）（`sort.go`，只排 Snapshot、不動 `cfg.Devices`）、`r` 重設（`ResetStats`）、`?` 說明（`help.go`，說明依寬度斷行不截斷、超出畫面時以 `helpOff` 捲動，頁尾顯示 `Lines a-b/n`）、`z` 凍結畫面、`m` 開關滑鼠捕捉（預設關閉，讓文字可直接選取）；會清空統計的 `r`、`p`／`P`、`d`（`destructiveKeys`）要在 2 秒內按兩次才生效（`confirm.go`，第一次只在頁尾提示、其他按鍵取消，只在等待確認時排一個到期 tick），`p`／`P`、`i`／`I` 到階梯兩端時停住不繞回（issue #21）；按鍵先經 `normalizeKey` 把全形與注音（大千）轉回英文鍵（程式沒有文字輸入，日後加入文字欄位時要排除），新增欄位或模式時要讓 `TestViewFitsWidthAllModes`（經 `forEachModeView`）涵蓋。文字寬度一律用 `lipgloss.Width`／`truncWidth`／`fitWidth` 計算（CJK 佔 2 格）。

## Preset 規則

- 新增目標前必須從使用者的網路實際 ping 過，3 次全部回應才可加入；會限制 ICMP 速率（時有時無）的目標一律不收。GitHub runner 擋 ICMP，CI 無法檢查可達性，只能靠人工驗證。
- 基礎設施類目標（DNS、骨幹、IX、根伺服器等）優先寫 `ip`；服務類目標（SaaS、遊戲、串流等）用 `name` + `host`，讓 DNS 解析到最近的節點。
- 專題 preset 每份 1–16 個目標，總覽 `internet` 與區網範本 `tasks` 除外；由 `internal/monitor/config_test.go` 的 `checkPresetContent` 檢查（也會擋缺 `description` 與重複目標）。
- 每份 YAML 開頭要有中文說明註解、驗證日期註解（例如 `# 驗證：2026-10-26，自台灣 HiNet ……`），以及 `description:`。總覽 `internet` 與區網範本 `tasks` 免除檔頭註解與驗證日期（見 `presets/rules_test.go` 的 `headerExempt`）。
- 新增或刪除 preset 時，同步更新 README 的「Presets」表格。

## 指標定義

- LOSS 欄以 `l` 循環三種模式：`LOSS50`（預設，最近 `WindowSize`=50 筆已結算探測，`Snapshot.WindowLossRate` 由 History 計算，因此 `stats.go` 以編譯期檢查保證 `HistSize >= WindowSize`）→ `LOSS`（lost ÷ SNT）→ `LOST/SNT`（次數，超過 100000 以 k/M 縮寫）。
- 非零丟包不會顯示成 `0%`，未滿 100% 也不會進位成 `100%`；非零丟包 <5% 黃、≥5% 紅。
- 最近一次探測失敗時，RTT 欄顯示 `FAIL`；RTT 與 HISTORY 依配色上色（見 HISTORY）。RTT／AVG／JIT 的小數位數隨數值縮減（`fmtMs`，最寬 `numW`=6），單位 ms 寫在頁尾。
- jitter 只配對相鄰兩次都成功的探測；還沒有任何配對時 JIT 顯示 `-`（`Snapshot.HasJitter`）。
- SNT 是已結算（回覆或逾時）的探測數，只出現在 `LOST/SNT` 模式。
- 探測逾時預設為 `clamp(interval, 1s, 5s)`（60s、300s 的間隔也在 5 秒內判定丟包）；設定 `timeout:`／`-timeout`（100ms–60s）時固定用該值、不隨間隔改變。native 與 fallback 共用。執行中以 `i`／`I` 改間隔（`SetInterval`）不重設統計。啟動、改間隔或封包設定後重建 session 前，都先隨機錯開最多 min(interval, 1s)，避免所有目標同時送出。
- HISTORY：柱高為對數刻度（底數 2.4），最高只到 `▇`；顏色依配色（`c` 循環，`palette:`／`-palette`）：預設 `relative` 跟該目標自己的平常值（History 中成功 RTT 的中位數）比，> 1.5 倍且多出 max(3×jitter, 10ms) 為慢（黃），否則綠；`colorblind` 規則相同、改用青綠／紫；`classic` 依絕對延遲（<50ms 綠、<150ms 黃、其餘紅）。`█` 專門代表丟包，所有配色都是紅色（ascii 字元集為 `_ . : - = + *` 與紅色 `X`）。`Heartbeat` 只存 RTT 與成功與否，字元與顏色由 `tui.renderHistory`（`history.go`）決定。

修改指標時要同步更新 README 的「Columns」一節與測試。

## 發布

推送 `v*` tag 即會觸發建置（每個平台一個 zip）、attestation 與 Release；版本號會由 tag 注入 `main.version` 與 winres。tag 必須在 `origin/main` 上（build 與 release 都會檢查），只有 tag 與 main 的建置會 attest；由 tag 衍生的值只能經 `env:` 傳進 `run:`，不可在 script 內寫 `${{ }}`。CI 另有每週的 `schedule`，只跑 test、lint（govulncheck）與 gate。`main.version` 的預設值是哨兵值 `dev`，未經 ldflags 注入時由 `resolveVersion` 改用 build info 的模組版本（git checkout 內建置時是 VCS pseudo-version，可能帶 `+dirty`；沒有 VCS 資訊才是 `dev`），發版時不需要改程式碼。module 路徑是 `github.com/sinnoken/go-deadman`，所以可以 `go install github.com/sinnoken/go-deadman/cmd/go-deadman@latest`，此時版本號來自 build info（`resolveVersion`）。發布用的 build job 把 Go 鎖在確切的 patch 版本（test／lint 跟 `stable`），升級時要刻意改並確認 CI 已在該版本通過。Windows zip 裡的執行檔固定命名為 `go-deadman.exe`，與 winres 的 `OriginalFilename` 一致，請勿改成不一致的名稱。

`docs/screenshot.png`（relative）、`docs/screenshot-classic.png`、`docs/screenshot-colorblind.png` 與 `docs/screenshot-menu.png`（以 `tui.WithPresets` 建立 model 後送出 `o` 開啟選單）是用同一份真實資料產生的：在 HEAD 的副本（scratchpad，不放進 repo）寫一個暫時的程式，以 internet preset 跑 90 秒、停止 worker 後，依 `monitor.Palettes` 逐一設定 `cfg.Palette` 並以寬 132、高 46 輸出 `View()` 的 ANSI 文字（`lipgloss.SetColorProfile(termenv.TrueColor)`），再用 `charmbracelet/freeze --language ansi --window --padding 20 --width 1180` 轉成 PNG。方塊字元在 freeze 的預設字型下較寬，`--width` 要給足。
