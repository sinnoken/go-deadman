package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 等待第一筆結果的轉圈動畫
// ---------------------------------------------------------

// spinInterval 是轉圈動畫的影格間隔（10 fps）。
// 只有在有目標等待第一筆結果時才排程 tick，平常仍維持「資料有變才重繪」。
const spinInterval = 100 * time.Millisecond

// spinFrames 用 ASCII，避免 Windows 主控台的預設字型缺字（例如點字符號）
var spinFrames = []string{"|", "/", "-", `\`}

// spinMsg 推進一格動畫
type spinMsg struct{}

func spinTick() tea.Cmd {
	return tea.Tick(spinInterval, func(time.Time) tea.Msg { return spinMsg{} })
}

// pending 表示目標正在解析或等待第一筆結果；DNS 失敗的列維持靜態
func pending(ds monitor.Snapshot) bool {
	return ds.Loading && ds.Snt == 0 && !ds.DNSFail
}

func anyPending(devices []*monitor.Device) bool {
	for _, d := range devices {
		if !d.IsSeparator() && pending(d.Snapshot()) {
			return true
		}
	}
	return false
}

// startSpinner 在有等待中的目標且尚未排程時開始動畫；凍結中不動畫
func (m *model) startSpinner() tea.Cmd {
	if m.spinning || m.frozen != nil || !anyPending(m.cfg.Devices) {
		return nil
	}
	m.spinning = true
	return spinTick()
}

// advanceSpinner 處理 spinMsg：仍有等待中的目標就推進並排下一格，否則停止。
// 凍結中也停止（畫面停在目前影格），解除凍結時由 startSpinner 重新開始
func (m *model) advanceSpinner() tea.Cmd {
	if m.frozen != nil || !anyPending(m.cfg.Devices) {
		m.spinning = false
		return nil
	}
	m.spinFrame = (m.spinFrame + 1) % len(spinFrames)
	return spinTick()
}

// rowIndicator 是列首的指示符號：等待第一筆結果時轉圈，其他探測中（fallback 每次送出）顯示 "> "
func rowIndicator(ds monitor.Snapshot, frame int) string {
	switch {
	case pending(ds):
		return arrowStyle.Render(spinFrames[frame%len(spinFrames)]) + " "
	case ds.Loading:
		return arrowStyle.Render("> ")
	default:
		return strings.Repeat(" ", indW)
	}
}
