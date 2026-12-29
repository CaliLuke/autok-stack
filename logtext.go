package main

import (
	"strings"
	"unicode"
	"unicode/utf8"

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
func sanitizeLogText(text string, maxLines int) []string {
	lines := strings.Split(text, "\n")
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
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
	if strings.IndexFunc(line, unicode.IsControl) < 0 && utf8.ValidString(line) {
		return line
	}
	line = strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, ansi.Strip(line))
	if !strings.ContainsRune(line, '\t') {
		return line
	}
	// A tab always lands on a multiple of tabWidth. Measure whole grapheme
	// clusters between tabs, including emoji made up of several runes.
	var b strings.Builder
	for {
		segment, rest, found := strings.Cut(line, "\t")
		b.WriteString(segment)
		if !found {
			return b.String()
		}
		b.WriteString(strings.Repeat(" ", tabWidth-ansi.StringWidth(segment)%tabWidth))
		line = rest
	}
}

// singleLine folds multi-line messages, such as joined errors, onto one row.
func singleLine(text string) string {
	text = strings.TrimSpace(text)
	if !strings.ContainsRune(text, '\n') {
		return strings.TrimSpace(sanitizeLogLine(text))
	}
	lines := sanitizeLogText(text, 0)
	kept := lines[:0]
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, " · ")
}
