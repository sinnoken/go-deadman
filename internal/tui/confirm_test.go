package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// ---------------------------------------------------------
// r、p／P、d：按兩次才清空統計（issue #21）
// ---------------------------------------------------------

// confirmModel 是封包大小在第二階（P 也有下一階）、時鐘固定的 testModel
func confirmModel(t *testing.T, now *time.Time) model {
	t.Helper()
	m := testModel(t, 160, monitor.ProbeOptions{Size: 128})
	m.now = func() time.Time { return *now }
	return m
}

func TestDestructiveKeysNeedTwoPresses(t *testing.T) {
	cases := []struct {
		key, prompt string
		applied     func(monitor.ProbeOptions) bool
	}{
		{"r", "Press r again to reset all statistics", func(o monitor.ProbeOptions) bool { return o == monitor.ProbeOptions{Size: 128} }},
		{"p", "Press p again for 256B (resets statistics)", func(o monitor.ProbeOptions) bool { return o.Size == 256 }},
		{"P", "Press P again for 56B (resets statistics)", func(o monitor.ProbeOptions) bool { return o.Size == 56 }},
		{"d", "Press d again to turn DF on (resets statistics)", func(o monitor.ProbeOptions) bool { return o.DF }},
	}
	for _, c := range cases {
		now := time.Unix(1_000_000, 0)
		m := confirmModel(t, &now)
		d := m.cfg.Devices[0]
		snt := d.Snapshot().Snt

		next, cmd := m.Update(runes(c.key))
		m = next.(model)
		if d.Snapshot().Snt != snt || m.cfg.Probe() != (monitor.ProbeOptions{Size: 128}) {
			t.Fatalf("%s: a single press must not change anything", c.key)
		}
		if m.confirm.key != c.key || cmd == nil {
			t.Fatalf("%s: a single press should wait for confirmation and schedule its expiry: %+v", c.key, m.confirm)
		}
		if f := footerOf(m.View()); !strings.HasPrefix(f, " "+c.prompt) {
			t.Errorf("%s: footer should ask for confirmation: %q", c.key, f)
		}

		now = now.Add(confirmWindow - time.Millisecond)
		m = press(m, c.key)
		if d.Snapshot().Snt != 0 || !c.applied(m.cfg.Probe()) {
			t.Errorf("%s: the second press should apply: snt %d probe %+v", c.key, d.Snapshot().Snt, m.cfg.Probe())
		}
		if m.confirm.key != "" || strings.Contains(footerOf(m.View()), "again") {
			t.Errorf("%s: the prompt should be gone after confirming", c.key)
		}
	}
}

func TestConfirmExpiresAndCancels(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := confirmModel(t, &now)
	d := m.cfg.Devices[0]
	snt := d.Snapshot().Snt

	// 期限過後的第二次按下只重新提示
	m = press(m, "r")
	first := m.confirm.seq
	now = now.Add(confirmWindow)
	if m = press(m, "r"); d.Snapshot().Snt != snt || m.confirm.key != "r" || m.confirm.seq == first {
		t.Fatalf("a late second press should only ask again: snt %d confirm %+v", d.Snapshot().Snt, m.confirm)
	}

	// 舊的 tick 不清除新的等待；對應的 tick 清除提示
	next, cmd := m.Update(confirmEndMsg{seq: first})
	if m = next.(model); m.confirm.key != "r" || cmd != nil {
		t.Error("a stale expiry must not clear the new prompt")
	}
	next, _ = m.Update(confirmEndMsg{seq: m.confirm.seq})
	if m = next.(model); m.confirm.key != "" || strings.Contains(footerOf(m.View()), "again") {
		t.Error("the expiry should clear the prompt")
	}
	if m = press(m, "r"); d.Snapshot().Snt != snt {
		t.Error("r after the prompt expired should only ask again")
	}

	// 其他按鍵（含 Esc、捲動、另一個破壞性按鍵）取消等待
	for _, other := range []string{"c", "esc", "j", "p", "?"} {
		m := press(confirmModel(t, &now), "r")
		d := m.cfg.Devices[0]
		snt := d.Snapshot().Snt
		if other == "esc" {
			next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
			m = next.(model)
		} else {
			m = press(m, other)
		}
		if m.help {
			m = press(m, "?")
		}
		if m = press(m, "r"); d.Snapshot().Snt != snt || m.confirm.key != "r" {
			t.Errorf("%q should cancel the pending r", other)
		}
	}

	// 選單與說明開啟時不受影響：按鍵在那裡被忽略
	m = press(confirmModel(t, &now), "?")
	if m = press(m, "r"); m.confirm.key != "" {
		t.Error("r in help should not ask for confirmation")
	}
}

func TestConfirmFooterFits(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	for width := 20; width <= 200; width++ {
		for _, key := range destructiveKeys {
			m := confirmModel(t, &now)
			m.width = width
			m = press(m, key)
			f := footerOf(m.View())
			if w := lipgloss.Width(f); w > width {
				t.Fatalf("width %d %s: footer is %d cells: %q", width, key, w, f)
			}
			if !strings.HasPrefix(f, " Press") {
				t.Fatalf("width %d %s: prompt should come first: %q", width, key, f)
			}
		}
	}
	// 頁尾的提示以醒目的樣式顯示
	withANSI(t)
	m := press(confirmModel(t, &now), "d")
	if f := footerOf(m.View()); !strings.HasPrefix(f, warnStyle.Bold(true).Render(" Press d again to turn DF on (resets statistics)")) {
		t.Errorf("prompt should be highlighted: %q", f)
	}
}

// 注音鍵盤（大千以外的配置位置不同）不可對應到結束或會清空統計的按鍵
func TestZhuyinNeverMapsToDestructiveKeys(t *testing.T) {
	for _, k := range []string{"r", "p", "P", "d"} {
		if !slices.Contains(destructiveKeys, k) {
			t.Errorf("%s should be a destructive key", k)
		}
	}
	for z, k := range zhuyinKeys {
		if k == 'q' || slices.Contains(destructiveKeys, string(k)) {
			t.Errorf("Zhuyin %q maps to %q", z, k)
		}
	}
}
