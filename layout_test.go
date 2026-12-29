package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

// layoutScenes are the states whose content most often stresses the layout.
var layoutScenes = map[string]func(*model){
	"default": func(*model) {},
	"autok":   autokScene,
	"autok-long-error": func(m *model) {
		autokScene(m)
		m.services["server"].running = false
		m.services["server"].exitErr = errors.Join(errors.New(strings.Repeat("readiness timeout ", 12)), errors.New("exit status 1"))
		m.anyExited = true
	},
	"autok-link-error": func(m *model) {
		autokScene(m)
		m.linkError = "Could not open link: " + strings.Repeat("exit status 1 ", 10)
	},
	"autok-shutdown": func(m *model) {
		autokScene(m)
		m.shuttingDown = true
		m.shutdownPhase = "draining in-flight work"
		m.services["server"].stopping = true
		m.services["logal"].shutdownErr = errors.New("signal: killed\nprocess group still alive")
	},
	"autok-info": func(m *model) {
		autokScene(m)
		m.showingInfo = true
	},
	"autok-text-selection": func(m *model) {
		autokScene(m)
		updated, _ := m.Update(keyRune('m'))
		*m = updated.(model)
	},
	"wide-content": func(m *model) {
		autokScene(m)
		m.title = strings.Repeat("A VERY LONG STACK TITLE ", 6)
		m.services["admin"].config.Name = "管理画面サービス名"
		m.services["auth"].config.Ports = []string{"30001", "30002", "30003", "30004", "30005", "30006"}
		m.services["frontend"].lastLogTail = "界界界 " + strings.Repeat("emoji 🚀 ", 40) + "\n\x1b[2Kcleared\x1b[1A\x07 bell\tand\ttabs"
	},
}

func keyRune(r rune) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}} }

// Every frame must fit the terminal: a line one cell too wide wraps, and a
// frame one row too tall scrolls, both of which corrupt the whole screen.
// Bubble Tea would hide either by cutting the frame, losing borders or the hero.
// The dashboard must also fill the terminal exactly and map each service row
// to the row that actually shows that service.
func TestFramesFitTerminal(t *testing.T) {
	withColorProfile(t, termenv.TrueColor)
	for name, scene := range layoutScenes {
		for width := 20; width <= 160; width += 11 {
			for height := 4; height <= 48; height += 3 {
				base := newFakeModel()
				scene(&base)
				for _, selected := range []int{0, len(base.order) / 2, len(base.order) - 1} {
					m := base
					m.width, m.height, m.selected = width, height, selected
					if m.selectingText {
						m.selectionView = ""
						m.selectionView = m.View()
					}
					// Check the unclipped layout: the final clip must never be what
					// keeps a section inside the terminal.
					f := m.layoutFrame()
					if isCompact(f) || m.selectingText || (m.showingInfo && (width < 26 || height < 7)) {
						// Plain-text fallbacks and the frozen selection rely on the clip by design.
						f = m.frame()
					}
					label := fmt.Sprintf("%s %dx%d selected=%d", name, width, height, selected)
					if len(f.lines) > height {
						t.Fatalf("%s: %d lines exceed height", label, len(f.lines))
					}
					for y, line := range f.lines {
						if w := ansi.StringWidth(line); w > width {
							t.Fatalf("%s: line %d is %d cells: %q", label, y, w, ansi.Strip(line))
						}
					}
					dashboard := !isCompact(f) && !m.showingInfo && !m.selectingText
					if dashboard {
						if len(f.lines) != height {
							t.Fatalf("%s: dashboard has %d lines, want %d", label, len(f.lines), height)
						}
						for y, line := range f.lines {
							if w := ansi.StringWidth(line); w != width {
								t.Fatalf("%s: dashboard line %d is %d cells, want %d", label, y, w, width)
							}
						}
					}
					if dashboard {
						// The hero is one band line or a 3-line box plus margin; a
						// wrapped hero would still fill the frame, so check it directly.
						headerY := len(f.lines)
						for y := range f.rows {
							headerY = min(headerY, y-1)
						}
						if headerY != 1 && headerY != 4 || !strings.Contains(ansi.Strip(f.lines[headerY]), "service") {
							t.Fatalf("%s: list header at row %d: %q", label, headerY, ansi.Strip(f.lines[max(0, headerY)]))
						}
					}
					if isCompact(f) && height >= 6 {
						if want := compactFooterTail(m); !strings.HasPrefix(want, strings.TrimRight(ansi.Strip(f.lines[len(f.lines)-1]), " ")) {
							t.Fatalf("%s: compact footer missing; last line %q, want %q", label, ansi.Strip(f.lines[len(f.lines)-1]), want)
						}
					}
					for y, index := range f.rows {
						state := m.services[m.order[index]]
						prefix := truncateText(state.config.Name, 4)
						prefix = strings.TrimSuffix(prefix, "…")
						if !strings.Contains(ansi.Strip(f.lines[y]), prefix) {
							t.Fatalf("%s: row %d maps to %s but shows %q", label, y, state.config.Name, ansi.Strip(f.lines[y]))
						}
					}
					if !m.showingInfo && !m.selectingText {
						if rowOf(f, m.selected) < 0 {
							t.Fatalf("%s: selected service is not visible", label)
						}
					}
				}
			}
		}
	}
}

// compactFooterTail is the last line the compact view must keep visible.
func compactFooterTail(m model) string {
	switch {
	case m.selectingText:
		return textSelectionHint
	case m.shuttingDown:
		return m.shutdownPhase
	case m.linkError != "":
		return m.linkError
	default:
		return linkHint
	}
}

func isCompact(f frame) bool {
	return len(f.lines) > 1 && strings.Contains(ansi.Strip(f.lines[1]), "resize terminal")
}

func rowOf(f frame, index int) int {
	for y, i := range f.rows {
		if i == index {
			return y
		}
	}
	return -1
}

// The dashboard degrades in a fixed order as rows run out: bordered hero,
// one-line hero, single-row footer, then the compact view.
func TestDashboardDegradesByHeight(t *testing.T) {
	m := newFakeModel()
	autokScene(&m)
	m.width = 120
	for _, tc := range []struct {
		height   int
		marker   string
		linkHint bool
		compact  bool
	}{
		{height: 40, marker: " ╭", linkHint: true},
		{height: 20, marker: " ╭", linkHint: true},
		{height: 19, marker: "  AUTO-K STACK", linkHint: true},
		{height: 17, marker: "  AUTO-K STACK", linkHint: true},
		{height: 16, marker: "  AUTO-K STACK"},
		{height: 15, compact: true},
	} {
		m.height = tc.height
		lines := strings.Split(stripANSI(m.View()), "\n")
		if got := strings.Contains(lines[1], "resize terminal"); got != tc.compact {
			t.Errorf("height %d: compact=%v, want %v", tc.height, got, tc.compact)
			continue
		}
		if !tc.compact && !strings.HasPrefix(lines[0], tc.marker) {
			t.Errorf("height %d starts %q, want prefix %q", tc.height, lines[0], tc.marker)
		}
		if !tc.compact && !strings.Contains(stripANSI(m.View()), "j/k move") {
			t.Errorf("height %d lost the key hints", tc.height)
		}
		if got := strings.Contains(stripANSI(m.View()), linkHint); !tc.compact && got != tc.linkHint {
			t.Errorf("height %d: link hint shown=%v, want %v", tc.height, got, tc.linkHint)
		}
	}
}

// Tinted surfaces must be tinted in every cell; an inner style reset used to
// clear the outer background between segments.
func TestTintedSurfacesHaveNoBackgroundGaps(t *testing.T) {
	withColorProfile(t, termenv.TrueColor)
	m := newFakeModel()
	autokScene(&m)
	m.width, m.height = 100, 28
	for _, anyExited := range []bool{false, true} {
		m.anyExited = anyExited
		lines := strings.Split(m.View(), "\n")
		hero := backgroundCells(lines[1])
		for x := 2; x < m.width-2; x++ {
			if x >= len(hero) || !hero[x] {
				t.Fatalf("hero cell %d has no background", x)
			}
		}
		selected := backgroundCells(lines[5+m.selected])
		for x := 1; x < m.width-1; x++ {
			if x >= len(selected) || !selected[x] {
				t.Fatalf("selected row cell %d has no background", x)
			}
		}
		header := backgroundCells(lines[4])
		for x := 1; x < m.width-1; x++ {
			if x >= len(header) || !header[x] {
				t.Fatalf("list header cell %d has no background", x)
			}
		}
	}
	m.height = 18 // one-line hero band
	band := backgroundCells(strings.Split(m.View(), "\n")[0])
	for x := 1; x < m.width-1; x++ {
		if x >= len(band) || !band[x] {
			t.Fatalf("hero band cell %d has no background", x)
		}
	}
}

func TestSanitizeLogLine(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"plain", "ready", "ready"},
		{"sgr", "\x1b[36mhttps://localhost:\x1b[1m3000\x1b[22m/\x1b[39m", "https://localhost:3000/"},
		{"cursor movement", "\x1b[2K\x1b[1Gdone", "done"},
		{"osc hyperlink", "\x1b]8;;https://x.test\x1b\\link\x1b]8;;\x1b\\", "link"},
		{"progress carriage returns", "10%\r55%\r100%", "100%"},
		{"trailing carriage return", "done\r", "done"},
		{"tab stops", "a\tbc\td", "a       bc      d"},
		{"tab after wide rune", "界\tx", "界      x"},
		{"tab after emoji sequence", "👩‍💻\tx", "👩‍💻      x"},
		{"controls", "a\x07b\x08c\x00d", "abcd"},
		{"wide runes kept", "界 ➜ 🚀", "界 ➜ 🚀"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeLogLine(tc.raw); got != tc.want {
				t.Errorf("sanitizeLogLine(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestTruncateTextMeasuresCells(t *testing.T) {
	for _, tc := range []struct {
		value string
		width int
		want  string
	}{
		{"Postgres", 8, "Postgres"},
		{"Postgres", 5, "Post…"},
		{"界界界", 4, "界…"},
		{"abc", 1, "…"},
		{"abc", 0, ""},
		{"\x1b[31mred text\x1b[0m", 4, "\x1b[31mred…\x1b[0m"},
	} {
		if got := truncateText(tc.value, tc.width); got != tc.want || ansi.StringWidth(got) > tc.width {
			t.Errorf("truncateText(%q, %d) = %q, want %q", tc.value, tc.width, got, tc.want)
		}
	}
}

func TestSingleLineFoldsJoinedErrors(t *testing.T) {
	err := errors.Join(errors.New("readiness timeout"), errors.New("\x1b[31mexit status 1\x1b[0m"))
	if got, want := singleLine(err.Error()), "readiness timeout · exit status 1"; got != want {
		t.Errorf("singleLine = %q, want %q", got, want)
	}
}

// backgroundCells reports, per terminal cell, whether a background color is
// active when that cell is drawn.
func backgroundCells(line string) []bool {
	var cells []bool
	bg := false
	for len(line) > 0 {
		if strings.HasPrefix(line, "\x1b[") {
			end := strings.IndexByte(line, 'm')
			for _, param := range sgrParams(line[2:end]) {
				switch param {
				case "0", "", "49":
					bg = false
				case "48":
					bg = true
				}
			}
			line = line[end+1:]
			continue
		}
		r := []rune(line)[0]
		for range max(1, ansi.StringWidth(string(r))) {
			cells = append(cells, bg)
		}
		line = line[len(string(r)):]
	}
	return cells
}

// sgrParams returns the leading parameter of each SGR attribute, skipping
// extended color operands such as "48;2;r;g;b".
func sgrParams(seq string) []string {
	parts := strings.Split(seq, ";")
	var params []string
	for i := 0; i < len(parts); i++ {
		params = append(params, parts[i])
		if (parts[i] == "38" || parts[i] == "48") && i+1 < len(parts) {
			if parts[i+1] == "2" {
				i += 4
			} else {
				i += 2
			}
		}
	}
	return params
}

func withColorProfile(t *testing.T, profile termenv.Profile) {
	t.Helper()
	previous := lipgloss.DefaultRenderer()
	renderer := lipgloss.NewRenderer(nil)
	renderer.SetColorProfile(profile)
	lipgloss.SetDefaultRenderer(renderer)
	t.Cleanup(func() {
		lipgloss.SetDefaultRenderer(previous)
	})
}

func TestDisplayFieldsCannotInjectTerminalRows(t *testing.T) {
	withColorProfile(t, termenv.Ascii)
	for _, width := range []int{50, 100} {
		m := newFakeModel()
		m.width, m.height = width, 28
		m.title = "Title\npart two"
		m.logDir = "my\tlogs\nnext"
		s := m.selectedState()
		s.config.Name = "DB\n\x1b[2Kmore"
		s.config.LogFile = "file\nname.log"
		s.config.Ports = []string{"123\n456"}
		f := m.frame()
		view := m.View()
		if strings.ContainsAny(view, "\x1b\t\r") || strings.Count(view, "\n")+1 != len(f.lines) {
			t.Fatalf("%d: controls escaped into display:\n%s", width, view)
		}
		y := rowOf(f, m.selected)
		if y < 0 || !strings.Contains(f.lines[y], "DB · more") {
			t.Fatalf("%d: row map drifted:\n%s", width, view)
		}
	}
}

func TestCompactRowMarksClippedPID(t *testing.T) {
	m := newFakeModel()
	s := m.selectedState()
	s.pid = 12345
	m.width, m.height = 50, 10
	f := m.frame()
	row := f.lines[rowOf(f, m.selected)]
	if !strings.HasSuffix(row, "pid=12345") {
		t.Fatalf("expected visible PID, got %q", row)
	}
	m.width = ansi.StringWidth(row) - 1
	f = m.frame()
	if row = f.lines[rowOf(f, m.selected)]; !strings.HasSuffix(row, "pid=123…") {
		t.Fatalf("unmarked partial PID in %q", row)
	}
}
