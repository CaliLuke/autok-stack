package main

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// logTailLines bounds how much of a log is kept for display. It exceeds any
// realistic log panel height, so tall terminals are filled instead of showing
// a short fixed tail.
const logTailLines = 200

const tabWidth = 8

// sanitizeLogText turns raw process output into lines that occupy exactly the
// cells their width reports. Terminal control output (colors, cursor moves,
// progress-bar carriage returns, tabs) would otherwise move the cursor or
// overrun the panel border once drawn inside the dashboard.
func sanitizeLogText(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = sanitizeLogLine(line)
	}
	return lines
}

// sanitizeLogLine keeps what a terminal would leave visible for one line: the
// text after the last carriage return, with escape sequences and other control
// characters removed and tabs expanded to their stops.
func sanitizeLogLine(line string) string {
	line = strings.TrimRight(line, "\r")
	if i := strings.LastIndexByte(line, '\r'); i >= 0 {
		line = line[i+1:]
	}
	line = ansi.Strip(line)
	var b strings.Builder
	col := 0
	for _, r := range line {
		switch {
		case r == '\t':
			pad := tabWidth - col%tabWidth
			b.WriteString(strings.Repeat(" ", pad))
			col += pad
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			continue
		default:
			b.WriteRune(r)
			col += ansi.StringWidth(string(r))
		}
	}
	return b.String()
}

// singleLine folds multi-line messages, such as joined errors, onto one row.
func singleLine(text string) string {
	lines := sanitizeLogText(strings.TrimSpace(text))
	kept := lines[:0]
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, " · ")
}
