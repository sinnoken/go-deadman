package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// ---------------------------------------------------------
// 會清空統計的按鍵（r、p／P、d）：第一次按下只在頁尾提示，confirmWindow 內再按同一個鍵才生效（issue #21）
// ---------------------------------------------------------

// confirmWindow 是第二次按下的期限；只有等待確認時會排程一個到期的 tick，平常不計時重繪
const confirmWindow = 2 * time.Second

// destructiveKeys 是會清空統計、需要按兩次的按鍵。注音鍵盤也刻意不對應到這些鍵與 q（見 keys.go）
var destructiveKeys = []string{"r", "p", "P", "d"}

// confirmState 是等待第二次按下的按鍵；key 為空字串表示沒有等待中的確認
type confirmState struct {
	key    string
	prompt string // 頁尾顯示的提示
	until  time.Time
	seq    int // 對應排程的 confirmEndMsg；之後的按鍵已取代這次等待時，舊的 tick 不清除新的狀態
}

// confirmEndMsg 在等待期限到期時送出，清除尚未確認的提示並重繪
type confirmEndMsg struct{ seq int }

// guard 處理會清空統計的按鍵：armed 是這次按鍵之前等待中的確認（handleKey 已先取消）。
// 同一個鍵在期限內第二次按下才執行；沒有可做的變更時（例如 p 已是最大的一階）什麼都不做，也不提示。
func (m model) guard(key string, armed confirmState) (tea.Model, tea.Cmd) {
	prompt, apply := m.destructive(key)
	if apply == nil {
		return m, nil
	}
	now := m.clock()
	if armed.key == key && now.Before(armed.until) {
		apply(&m)
		return m, nil
	}
	m.confirmSeq++
	seq := m.confirmSeq
	m.confirm = confirmState{key: key, prompt: prompt, until: now.Add(confirmWindow), seq: seq}
	return m, tea.Tick(confirmWindow, func(time.Time) tea.Msg { return confirmEndMsg{seq: seq} })
}

// destructive 回傳按鍵的確認提示與確認後要執行的動作；沒有可做的變更時 apply 為 nil
func (m model) destructive(key string) (prompt string, apply func(*model)) {
	switch key {
	case "r":
		return "Press r again to reset all statistics", func(mm *model) {
			mm.resetStats()
			if mm.frozen != nil {
				mm.frozen = freeze(mm.cfg.Devices) // 凍結中重設：畫面也要看得到統計已清空
			}
		}
	case "p", "P":
		// p 往大、P 往小，到兩端時停住
		o := m.cfg.Probe()
		dir := 1
		if key == "P" {
			dir = -1
		}
		size := nextSize(o.Size, dir)
		if size == o.Size {
			return "", nil
		}
		o.Size = size
		return fmt.Sprintf("Press %s again for %dB (resets statistics)", key, size), func(mm *model) { mm.setProbe(o) }
	case "d":
		o := m.cfg.Probe()
		o.DF = !o.DF
		state := "off"
		if o.DF {
			state = "on"
		}
		return "Press d again to turn DF " + state + " (resets statistics)", func(mm *model) { mm.setProbe(o) }
	}
	return "", nil
}

// endConfirm 處理 confirmEndMsg：只清除排出這個 tick 的那次等待
func (m *model) endConfirm(msg confirmEndMsg) {
	if m.confirm.key != "" && m.confirm.seq == msg.seq {
		m.confirm = confirmState{}
	}
}
