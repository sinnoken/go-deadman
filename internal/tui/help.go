package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// ---------------------------------------------------------
// Help screen: toggled with ?, replaces the data rows to list every key.
// ---------------------------------------------------------

const helpKeyW = 22 // width of the key column

// helpKeys returns the help rows (key, description), one per binding in table order.
func helpKeys() [][2]string {
	rows := make([][2]string, len(bindings))
	for i, b := range bindings {
		rows[i] = [2]string{b.help, b.desc}
	}
	return rows
}

// helpMinDescW is the minimum description width; if it does not fit after the key column, the key takes its own line and the description is indented below.
const helpMinDescW = 20

// helpStackIndent is the description indent on narrow screens (key on its own line).
const helpStackIndent = 2

// helpLines returns the full help, each line within width: descriptions wrap by width and continuation lines align to the description column; nothing is truncated.
// The key column is colored after padding. The line count may exceed the screen; helpOff scrolls (issue #24).
func helpLines(width int) []string {
	avail := width - indW
	if avail <= 0 {
		return nil
	}
	pad := strings.Repeat(" ", indW)
	keyW := min(helpKeyW, avail)
	descW := avail - keyW - 1
	stacked := descW < helpMinDescW
	indent := 0
	if stacked {
		indent = min(helpStackIndent, avail-1)
		descW = avail - indent
	}
	var out []string
	for _, k := range helpKeys() {
		desc := wrapText(k[1], descW)
		if stacked {
			for _, line := range wrapText(k[0], avail) {
				out = append(out, pad+arrowStyle.Render(line))
			}
			for _, line := range desc {
				out = append(out, pad+strings.Repeat(" ", indent)+line)
			}
			continue
		}
		cont := strings.Repeat(" ", keyW)
		for i, line := range desc {
			if i == 0 {
				out = append(out, pad+arrowStyle.Render(fitWidth(k[0], keyW))+" "+line)
			} else {
				out = append(out, pad+cont+" "+line)
			}
		}
	}
	return out
}

// helpKey handles keys on the help screen: ? and Esc close it and the scroll keys scroll it; all others are ignored
// so r cannot reset stats by accident while reading help.
func (m model) helpKey(key string) (tea.Model, tea.Cmd) {
	if key == "?" || key == "esc" {
		m.help, m.helpOff = false, 0
	} else if off, ok := scrollTo(key, m.helpOff, m.visibleRows(), m.helpLineCount()); ok {
		m.helpOff = m.clampHelp(off)
	}
	return m, nil
}

// helpLineCount is the total help line count at the current width.
func (m model) helpLineCount() int {
	return len(helpLines(m.width))
}

// clampHelp limits the help scroll offset to 0 through the start of the last page.
func (m model) clampHelp(off int) int {
	return max(min(off, m.helpLineCount()-m.visibleRows()), 0)
}

// wrapText wraps on spaces to at most width cells per line (width < 1 counts as 1); a word longer than width is cut.
// It returns at least one line so an entry without a description still gets its key line.
func wrapText(s string, width int) []string {
	width = max(width, 1)
	var lines []string
	line := ""
	for _, word := range strings.Fields(s) {
		for lipgloss.Width(word) > width {
			if line != "" {
				lines = append(lines, line)
				line = ""
			}
			head := widthPrefix(word, width)
			lines = append(lines, head)
			word = word[len(head):]
		}
		switch {
		case word == "":
		case line == "":
			line = word
		case lipgloss.Width(line)+1+lipgloss.Width(word) <= width:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" || len(lines) == 0 {
		lines = append(lines, line)
	}
	return lines
}

// widthPrefix returns the longest prefix of s within width cells; if the first character already exceeds it, that character is returned anyway so callers cannot loop forever.
func widthPrefix(s string, width int) string {
	w := 0
	for i, r := range s {
		rw := lipgloss.Width(string(r))
		if i > 0 && w+rw > width {
			return s[:i]
		}
		w += rw
	}
	return s
}
