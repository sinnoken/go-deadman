# CLAUDE.md

go-deadman 是以 Bubble Tea 製作的 TUI，持續對一組目標發送 ICMP ping，顯示丟包率、RTT、移動平均、jitter 與 sparkline。程式註解用簡潔的英文（說明原因與不變條件，不重述程式碼）；README、畫面文字、`-h` 與所有使用者看得到的 CLI／設定錯誤與警告用英文。

完整的建置、架構、慣例與指標定義在 [.github/copilot-instructions.md](.github/copilot-instructions.md)，修改前先讀。發版與截圖步驟在 [docs/release.md](docs/release.md)。多 agent 分工見 [docs/agent-workflow.md](docs/agent-workflow.md)。

## 指令與 CI

- 建置：`go build -trimpath -ldflags="-s -w" -o go-deadman ./cmd/go-deadman`；測試：`go test -count=1 ./...`，單一測試 `go test ./internal/monitor -run '^TestName$' -count=1`。
- 本機不安裝、也不下載 Go，推到分支由 CI 驗證（`-race` 也只在 CI 跑）。
- CI 會跑 `gofmt -l .` 與 `go mod tidy -diff`，go.mod 沒 tidy 或沒 gofmt 都會失敗。
- main 的必要檢查是彙總 job「Test, lint and security scan」（`gate`）與「Test on windows-latest」，改名前要先改 ruleset。
- OS 測試不要寫成 matrix（被 `if` 略過的 matrix job 名稱不會展開，對不上必要檢查）；macOS 測試在獨立的 `macos.yml`：PR 不跑、不是必要檢查、發版不等它；改到 `icmp_darwin.go` 時，合併前先跑 `gh workflow run macOS --ref <分支>`。
- PR 觸發不可加 `paths-ignore`（只改文件的 PR 會永遠等不到必要檢查）；每個 job 都要設 `timeout-minutes`。
- action 一律鎖 commit SHA、工具鎖版本；更新時一併更新註解中的版本號。

## 開發流程

- 開分支、開 PR、CI 綠燈後 auto-merge；永遠不直接推 main。
- 多個 agent 平行作業時，各自使用獨立的 git worktree。
- 工作以 GitHub issue／milestone 追蹤，未排程的放 Backlog milestone。
- Dependabot 忽略 `github.com/charmbracelet/x/ansi` >= 0.11（與 lipgloss v1 的 x/cellbuf 不相容），等升到 v2 再處理。

## 不變條件（容易踩到）

- 探測結果只能經 `Device.UpdateStats`／epoch 檢查過的 `record` 寫入；native 的 `OnSend`／`OnRecv` 共用同一個 channel 以保證順序。
- 所有會等待或阻塞的程式碼都要能被 ctx 中斷（`sleepCtx`、`CommandContext`）。
- `Device` 欄位一律經 `mu` 或 `Snapshot()` 存取；`isSep` 在 worker 啟動前設定、之後唯讀；新增的執行期欄位要加 `yaml:"-"`。
- 重繪按需觸發：會改變畫面的狀態要呼叫 `signalUpdate()`；動畫只在進行中排 tick，不可常駐計時重繪。
- 畫面上的非 ASCII 符號（東亞寬度不明確）只定義在 `glyphs.go`，不可直接寫字元；新增符號要讓 `forEachModeView` 涵蓋；status line 與 footer 不可有寬度不明確的字元（固定文字用 ASCII，外部文字經 `stripAmbiguous`；滿版行，寬字元會折行讓畫面捲動，#83）。
- 文字寬度用 `lipgloss.Width`／`truncWidth`／`fitWidth`（CJK 佔 2 格），不用 `len`。
- 按鍵先經 `normalizeKey`（全形、注音轉英文鍵）；程式沒有文字輸入，日後加入文字欄位時要排除。
- 測試替換點（`newEchoSession`、`runPing`、`lookupIP`、`lookupAddr`、`dnsRetryMin/Max`、`dnsRefresh`）要在外層 `t` 替換；計時測試用 `testing/synctest`，`LoadConfig` 在 bubble 內呼叫，worker 用 `goWorker` 啟動。
- 覆蓋率門檻：`internal/monitor` ≥ 80%、`internal/tui` ≥ 90%；測試以 `-shuffle=on` 執行，不可依賴順序。
- 改指標（LOSS、RTT、AVG、JIT、HISTORY 等）要同步更新 README 的「Columns」與測試。

## Preset 規則

- 位址本身就是服務的（公共 DNS、根與 TLD 伺服器、骨幹）寫 `ip`，並在同一行註明官方名稱（`# dns.google`，正查或反查要對得上；沒有名稱才寫 `# AS4760`）。其他一律寫 `host`，網域會跟著業者更新；網站會轉到別的網域是正常時，註明 `# redirects to …`。要測 IPv6 在 `ip` 直接寫 IPv6 位址。
- 同一個目標在每份 preset 都用同一個名稱，名稱要和官方名稱對得上。
- 檢查與更新：`presets.yml` 每月檢查全部目標（IP、網域、名稱、從全球網路 ping），結果寫進 #60，issue 開著就是有東西要處理；要立刻檢查就跑 `gh workflow run presets.yml`。另外要查服務關閉與公司改名的公告（自動檢查看不出來）。一次處理完、一個 PR；自己 ping 不到不算失效，以 #60 的結果為準。
- 新目標要全球多數網路都 ping 得到（地區型 preset 看該地區），改 preset 的 PR 會自動測；限制 ICMP 速率的一律不收。
- 預設的 `internet` 固定 35 個目標（測試會檢查）：拿掉一個就補一個，優先從其他主題 preset 挑，那些也都檢查過。
- 專題 preset 每份 1–16 個目標（`internet`、`tasks` 除外）；開頭要有中文說明與 `# 驗證：YYYY-MM-DD，…` 註解（`internet`、`tasks` 除外）及 `description:`。
- 新增或刪除 preset 時同步更新 README 的「Presets」表格。
