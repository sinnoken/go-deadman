package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// 狀態變化提示：列閃爍與終端機分頁標題
// ---------------------------------------------------------

// flashDur 是目標狀態改變後整列反白的時間。
// 只有閃爍期間會排程 tick，平常仍維持「資料有變才重繪」。
const flashDur = time.Second

type flashKind int

const (
	flashNone flashKind = iota
	flashDown           // 轉為失敗（含啟動後第一次結果就是失敗）
	flashUp             // 由失敗恢復
)

type flash struct {
	kind  flashKind
	until time.Time
}

// flashEndMsg 在最早一個閃爍到期時送出，用來清除過期的閃爍並重繪
type flashEndMsg struct{}

const appTitle = "go-deadman"

// isDown 與 renderRow 的失敗列判斷一致：DNS 失敗或最近一次探測失敗
func isDown(ds monitor.Snapshot) bool {
	return ds.DNSFail || (ds.Snt > 0 && !ds.LastOK)
}

func (m model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// trackStates 比對每個目標的上一個狀態，狀態改變時開始閃爍，並在失敗數改變時更新分頁標題。
// 尚無結果的目標不算狀態；第一次結果為失敗時閃爍，第一次結果為成功則不閃爍。
func (m *model) trackStates(now time.Time) tea.Cmd {
	if m.state == nil {
		m.state = map[*monitor.Device]bool{}
		m.flashes = map[*monitor.Device]flash{}
	}
	down, flashed := 0, false
	for _, d := range m.cfg.Devices {
		if d.IsSeparator() {
			continue
		}
		ds := d.Snapshot()
		if !ds.DNSFail && ds.Snt == 0 {
			// 尚無結果（例如剛按 r 重設）：沿用上一個已知狀態計入標題，避免斷線數短暫歸零
			if m.state[d] {
				down++
			}
			continue
		}
		cur := isDown(ds)
		if cur {
			down++
		}
		prev, seen := m.state[d]
		m.state[d] = cur
		if (!seen && cur) || (seen && prev != cur) {
			kind := flashUp
			if cur {
				kind = flashDown
			}
			m.flashes[d] = flash{kind: kind, until: now.Add(flashDur)}
			flashed = true
		}
	}

	var cmds []tea.Cmd
	if flashed {
		cmds = append(cmds, tea.Tick(flashDur, func(time.Time) tea.Msg { return flashEndMsg{} }))
	}
	title := appTitle
	if down > 0 {
		title = fmt.Sprintf("%s %s %d down", appTitle, m.glyphs.set().dash, down)
	}
	if title != m.title {
		m.title = title
		cmds = append(cmds, tea.SetWindowTitle(title))
	}
	return tea.Batch(cmds...)
}

// expireFlashes 移除已到期的閃爍；仍有閃爍時排程到最早一個到期的 tick
func (m *model) expireFlashes(now time.Time) tea.Cmd {
	var next time.Duration
	for d, f := range m.flashes {
		left := f.until.Sub(now)
		if left <= 0 {
			delete(m.flashes, d)
			continue
		}
		if next == 0 || left < next {
			next = left
		}
	}
	if next == 0 {
		return nil
	}
	return tea.Tick(next, func(time.Time) tea.Msg { return flashEndMsg{} })
}

// flashFor 回傳目標目前的閃爍狀態
func (m model) flashFor(d *monitor.Device, now time.Time) flashKind {
	if f, ok := m.flashes[d]; ok && now.Before(f.until) {
		return f.kind
	}
	return flashNone
}
