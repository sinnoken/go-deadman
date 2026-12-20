package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestWithNotice(t *testing.T) {
	const text = "warning: 2 unknown config keys (listed on exit)"
	m := statusModel(t, 140)
	if strings.Contains(m.View(), "unknown config") {
		t.Fatal("notice shown without WithNotice")
	}
	WithNotice(text)(&m)
	if !strings.Contains(ansi.Strip(m.View()), text) {
		t.Errorf("notice missing from the status line:\n%s", m.View())
	}
	// still present after a key (pinned for the whole run)
	if !strings.Contains(ansi.Strip(press(m, "l").View()), text) {
		t.Error("notice should stay after a key press")
	}
	// both coexist while frozen
	if v := ansi.Strip(press(m, "z").View()); !strings.Contains(v, text) || !strings.Contains(v, "FROZEN") {
		t.Errorf("notice and FROZEN should both show:\n%s", v)
	}
	// New applies the option; "" is the same as none
	if nm := New(m.cfg, "h", "v", WithNotice(text)).(model); nm.notice != text {
		t.Errorf("New did not apply WithNotice: %q", nm.notice)
	}
	WithNotice("")(&m)
	if strings.Contains(m.View(), "unknown config") {
		t.Error("empty notice should show nothing")
	}
}

func TestFrozenSurvivesNotice(t *testing.T) {
	for w := 30; w <= 80; w++ {
		m := statusModel(t, w)
		WithNotice("warning: 12 unknown config keys (listed on exit)")(&m)
		v := press(m, "z").View()
		if !strings.Contains(statusOf(ansi.Strip(v)), "FROZEN") {
			t.Fatalf("width %d: FROZEN hidden by the notice: %q", w, statusOf(ansi.Strip(v)))
		}
	}
}
