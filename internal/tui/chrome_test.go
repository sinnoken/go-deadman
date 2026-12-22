package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"golang.org/x/text/width"

	"github.com/sinnoken/go-deadman/internal/monitor"
)

// footerOf returns the last screen line (footer).
func footerOf(view string) string {
	return view[strings.LastIndex(view, "\n")+1:]
}

// statusOf returns the first screen line (status line).
func statusOf(view string) string {
	first, _, _ := strings.Cut(view, "\n")
	return first
}

// statusModel: one normal, one lossy, one last-failed, one DNS-failed, plus a target with no result and a separator row.
func statusModel(t *testing.T, width int) model {
	t.Helper()
	cfg, err := monitor.LoadConfig([]byte(`
devices:
  - name: "--- Group A"
  - name: ok
    ip: "192.0.2.1"
  - name: lossy
    ip: "192.0.2.2"
  - name: "---"
  - name: down
    ip: "192.0.2.3"
  - name: dns
  - name: pending
    ip: "192.0.2.4"
`))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Devices
	d[1].UpdateStats(5, true, true)
	d[2].UpdateStats(0, false, true)
	d[2].UpdateStats(5, true, true)
	d[4].UpdateStats(5, true, true)
	d[4].UpdateStats(0, false, true)
	d[5].DNSFail, d[5].Loading = true, false
	return model{cfg: cfg, width: width, height: 30, hostname: "test-host", version: "v1.2.3"}
}

func TestStatusLineCounts(t *testing.T) {
	m := statusModel(t, 120)
	line := statusOf(m.View())
	if !strings.HasPrefix(line, " go-deadman v1.2.3 | test-host | native ") {
		t.Errorf("left side = %q", line)
	}
	// a failed target is not also counted as lossy; separators are not targets
	if !strings.HasSuffix(line, "5 targets | 1 with loss | 2 down ") || lipgloss.Width(line) != 120 {
		t.Errorf("right side = %q", line)
	}
	// separators are hidden while sorting; the counts do not change
	m.sort = sortRTT
	if line := statusOf(m.View()); !strings.HasSuffix(line, "5 targets | 1 with loss | 2 down ") {
		t.Errorf("sorted = %q", line)
	}
	// no blank column when hostname and version are missing
	m.hostname, m.version = "", ""
	if line := statusOf(m.View()); !strings.HasPrefix(line, " go-deadman native ") {
		t.Errorf("without host/version = %q", line)
	}
}

func TestStatusLineColours(t *testing.T) {
	withANSI(t)
	line := statusOf(statusModel(t, 120).View())
	if p := styleAt(t, line, "go-deadman"); !has256(p, "205") {
		t.Errorf("title style %v, want 205", p)
	}
	if p := styleAt(t, line, "test-host"); !has256(p, "245") {
		t.Errorf("info style %v, want dim 245", p)
	}
	if p := styleAt(t, line, "1 with loss"); !hasParams(p, sgrBrightYel) {
		t.Errorf("loss count style %v, want yellow", p)
	}
	if p := styleAt(t, line, "2 down"); !hasParams(p, sgrBrightRed, "1") {
		t.Errorf("down count style %v, want bold red", p)
	}

	// no loss and no failures: "with loss" is gray and down uses the palette's normal color
	m := testModel(t, 200)
	m.cfg.Devices = m.cfg.Devices[:1]
	m.cfg.Devices[0].ResetStats()
	m.cfg.Devices[0].UpdateStats(5, true, true)
	for _, c := range []struct {
		pal  palette
		want func([]string) bool
	}{
		{palRelative, func(p []string) bool { return hasParams(p, sgrBrightGrn) }},
		{palClassic, func(p []string) bool { return hasParams(p, sgrBrightGrn) }},
		{palColorblind, func(p []string) bool { return has256(p, "73") }},
	} {
		m.pal = c.pal
		line := statusOf(m.View())
		if p := styleAt(t, line, "0 with loss"); !has256(p, "245") {
			t.Errorf("%s: zero loss style %v, want dim", c.pal.name(), p)
		}
		if p := styleAt(t, line, "0 down"); !c.want(p) {
			t.Errorf("%s: zero down style %v", c.pal.name(), p)
		}
	}
}

func TestStatusLineTruncation(t *testing.T) {
	for width := 1; width <= 200; width++ {
		line := statusOf(statusModel(t, width).View())
		if w := lipgloss.Width(line); w > width {
			t.Fatalf("width %d: status line is %d cells: %q", width, w, line)
		}
		// right items drop front to back: targets implies with loss, which implies down
		has := func(s string) bool { return strings.Contains(line, s) }
		if (has("targets") && !has("with loss")) || (has("with loss") && !has("down")) {
			t.Errorf("width %d: right side dropped out of order: %q", width, line)
		}
		// title first: when the right side does not fit, the left still starts with the program name
		if width >= 13 && !strings.HasPrefix(line, " go-deadman") || width >= 5 && !strings.HasPrefix(line, " go") {
			t.Errorf("width %d: title lost: %q", width, line)
		}
	}
	m := statusModel(t, 60)
	if line := statusOf(m.View()); !strings.HasSuffix(line, "2 down ") || strings.Contains(line, "targets") {
		t.Errorf("60 columns should keep only part of the right side: %q", line)
	}
	m.width = 30
	if line := statusOf(m.View()); line != " go-deadman v1.2.3 | test-ho.." {
		t.Errorf("30 columns should truncate the left side: %q", line)
	}
}

func TestStatusLineTitleStyleWhenTruncated(t *testing.T) {
	withANSI(t)
	m := statusModel(t, 6)
	line := statusOf(m.View())
	if lipgloss.Width(line) > 6 || !has256(styleAt(t, line, "go-.."), "205") {
		t.Errorf("truncated title = %q", line)
	}
}

func TestSeparatorLine(t *testing.T) {
	if got, want := separatorLine("Cloud edge", 30), "  ── Cloud edge "+strings.Repeat("─", 14); got != want {
		t.Errorf("labelled = %q, want %q", got, want)
	}
	if got, want := separatorLine("", 12), "  ----------"; got != want {
		t.Errorf("plain = %q, want %q", got, want)
	}
	for width := range 41 {
		for _, label := range []string{"", "X", "Cloud edge", "中華電信骨幹群組", "evil\x1b[2J"} {
			line := separatorLine(label, width)
			if w := lipgloss.Width(line); w > width || (width > 0 && w != width) {
				t.Errorf("width %d label %q: %d cells: %q", width, label, w, line)
			}
			if strings.Contains(line, "\x1b") {
				t.Errorf("label escapes reached the screen: %q", line)
			}
		}
	}
	// when the name does not fit, fall back to the unnamed dashed line
	if got := separatorLine("Cloud edge", 7); got != "  -----" {
		t.Errorf("too narrow = %q", got)
	}
}

func TestSeparatorLineColours(t *testing.T) {
	withANSI(t)
	line := separatorLine("Cloud edge", 40)
	if p := styleAt(t, line, "Cloud edge"); !has256(p, "250") {
		t.Errorf("label style %v, want 250", p)
	}
	if p := styleAt(t, line, "──"); !has256(p, "245") {
		t.Errorf("rule style %v, want dim 245", p)
	}
	if p := styleAt(t, line, " ─"); !has256(p, "245") {
		t.Errorf("tail style %v, want dim 245", p)
	}
	if p := styleAt(t, separatorLine("", 40), "---"); !has256(p, "245") {
		t.Errorf("plain separator style %v, want dim 245", p)
	}
}

func TestSeparatorsInView(t *testing.T) {
	m := statusModel(t, 80)
	v := m.View()
	if !strings.Contains(v, "\n  ── Group A ─") || !strings.Contains(v, "\n  ------") {
		t.Errorf("config order should show the group header and the plain rule:\n%s", v)
	}
	m.sort = sortLoss
	if v := m.View(); strings.Contains(v, "Group A") || strings.Contains(v, "------") {
		t.Errorf("sorted view should hide separators:\n%s", v)
	}
}

func TestHeaderNeutralColour(t *testing.T) {
	withANSI(t)
	lines := strings.Split(testModel(t, 120).View(), "\n")
	if p := styleAt(t, lines[1], "HOSTNAME"); !has256(p, "252") || !hasParams(p, "1") {
		t.Errorf("header style %v, want bold 252", p)
	}
	if p := styleAt(t, lines[2], "─"); !has256(p, "245") {
		t.Errorf("rule style %v, want dim 245", p)
	}
}

// nonASCII returns the first byte outside ASCII in s, or -1; SGR sequences are ASCII.
func nonASCII(s string) int {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return i
		}
	}
	return -1
}

// The status line and footer span the full width; a glyph drawn 2 cells wide there wraps the last line
// and scrolls the screen (issue #83). Their fixed texts are pure ASCII in every mode.
func TestChromeIsASCII(t *testing.T) {
	check := func(m model, what string) {
		t.Helper()
		v := m.View()
		for name, line := range map[string]string{"status line": statusOf(v), "footer": footerOf(v)} {
			if i := nonASCII(line); i >= 0 {
				t.Fatalf("%s width %d: %s has non-ASCII at byte %d: %q", what, m.width, name, i, line)
			}
		}
	}
	forEachModeView(t, check)
}

// Outside text in the status line (hostname, version, notice) keeps wide CJK but loses ambiguous-width runes.
func TestStatusLineStripsAmbiguous(t *testing.T) {
	m := statusModel(t, 160)
	m.hostname, m.version, m.notice = "主機-é", "v1—x", "bad ±\t"
	line := statusOf(m.View())
	if !strings.Contains(line, "v1?x | 主機-? |") || !strings.Contains(line, "bad ??") {
		t.Errorf("status line = %q", line)
	}
	for _, r := range line {
		if width.LookupRune(r).Kind() == width.EastAsianAmbiguous {
			t.Errorf("status line has ambiguous-width %q: %q", r, line)
		}
	}
	if w := lipgloss.Width(line); w != m.width {
		t.Errorf("status line is %d cells, want %d: %q", w, m.width, line)
	}
}

// setSpareLastColumn switches the Windows layout seam for one test.
func setSpareLastColumn(t *testing.T, on bool) {
	t.Helper()
	old := spareLastColumn
	spareLastColumn = on
	t.Cleanup(func() { spareLastColumn = old })
}

// With spareLastColumn every line, including the fitted confirm prompt and notice, stays out of the last column.
func TestSpareLastColumn(t *testing.T) {
	for _, spare := range []bool{false, true} {
		setSpareLastColumn(t, spare)
		if got := layoutWidth(1); got != 1 {
			t.Errorf("spare %v: layoutWidth(1) = %d, want 1", spare, got)
		}
		for width := 20; width <= 200; width++ {
			want := width
			if spare {
				want--
			}
			resize := func(m model) model {
				next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
				return next.(model)
			}
			m := statusModel(t, 0)
			m.notice = "warning: 12 unknown config keys (listed on exit)"
			m = resize(m)
			if m.width != want {
				t.Fatalf("spare %v: window %d laid out at %d, want %d", spare, width, m.width, want)
			}
			views := map[string]model{
				"rows":         m,
				"frozen":       press(m, "z"),
				"confirm DF":   press(m, "d"),
				"confirm size": press(m, "p"),
				"help":         press(m, "?"),
			}
			if width%10 == 0 {
				views["menu"] = press(resize(menuModel(t, 0, 30, 25, "p03")), "o")
			}
			for what, v := range views {
				for i, line := range strings.Split(v.View(), "\n") {
					if w := lipgloss.Width(line); w > want {
						t.Fatalf("spare %v %s: window %d, line %d is %d cells, want <= %d", spare, what, width, i, w, want)
					}
				}
			}
			if width == 200 {
				if !strings.Contains(statusOf(m.View()), "warning: 12 unknown") || !strings.HasPrefix(footerOf(press(m, "d").View()), " Press d again") {
					t.Errorf("spare %v: notice or confirm prompt missing at width %d", spare, width)
				}
			}
		}
	}
}
