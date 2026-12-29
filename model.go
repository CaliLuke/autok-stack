package main

import (
	"context"
	"errors"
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
	updated, command := m.update(msg)
	next := updated.(model)
	return next.advanceStarts(command)
}

func (m model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case serviceBootResultMsg:
		state := m.services[msg.key]
		if state != nil && state.starting && !msg.state.inactive {
			*state = *msg.state
			m.operations.release(state.process)
			if earlyErr, exited := m.earlyExits[serviceGeneration{msg.key, state.generation}]; exited {
				delete(m.earlyExits, serviceGeneration{msg.key, state.generation})
				if msg.err == nil {
					if earlyErr == nil {
						earlyErr = errors.New("process exited during startup")
					}
					state.running = false
					state.exitErr = earlyErr
					state.retireStoppedProcess()
					state.stoppedAt = time.Now()
				}
			}
		}
		if m.bootRemaining > 0 {
			m.bootRemaining--
		}
		if !m.shuttingDown {
			m.anyExited = m.currentlyDegraded()
		}
		if m.bootRemaining > 0 {
			return m, waitForBootResultCmd(m.bootResults)
		}
		if m.shuttingDown && m.shutdownReady {
			return m, m.beginVisibleShutdown(m.shutdownErr)
		}
		return m, nil
	case shutdownMsg:
		m.selectingText, m.selectionView = false, ""
		return m.requestShutdown(true)
	case shutdownReadyMsg:
		m.shutdownReady = true
		m.shutdownErr = msg.pendingErr
		if m.bootRemaining > 0 {
			m.shutdownPhase = "canceling startup"
			return m, nil
		}
		return m, m.beginVisibleShutdown(msg.pendingErr)
	case shutdownProgressMsg:
		if msg.done {
			m.shutdownErr = msg.err
			if m.shutdownErr != nil {
				m.shutdownPhase = "shutdown errors"
				return m, shutdownQuitCmd(900 * time.Millisecond)
			}
			m.shutdownPhase = "shutdown complete"
			return m, shutdownQuitCmd(400 * time.Millisecond)
		}
		m.applyShutdownProgress(msg)
		return m, waitForShutdownProgressCmd(m.shutdownCh)
	case shutdownQuitMsg:
		return m, tea.Quit
	case linkOpenedMsg:
		m.linkError = ""
		if msg.err != nil {
			m.linkError = "Could not open link: " + msg.err.Error()
		}
		return m, nil
	case tea.KeyMsg:
		if m.showingInfo {
			switch msg.String() {
			case "i", "esc":
				m.showingInfo = false
				return m, nil
			case "ctrl+c", "q":
				return m.requestShutdown(false)
			default:
				return m, nil
			}
		}
		if msg.String() == "i" && !m.shuttingDown && !m.selectingText {
			m.showingInfo = true
			return m, nil
		}
		if msg.String() == "m" && !m.shuttingDown {
			m.selectingText = !m.selectingText
			m.selectionView = ""
			m.lastWheelAt = time.Time{}
			if m.selectingText {
				// Keep the displayed text still while terminal-native selection is active.
				// Supervision continues through Update in the background.
				m.selectionView = m.View()
				return m, tea.DisableMouse
			}
			return m, tea.EnableMouseCellMotion
		}
		if m.selectingText {
			if msg.String() != "q" && msg.String() != "ctrl+c" {
				return m, nil
			}
			m.selectingText, m.selectionView = false, ""
		}
		if m.shuttingDown && msg.String() != "ctrl+c" && msg.String() != "q" {
			return m, nil
		}
		switch msg.String() {
		case "o":
			m.linkError = ""
			if links := m.visibleLinks(); len(links) > 0 {
				return m, openLinkCmd(links[0].url)
			}
			m.linkError = "No complete HTTP(S) link visible in these logs."
		case "ctrl+c", "q":
			return m.requestShutdown(false)
		case "up", "k":
			m.selected = max(0, m.selected-1)
			m.refreshSelectedLog()
		case "down", "j":
			m.selected = min(len(m.order)-1, m.selected+1)
			m.refreshSelectedLog()
		case "g", "home":
			m.selected = 0
			m.refreshSelectedLog()
		case "G", "end":
			if len(m.order) > 0 {
				m.selected = len(m.order) - 1
			}
			m.refreshSelectedLog()
		case "s":
			if state := m.selectedState(); state != nil && !state.running {
				m.requestStart(state.config.Key)
			}
		case "r":
			state := m.selectedState()
			if state == nil || state.startPending || state.starting || state.restarting {
				break
			}
			if state.inactive {
				m.requestStart(state.config.Key)
				break
			}
			if err := m.dependenciesReady(state.config); err != nil {
				state.exitErr = err
				state.lastLogTail = err.Error()
				m.anyExited = m.currentlyDegraded()
				break
			}
			state.restarting = true
			m.anyExited = m.currentlyDegraded()
			return m, restartServiceCmd(m.runtimeCtx, m.operations, state.config.Key, state.config, state.process, state.generation+1, m.maxLogBytes, m.exitCh)
		}
	case tea.MouseMsg:
		if !m.showingInfo && !m.selectingText && !m.shuttingDown && msg.Button == tea.MouseButtonLeft && msg.Action == tea.MouseActionPress {
			for _, link := range m.visibleLinks() {
				if msg.Y == link.y && msg.X >= link.x && msg.X < link.endX {
					m.linkError = ""
					return m, openLinkCmd(link.url)
				}
			}
		}
		m.handleMouse(msg, time.Now())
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
			return m, spinnerTickCmd()
		}
		// Schedule one more tick so we resume animation as soon as state changes.
		return m, tea.Tick(500*time.Millisecond, func(t time.Time) tea.Msg {
			return spinnerTickMsg(t)
		})
	case tickMsg:
		now := time.Now()
		commands := []tea.Cmd{tickCmd()}
		selectedKey := ""
		if selected := m.selectedState(); selected != nil {
			selectedKey = selected.config.Key
		}
		for _, state := range m.services {
			if state.inactive || state.startPending || state.starting {
				continue
			}
			if !state.config.isComposeService() {
				if state.config.Key == selectedKey {
					state.lastLogTail = readLogTail(state.config.LogFile, logTailLines)
				}
				resetRestartBackoffAfterHealthy(state, now)
			}
			if state.running && !state.restarting && !m.shuttingDown && !state.config.isComposeService() && state.config.portPlan != nil && state.config.portPlan.changed(state.config) && m.dependenciesReady(state.config) == nil {
				state.restarting = true
				commands = append(commands, restartServiceCmd(m.runtimeCtx, m.operations, state.config.Key, state.config, state.process, state.generation+1, m.maxLogBytes, m.exitCh))
				continue
			}
			if state.config.AutoRestart && !state.running && !state.restarting && !m.shuttingDown {
				if !state.nextRestartAt.IsZero() && now.Before(state.nextRestartAt) {
					continue
				}
				if m.dependenciesReady(state.config) != nil {
					continue
				}
				state.restarting = true
				commands = append(commands, restartServiceCmd(m.runtimeCtx, m.operations, state.config.Key, state.config, state.process, state.generation+1, m.maxLogBytes, m.exitCh))
			}
		}
		if !m.healthBusy && !m.shuttingDown {
			m.healthBusy = true
			commands = append(commands, healthCheckCmd(m.runtimeCtx, m.operations, m.services))
		}
		if !m.shuttingDown {
			m.anyExited = m.currentlyDegraded()
		}
		return m, tea.Batch(commands...)
	case healthCheckMsg:
		m.healthBusy = false
		if m.shuttingDown {
			return m, nil
		}
		var commands []tea.Cmd
		for _, result := range msg.results {
			state := m.services[result.key]
			if state == nil || state.inactive || state.startPending || state.starting || state.restarting || state.generation != result.generation {
				continue
			}
			if state.config.isComposeService() {
				state.lastLogTail = result.summary
				if result.err != nil {
					state.running = false
					state.exitErr = result.err
					state.stoppedAt = time.Now()
					if state.lastLogTail == "" {
						state.lastLogTail = result.err.Error()
					}
				} else {
					state.running = result.running
					state.exitErr = nil
					state.stoppedAt = time.Time{}
				}
				continue
			}
			if result.err == nil {
				state.liveFailures = 0
				if state.running {
					state.exitErr = nil
				}
				continue
			}
			state.liveFailures++
			if state.liveFailures < 3 || state.pid <= 0 {
				continue
			}
			state.exitErr = fmt.Errorf("liveness failed: %w", result.err)
			state.restarting = true
			commands = append(commands, stopServiceCmd(m.operations, state.config.Key, state.process, state.generation))
		}
		m.anyExited = m.currentlyDegraded()
		return m, tea.Batch(commands...)
	case restartResultMsg:
		if m.shuttingDown {
			// The tracker owns discarded results until their processes are stopped.
			return m, nil
		}
		m.applyRestartResult(msg)
		m.anyExited = m.currentlyDegraded()
		return m, nil
	case stopResultMsg:
		state := m.services[msg.key]
		if state != nil && state.pid == msg.pid && state.generation == msg.generation {
			state.restarting = false
			if msg.err != nil {
				state.exitErr = errors.Join(state.exitErr, msg.err)
				state.liveFailures = 0
			} else {
				state.running = false
				state.process = nil
				state.pid = 0
				state.stoppedAt = time.Now()
				state.restartAttempt++
				state.nextRestartAt = time.Now().Add(backoffDelay(state.restartAttempt))
			}
		}
		if !m.shuttingDown {
			m.anyExited = m.currentlyDegraded()
		}
		return m, nil
	case processExitMsg:
		state, ok := m.services[msg.key]
		if ok {
			if msg.generation < state.generation || (msg.generation == state.generation && state.restarting) {
				return m, waitForExitCmd(m.exitCh)
			}
			if msg.generation > state.generation {
				if m.earlyExits == nil {
					m.earlyExits = make(map[serviceGeneration]error)
				}
				m.earlyExits[serviceGeneration{msg.key, msg.generation}] = msg.err
				return m, waitForExitCmd(m.exitCh)
			}
			if state.pid != msg.pid {
				return m, waitForExitCmd(m.exitCh)
			}
			state.running = false
			state.restarting = false
			state.retireStoppedProcess()
			state.exitErr = msg.err
			state.stoppedAt = time.Now()
			state.lastLogTail = readLogTail(state.config.LogFile, logTailLines)
			if state.config.AutoRestart && !m.shuttingDown {
				state.restartAttempt++
				state.nextRestartAt = time.Now().Add(backoffDelay(state.restartAttempt))
				m.anyExited = m.currentlyDegraded()
				return m, waitForExitCmd(m.exitCh)
			}
		}
		if !m.shuttingDown {
			m.anyExited = m.currentlyDegraded()
		}
		return m, waitForExitCmd(m.exitCh)
	}

	return m, nil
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
