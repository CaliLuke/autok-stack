package main

import (
	"context"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type tickMsg time.Time
type spinnerTickMsg time.Time

type model struct {
	rootDir       string
	logDir        string
	title         string
	maxLogBytes   int64
	services      map[string]*serviceState
	order         []string
	exitCh        chan processExitMsg
	shuttingDown  bool
	anyExited     bool
	selected      int
	lastWheelAt   time.Time
	lastWheel     tea.MouseButton
	selectingText bool
	selectionView string
	showingInfo   bool
	linkError     string
	width         int
	height        int
	styles        styles
	spinnerFrame  int
	runtimeCtx    context.Context
	cancel        context.CancelFunc
	operations    *operationTracker
	healthBusy    bool
	earlyExits    map[serviceGeneration]error
	interrupted   bool
	bootResults   <-chan serviceBootResultMsg
	bootRemaining int
	bootDone      <-chan struct{}
	shutdownReady bool
	shutdownStart bool
	shutdownPhase string
	shutdownErr   error
	shutdownCh    <-chan shutdownProgressMsg
}

func tickCmd() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func spinnerTickCmd() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg {
		return spinnerTickMsg(t)
	})
}

func waitForExitCmd(ch <-chan processExitMsg) tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func waitForBootResultCmd(ch <-chan serviceBootResultMsg) tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func (m model) Init() tea.Cmd {
	commands := []tea.Cmd{tickCmd(), spinnerTickCmd(), waitForExitCmd(m.exitCh)}
	if m.bootRemaining > 0 {
		commands = append(commands, waitForBootResultCmd(m.bootResults))
	}
	return tea.Batch(commands...)
}

// anyAnimating reports whether something on screen wants a fast redraw.
// Avoids burning a 100ms tick when the dashboard is not showing a spinner.
func (m model) anyAnimating() bool {
	for _, s := range m.services {
		if s != nil && (s.startPending || s.starting || s.restarting || s.stopping) {
			return true
		}
	}
	return false
}

func (m model) dependenciesReady(cfg serviceConfig) error {
	for _, key := range cfg.DependsOn {
		dependency := m.services[key]
		if dependency == nil || dependency.starting || !dependency.running || dependency.restarting || dependency.exitErr != nil {
			return fmt.Errorf("dependency %s is not ready", key)
		}
	}
	return nil
}

func (m model) currentlyDegraded() bool {
	for _, state := range m.services {
		if state != nil && (state.inactive || state.startPending || state.starting) {
			continue
		}
		if state == nil || !state.running || state.restarting || state.exitErr != nil {
			return true
		}
	}
	return false
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.handleMessage(msg)
	if !m.shuttingDown {
		cmd = m.advanceStarts(cmd)
		m.anyExited = m.currentlyDegraded()
	}
	return m, cmd
}

func (m *model) handleMessage(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case serviceBootResultMsg:
		return m.applyBootResult(msg)
	case shutdownMsg:
		return m.requestShutdown(true)
	case shutdownReadyMsg:
		m.shutdownReady = true
		if m.bootRemaining > 0 {
			m.shutdownPhase = "canceling startup"
			return nil
		}
		return m.beginVisibleShutdown()
	case shutdownProgressMsg:
		return m.handleShutdownProgress(msg)
	case shutdownQuitMsg:
		return tea.Quit
	case linkOpenedMsg:
		m.linkError = ""
		if msg.err != nil {
			m.linkError = "Could not open link: " + msg.err.Error()
		}
		return nil
	case tea.KeyMsg:
		return m.handleKey(msg.String())
	case tea.MouseMsg:
		return m.handleMouse(msg, time.Now())
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if m.selectingText {
			m.selectionView = ""
			m.selectionView = m.View()
		}
	case spinnerTickMsg:
		m.spinnerFrame++
		if m.anyAnimating() {
			return spinnerTickCmd()
		}
		// Schedule one more tick so we resume animation as soon as state changes.
		return tea.Tick(500*time.Millisecond, func(t time.Time) tea.Msg {
			return spinnerTickMsg(t)
		})
	case tickMsg:
		return m.tick(time.Now())
	case healthCheckMsg:
		return m.applyHealthChecks(msg)
	case restartResultMsg:
		// Pending results remain owned by the tracker during shutdown.
		if !m.shuttingDown {
			m.applyRestartResult(msg)
		}
	case stopResultMsg:
		return m.applyStopResult(msg)
	case processExitMsg:
		m.applyProcessExit(msg)
		return waitForExitCmd(m.exitCh)
	}
	return nil
}

func (m *model) tick(now time.Time) tea.Cmd {
	if selected := m.selectedState(); selected != nil && !selected.inactive && !selected.config.isComposeService() {
		selected.lastLogTail = readLogTail(selected.config.LogFile, logTailLines)
	}
	commands := []tea.Cmd{tickCmd()}
	if m.shuttingDown {
		return commands[0]
	}
	for _, key := range m.order {
		state := m.services[key]
		if state == nil || state.inactive || state.startPending || state.starting || state.restarting {
			continue
		}
		resetRestartBackoffAfterHealthy(state, now)
		cfg := state.config
		retry := !state.running && cfg.AutoRestart && !now.Before(state.nextRestartAt)
		rebind := state.running && !cfg.isComposeService() && cfg.portPlan != nil && cfg.portPlan.changed(cfg)
		if (retry || rebind) && m.dependenciesReady(cfg) == nil {
			commands = append(commands, m.restart(state))
		}
	}
	if !m.healthBusy {
		m.healthBusy = true
		commands = append(commands, healthCheckCmd(m.runtimeCtx, m.operations, m.services))
	}
	return tea.Batch(commands...)
}

func (m model) selectedState() *serviceState {
	if len(m.order) == 0 {
		return &serviceState{config: serviceConfig{Name: "unknown"}}
	}
	if m.selected < 0 {
		m.selected = 0
	}
	if m.selected >= len(m.order) {
		m.selected = len(m.order) - 1
	}
	return m.services[m.order[m.selected]]
}

func (m *model) refreshSelectedLog() {
	m.linkError = ""
	if len(m.order) == 0 {
		return
	}
	state := m.services[m.order[m.selected]]
	if state == nil {
		return
	}
	if state.config.isComposeService() {
		return
	}
	state.lastLogTail = readLogTail(state.config.LogFile, logTailLines)
}
