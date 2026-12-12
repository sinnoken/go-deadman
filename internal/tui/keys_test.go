package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"go-deadman/internal/monitor"
)

func TestNormalizeKey(t *testing.T) {
	for in, want := range map[string]string{
		"ｚ": "z", "ｑ": "q", "Ｐ": "P", "？": "?", "　": " ",
		"ㄈ": "z", "ㄆ": "q", "ㄩ": "m", "ㄤ": ";", "ㄅ": "1",
		"z": "z", "up": "up", "ctrl+c": "ctrl+c", "中": "中", "": "",
	} {
		if got := normalizeKey(in); got != want {
			t.Errorf("normalizeKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInputMethodKeysAct(t *testing.T) {
	m := testModel(t, 120)
	// 全形 q 與注音 ㄆ（大千鍵盤上 q 的位置）都要能結束程式
	for _, k := range []string{"ｑ", "ㄆ"} {
		if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}); cmd == nil {
			t.Errorf("%q should quit", k)
		} else if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Errorf("%q should quit", k)
		}
	}
	// 注音 ㄈ（z 的位置）凍結畫面
	if m2 := press(m, "ㄈ"); m2.frozen == nil {
		t.Error("ㄈ should act as z")
	}
}

func TestMouseToggle(t *testing.T) {
	m := testModel(t, 120)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")})
	m = next.(model)
	if !m.mouseOff || cmd == nil || fmt.Sprintf("%T", cmd()) != "tea.disableMouseMsg" {
		t.Fatalf("m should disable mouse capture: off=%v msg=%T", m.mouseOff, cmd())
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")})
	m = next.(model)
	if m.mouseOff || cmd == nil || fmt.Sprintf("%T", cmd()) != "tea.enableMouseCellMotionMsg" {
		t.Fatalf("m again should restore mouse capture: off=%v msg=%T", m.mouseOff, cmd())
	}
}

func TestFreezeKeepsDisplay(t *testing.T) {
	m := testModel(t, 120)
	m = press(m, "z")
	if m.frozen == nil || !strings.Contains(m.View(), "FROZEN (z)") {
		t.Fatalf("z should freeze and say so:\n%s", m.View())
	}
	before := m.View()

	// 探測照常進行，但凍結的畫面不變
	d := m.cfg.Devices[0]
	for range 20 {
		d.UpdateStats(999, true, true)
	}
	if m.View() != before {
		t.Error("a frozen display must not change when new results arrive")
	}

	// 凍結中按 r：統計清空，畫面也要反映
	m = press(m, "r")
	if s := m.frozen[d]; s.Snt != 0 {
		t.Errorf("r while frozen should show the reset: Snt=%d", s.Snt)
	}

	m = press(m, "z")
	if m.frozen != nil || strings.Contains(m.View(), "FROZEN") {
		t.Error("z again should resume the live display")
	}
}

func TestSortCycle(t *testing.T) {
	m := testModel(t, 160)
	seq := []string{"LOSS50▼", "LOSS50▲", "RTT▼", "RTT▲", "AVG▼", "AVG▲", "JIT▼", "JIT▲"}
	for _, want := range seq {
		m = press(m, "s")
		if v := m.View(); !strings.Contains(v, want) || !strings.Contains(v, "Sort: "+strings.TrimPrefix(want, "")) {
			t.Fatalf("after s: header/footer lack %q:\n%s", want, v)
		}
	}
	if m = press(m, "s"); m.sort != sortConfig || m.sortAsc {
		t.Fatalf("s after JIT▲ should return to config order: %v %v", m.sort, m.sortAsc)
	}
	// S 反向走同一個循環
	for i := len(seq) - 1; i >= 0; i-- {
		m = press(m, "S")
		if !strings.Contains(m.View(), seq[i]) {
			t.Fatalf("S should step back to %q", seq[i])
		}
	}
	if m = press(m, "S"); m.sort != sortConfig {
		t.Fatal("S before LOSS50▼ should return to config order")
	}
}

func TestSortAvgJitAndDirection(t *testing.T) {
	m := testModel(t, 160)
	d := m.cfg.Devices
	fast, slow, none := d[0], d[1], d[3] // d[3]：DNS 失敗，沒有任何 RTT
	fast.ResetStats()
	slow.ResetStats()
	for _, rtt := range []float64{10, 12, 10, 12} {
		fast.UpdateStats(rtt, true, true)
	}
	for _, rtt := range []float64{100, 160, 100, 160} {
		slow.UpdateStats(rtt, true, true)
	}
	order := func(m model) []*monitor.Device {
		var out []*monitor.Device
		for _, r := range m.rows() {
			if r.d == fast || r.d == slow || r.d == none {
				out = append(out, r.d)
			}
		}
		return out
	}
	for _, mode := range []sortMode{sortAvg, sortJit} {
		m.sort, m.sortAsc = mode, false
		if got := order(m); len(got) != 3 || got[0] != none || got[1] != slow || got[2] != fast {
			t.Errorf("%v worst first: no-value target, then slow, then fast; got %v", mode, got)
		}
		m.sortAsc = true
		if got := order(m); len(got) != 3 || got[0] != fast || got[1] != slow || got[2] != none {
			t.Errorf("%v best first: fast, slow, then no-value target last; got %v", mode, got)
		}
	}
}
