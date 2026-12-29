package main

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"
)

// TestUISnapshot renders the TUI at representative sizes/states with the lipgloss
// color profile forced to Ascii, then writes each snapshot to .tmp/snapshots/
// so we can read the rendered UI without a real terminal.
//
// Run with: go test -run TestUISnapshot -v
func TestUISnapshot(t *testing.T) {
	// Force ASCII renderer so output is human-readable when we cat the files.
	withColorProfile(t, termenv.Ascii)

	cases := []struct {
		name   string
		width  int
		height int
		mutate func(*model)
	}{
		{name: "wide-healthy", width: 140, height: 40},
		{name: "medium-healthy", width: 100, height: 28},
		{name: "narrow-healthy", width: 70, height: 20},
		{name: "compact-fallback", width: 50, height: 10},
		{name: "compact-failed", width: 50, height: 10, mutate: func(m *model) {
			optionalScene(m)
			state := m.selectedState()
			state.inactive = false
			state.exitErr = fmt.Errorf("dependency server failed: readiness timeout")
			m.anyExited = true
		}},
		{name: "wide-links", width: 140, height: 40, mutate: linkScene},
		{name: "narrow-links", width: 70, height: 20, mutate: linkScene},
		{name: "compact-links", width: 50, height: 10, mutate: linkScene},
		{name: "link-open-error", width: 70, height: 20, mutate: func(m *model) {
			linkScene(m)
			m.linkError = "Could not open link: exit status 1"
		}},
		{name: "wide-info", width: 140, height: 40, mutate: showInfoScene},
		{name: "narrow-info", width: 70, height: 20, mutate: showInfoScene},
		{name: "compact-info", width: 50, height: 10, mutate: showInfoScene},
		{name: "wide-optional", width: 140, height: 40, mutate: optionalScene},
		{name: "narrow-optional", width: 70, height: 20, mutate: optionalScene},
		{name: "compact-optional", width: 50, height: 10, mutate: optionalScene},
		{name: "optional-waiting", width: 100, height: 28, mutate: func(m *model) {
			optionalScene(m)
			m.selectedState().inactive = false
			m.selectedState().startPending = true
			m.selectedState().config.DependsOn = []string{"server"}
		}},
		{name: "optional-failed", width: 100, height: 28, mutate: func(m *model) {
			optionalScene(m)
			m.selectedState().inactive = false
			m.selectedState().exitErr = fmt.Errorf("dependency server failed: readiness timeout")
			m.anyExited = true
		}},
		{name: "wide-text-selection", width: 140, height: 40, mutate: func(m *model) {
			updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
			*m = updated.(model)
		}},
		{name: "narrow-text-selection", width: 70, height: 20, mutate: func(m *model) {
			updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
			*m = updated.(model)
		}},
		{name: "compact-text-selection", width: 50, height: 10, mutate: func(m *model) {
			updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
			*m = updated.(model)
		}},
		{name: "wide-reassigned-ports", width: 140, height: 40, mutate: func(m *model) {
			m.services["server"].config.Ports = []string{"8001"}
			m.services["logal"].config.Ports = []string{"14317", "14318", "13134"}
			m.services["server"].lastLogTail = "[stack] port 8000 occupied; using 8001"
			m.selected = 3
		}},
		{name: "compact-reassigned-ports", width: 50, height: 10, mutate: func(m *model) {
			m.services["server"].config.Ports = []string{"8001"}
		}},
		{name: "wide-mixed-states", width: 140, height: 40, mutate: func(m *model) {
			m.services["logal"].running = false
			m.services["logal"].starting = true
			m.services["server"].running = false
			m.services["server"].exitErr = fmt.Errorf("dial tcp 127.0.0.1:5432: connect: connection refused")
			m.services["server"].stoppedAt = time.Now()
			m.services["frontend"].restarting = true
			m.services["admin"].running = false
			m.anyExited = true
		}},
		{name: "wide-spinner-frame-5", width: 140, height: 40, mutate: func(m *model) {
			m.services["frontend"].restarting = true
			m.services["server"].restarting = true
			m.spinnerFrame = 5
		}},
		{name: "wide-degraded-flash-on", width: 140, height: 40, mutate: func(m *model) {
			m.services["server"].running = false
			m.services["server"].exitErr = fmt.Errorf("uvicorn exited with code 1")
			m.anyExited = true
			m.spinnerFrame = 0 // flash "on" half of the cycle
		}},
		{name: "wide-degraded-flash-off", width: 140, height: 40, mutate: func(m *model) {
			m.services["server"].running = false
			m.services["server"].exitErr = fmt.Errorf("uvicorn exited with code 1")
			m.anyExited = true
			m.spinnerFrame = 5 // flash "off" half of the cycle
		}},
		{name: "wide-selected-server", width: 140, height: 40, mutate: func(m *model) {
			m.selected = 3 // server
		}},
		{name: "wide-shutting-down", width: 140, height: 40, mutate: func(m *model) {
			m.shuttingDown = true
			m.shutdownPhase = "stopping services"
			m.services["postgres"].keptRunning = true
			m.services["typedb"].keptRunning = true
			m.services["logal"].running = false
			m.services["logal"].pid = 0
			m.services["logal"].shutdownDone = true
			m.services["server"].stopping = true
			m.services["frontend"].stopping = true
			m.selected = 3
		}},
		{name: "compact-shutting-down", width: 50, height: 10, mutate: func(m *model) {
			m.shuttingDown = true
			m.shutdownPhase = "stopping services"
			m.services["postgres"].keptRunning = true
			m.services["server"].stopping = true
		}},
		{name: "autok-wide", width: 140, height: 40, mutate: autokScene},
		{name: "autok-medium", width: 100, height: 28, mutate: autokScene},
		{name: "autok-short-band-hero", width: 120, height: 18, mutate: autokScene},
		{name: "autok-short-single-footer", width: 100, height: 16, mutate: autokScene},
		{name: "autok-too-short-compact", width: 120, height: 14, mutate: autokScene},
		{name: "autok-narrow", width: 60, height: 24, mutate: func(m *model) {
			autokScene(m)
			m.selected = 6 // Design Storybook: the widest name
		}},
		{name: "autok-tabbed-log", width: 100, height: 28, mutate: func(m *model) {
			autokScene(m)
			m.selected = 2 // Logal
		}},
		{name: "autok-long-exit-error", width: 80, height: 24, mutate: func(m *model) {
			autokScene(m)
			m.selected = 3
			m.services["server"].running = false
			m.services["server"].exitErr = errors.Join(fmt.Errorf("readiness timeout after 5m0s"), fmt.Errorf("process exited: exit status 1"))
			m.anyExited = true
		}},
		{name: "narrow-shutting-down", width: 70, height: 20, mutate: func(m *model) {
			m.shuttingDown = true
			m.shutdownPhase = "draining in-flight work"
			m.services["postgres"].keptRunning = true
			m.services["typedb"].keptRunning = true
			m.services["server"].stopping = true
			m.selected = 3
		}},
	}

	outDir := ".tmp/snapshots"
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		m := newFakeModel()
		m.width = tc.width
		m.height = tc.height
		if tc.mutate != nil {
			tc.mutate(&m)
		}

		rendered := stripANSI(m.View())
		path := fmt.Sprintf("%s/%s.txt", outDir, tc.name)
		header := fmt.Sprintf("=== %s  (%dx%d) ===\n", tc.name, tc.width, tc.height)
		if err := os.WriteFile(path, []byte(header+rendered+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", path)
	}
}

func showInfoScene(m *model) {
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	*m = updated.(model)
}

func TestInfoScreenOpensAndCloses(t *testing.T) {
	m := newFakeModel()
	m.width, m.height = 100, 28

	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	opened := updated.(model)
	if !opened.showingInfo {
		t.Fatal("info screen did not open")
	}
	if !strings.Contains(stripANSI(opened.View()), "version  "+version) {
		t.Fatalf("info screen did not render the build version: %q", stripANSI(opened.View()))
	}

	updated, _ = opened.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if updated.(model).showingInfo {
		t.Fatal("info screen did not close on escape")
	}
}

func linkScene(m *model) {
	m.selected = 4
	m.selectedState().lastLogTail = "  ➜ Local: http://localhost:3000/\n  ➜ Docs:  https://example.com/docs"
}

func optionalScene(m *model) {
	for _, key := range []string{"frontend", "admin"} {
		cfg := m.services[key].config
		cfg.ManualStart = true
		m.services[key] = &serviceState{config: cfg, inactive: true}
	}
	m.selected = len(m.order) - 1
}

// Real Vite output: SGR colors around URLs. A rune-based truncation used to cut
// these escapes apart and let the remainder swallow the panel border.
const viteLog = "[stack] started pid=4299 generation=1\n$ bun scripts/dev.mjs\n[dev] Local HTTPS enabled at https://localhost:3000\n" +
	"\x1b[2m1:40:57 PM\x1b[22m \x1b[36m\x1b[1m[vite+]\x1b[22m\x1b[39m \x1b[90m\x1b[2m(client)\x1b[22m\x1b[39m Re-optimizing dependencies because vite config has changed\n\n" +
	"  \x1b[34m\x1b[1mVITE+\x1b[22m v1.4.0\x1b[39m  \x1b[2mready in \x1b[0m\x1b[1m4454\x1b[22m\x1b[2m\x1b[0m ms\x1b[22m\n\n" +
	"  \x1b[32m➜\x1b[39m  \x1b[1mLocal\x1b[22m:   \x1b[36mhttps://localhost:\x1b[1m3000\x1b[22m/\x1b[39m\n" +
	"  \x1b[32m➜\x1b[39m  \x1b[1mNetwork\x1b[22m: \x1b[36mhttps://192.168.1.72:\x1b[1m3000\x1b[22m/\x1b[39m  \x1b[2men0\x1b[22m\n" +
	"installing deps 10%\rinstalling deps 55%\rinstalling deps 100%"

// Logal writes tab-separated fields; each tab spans up to eight cells.
const logalLog = "2026-11-06T13:40:55.101-0800\tinfo\tcollector\tlistening\t{\"grpc\": \"127.0.0.1:4317\"}\n" +
	"2026-11-06T13:40:55.102-0800\tinfo\tstore\topened\t{\"path\": \".tmp/dev-stack/logal-4318/otel.debug.sqlite\"}"

// autokScene mirrors autok's stack.toml: nine services, two optional
// storybooks, three-port Logal, and real log output with escapes and tabs.
func autokScene(m *model) {
	m.services["logal"].config.Ports = []string{"4317", "4318", "13133"}
	m.services["logal"].lastLogTail = logalLog
	m.services["frontend"].config.Ports = []string{"3000", "3002"}
	m.services["frontend"].lastLogTail = viteLog
	m.services["admin"].config.Ports = []string{"5173", "5174"}
	m.services["server"].config.Command = []string{"./dev.sh"}
	for _, s := range []struct{ key, name, port string }{{"storybook-app", "App Storybook", "6009"}, {"storybook-design", "Design Storybook", "6007"}} {
		m.services[s.key] = &serviceState{
			config: serviceConfig{
				Key:         s.key,
				Name:        s.name,
				Ports:       []string{s.port},
				LogFile:     "/Users/luca/code/autok/.tmp/dev-stack/" + s.key + ".log",
				Command:     []string{"bun", "run", "storybook", "--port", s.port, "--ci", "--exact-port"},
				ManualStart: true,
			},
			inactive: true,
		}
	}
	m.order = []string{"postgres", "typedb", "logal", "server", "frontend", "storybook-app", "storybook-design", "auth", "admin"}
	m.selected = 4
}

func newFakeModel() model {
	now := time.Now()
	services := map[string]*serviceState{}
	order := []string{"postgres", "typedb", "logal", "server", "frontend", "auth", "admin"}

	specs := []struct {
		key, name string
		ports     []string
		isCompose bool
		uptimeS   int
		pid       int
		log       string
	}{
		{"postgres", "Postgres", []string{"8002", "6432"}, true, 3600, 0, "postgres   running Up 1 hour\npgbouncer  running Up 1 hour"},
		{"typedb", "TypeDB", []string{"1729", "8003"}, true, 3600, 0, "typedb     running Up 1 hour health=healthy"},
		{"logal", "Logal", []string{"4318", "3847", "3848"}, false, 180, 12345, "[2026-05-15 16:42:01] INFO logal listener bound\n[2026-05-15 16:42:01] INFO buffer ready"},
		{"server", "Server", []string{"8000"}, false, 95, 12346, "INFO     Uvicorn running on http://0.0.0.0:8000\nINFO     Started reloader process [12346] using StatReload"},
		{"frontend", "Frontend", []string{"3000"}, false, 60, 12347, "  VITE v5.4.10  ready in 312 ms\n  ➜  Local:   http://localhost:3000/\n  ➜  Network: use --host to expose"},
		{"auth", "Auth", []string{"3001"}, false, 45, 12348, "[auth] listening on :3001\n[auth] better-auth ready"},
		{"admin", "Admin", []string{"5173"}, false, 30, 12349, "  VITE v5.4.10  ready in 280 ms\n  ➜  Local:   http://localhost:5173/"},
	}

	for _, s := range specs {
		cfg := serviceConfig{
			Key:     s.key,
			Name:    s.name,
			Ports:   s.ports,
			WorkDir: "/Users/luca/code/autok/" + s.key,
			LogFile: "/Users/luca/code/autok/.tmp/dev-stack/" + s.key + ".log",
			Command: []string{"bun", "run", "dev"},
		}
		if s.isCompose {
			cfg.ComposeFile = "/Users/luca/code/autok/autok-server/docker-compose.yml"
			cfg.ComposeServices = []string{s.key}
		}
		services[s.key] = &serviceState{
			config:      cfg,
			pid:         s.pid,
			running:     true,
			startedAt:   now.Add(-time.Duration(s.uptimeS) * time.Second),
			lastLogTail: s.log,
		}
	}

	return model{
		rootDir:     "/Users/luca/code/autok",
		logDir:      "/Users/luca/code/autok/.tmp/dev-stack",
		title:       "AUTO-K STACK",
		maxLogBytes: 1048576,
		services:    services,
		order:       order,
		styles:      newStyles(),
	}
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func stripANSI(s string) string {
	clean := ansiRE.ReplaceAllString(s, "")
	// Remove trailing spaces per line so snapshots aren't ragged when re-viewed.
	lines := strings.Split(clean, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return strings.Join(lines, "\n")
}
