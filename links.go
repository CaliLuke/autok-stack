package main

import (
	"context"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

const linkHint = "click URL · o first link · m select text"
const textSelectionHint = "select text / open links · m resume · q quit"

var logURLPattern = regexp.MustCompile(`https?://[^\s<>"'` + "`" + `\x00-\x1f│]+`)

type visibleLink struct {
	url        string
	x, endX, y int
}

type linkOpenedMsg struct{ err error }

// Match a complete URL only where that same log row displays it. A clipped
// prefix can coincide with a shorter URL elsewhere in the log, and command
// lines and service names can repeat URLs that have already scrolled away.
func (f frame) visibleLinks() []visibleLink {
	var links []visibleLink
	for i, line := range f.logLines {
		y := f.logY + i
		if y >= len(f.lines) {
			break
		}
		if !strings.Contains(line, "http") {
			continue
		}
		shown := ansi.TruncateLeft(ansi.Strip(f.lines[y]), f.logX, "")
		for _, span := range logURLPattern.FindAllStringIndex(line, -1) {
			raw := trimURLPunctuation(line[span[0]:span[1]])
			if !strings.HasPrefix(shown, line[:span[0]+len(raw)]) {
				break
			}
			if target := browserURL(raw); target != "" {
				x := f.logX + ansi.StringWidth(line[:span[0]])
				links = append(links, visibleLink{url: target, x: x, endX: x + ansi.StringWidth(raw), y: y})
			}
		}
	}
	return links
}

func trimURLPunctuation(raw string) string {
	raw = strings.TrimRight(raw, ".,;!?")
	for _, pair := range [][2]string{{"(", ")"}, {"[", "]"}, {"{", "}"}} {
		excess := strings.Count(raw, pair[1]) - strings.Count(raw, pair[0])
		for excess > 0 && strings.HasSuffix(raw, pair[1]) {
			raw = strings.TrimSuffix(raw, pair[1])
			excess--
		}
	}
	return raw
}

func browserURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return ""
	}
	// Servers advertise wildcard bind addresses, which are not browser targets.
	if host := parsed.Hostname(); host == "0.0.0.0" || host == "::" {
		port := parsed.Port()
		parsed.Host = "localhost"
		if port != "" {
			parsed.Host = net.JoinHostPort("localhost", port)
		}
	}
	return parsed.String()
}

func openLinkCmd(target string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		name := "xdg-open"
		if runtime.GOOS == "darwin" {
			name = "open"
		}
		// Pass the URL as one argument, never through a shell. Keep opener output
		// away from the alternate screen and report failures through Update.
		return linkOpenedMsg{err: exec.CommandContext(ctx, name, target).Run()}
	}
}
