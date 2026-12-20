package tui

import "testing"

func TestScreen(t *testing.T) {
	m := testModel(t, 80)
	if m.screen() != screenRows {
		t.Fatalf("default screen = %d", m.screen())
	}
	if h := press(m, "?"); h.screen() != screenHelp {
		t.Errorf("? screen = %d", h.screen())
	}
	if z := press(m, "z"); z.screen() != screenRows {
		t.Errorf("frozen is not a screen: got %d", z.screen())
	}
	m.menu.open = true
	m.help = true // not reachable by keys; the menu still wins
	if m.screen() != screenMenu {
		t.Errorf("menu screen = %d", m.screen())
	}
}
