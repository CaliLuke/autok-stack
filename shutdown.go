package main

import (
	"errors"
	"fmt"
	"slices"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type shutdownMsg struct{}

type shutdownReadyMsg struct{}

type shutdownProgressMsg struct {
	key   string
	phase string
	err   error
	done  bool
}

type shutdownQuitMsg struct{}

func finishShutdown(events <-chan shutdownProgressMsg) error {
	var shutdownErr error
	for progress := range events {
		if progress.done {
			shutdownErr = progress.err
		}
	}
	return shutdownErr
}

// Each row emits at most two events plus a final completion message.
// Buffer them so a second quit cannot strand cleanup on a UI send.
func beginShutdownServices(services map[string]*serviceState, order []string, pending map[*serviceProcess]serviceConfig) <-chan shutdownProgressMsg {
	services, order, handles := shutdownSnapshot(services, order, pending)
	progress := make(chan shutdownProgressMsg, 2*len(order)+1)
	go func() {
		defer close(progress)
		for _, key := range order {
			state := services[key]
			if state == nil || state.inactive {
				continue
			}
			if state.config.isComposeService() {
				if !state.running {
					continue
				}
				progress <- shutdownProgressMsg{key: key, phase: "kept"}
			} else if state.process == nil {
				progress <- shutdownProgressMsg{key: key, phase: "stopped"}
			}
		}

		var errs []error

		for _, layer := range shutdownServiceLayers(services, order) {
			for _, key := range layer {
				progress <- shutdownProgressMsg{key: key, phase: "stopping"}
			}
			type result struct {
				key string
				err error
			}
			results := make(chan result, len(layer))
			for _, key := range layer {
				state := services[key]
				go func(key string, state *serviceState) {
					var err error
					for _, process := range handles[key] {
						err = errors.Join(err, process.stop())
					}
					if err != nil {
						err = fmt.Errorf("%s: %w", state.config.Name, err)
					}
					results <- result{key: key, err: err}
				}(key, state)
			}
			for range layer {
				result := <-results
				if result.err != nil {
					errs = append(errs, result.err)
				}
				progress <- shutdownProgressMsg{key: result.key, phase: "stopped", err: result.err}
			}
		}
		progress <- shutdownProgressMsg{done: true, err: errors.Join(errs...)}
	}()
	return progress
}

// A replacement may still be waiting in Bubble Tea's queue. Stop every
// generation in the same dependency layer as its visible service, so a
// pending provider never stops ahead of a visible consumer.
func shutdownSnapshot(services map[string]*serviceState, order []string, pending map[*serviceProcess]serviceConfig) (map[string]*serviceState, []string, map[string][]*serviceProcess) {
	rows := make(map[string]*serviceState, len(services))
	handles := make(map[string][]*serviceProcess)
	keys := slices.Clone(order)
	for key, state := range services {
		if state == nil {
			continue
		}
		row := *state
		rows[key] = &row
		if state.process != nil {
			handles[key] = append(handles[key], state.process)
		}
	}
	for process, cfg := range pending {
		row := rows[cfg.Key]
		if row == nil {
			row = &serviceState{config: cfg}
			rows[cfg.Key] = row
			keys = append(keys, cfg.Key)
		}
		if row.process != process {
			handles[cfg.Key] = append(handles[cfg.Key], process)
			row.process = process
		}
		row.inactive = false
	}
	return rows, keys, handles
}

func prepareShutdownCmd(bootDone <-chan struct{}, operations *operationTracker) tea.Cmd {
	return func() tea.Msg {
		if bootDone != nil {
			<-bootDone
		}
		operations.drain()
		return shutdownReadyMsg{}
	}
}

func waitForShutdownProgressCmd(ch <-chan shutdownProgressMsg) tea.Cmd {
	return func() tea.Msg {
		progress, ok := <-ch
		if !ok {
			return shutdownProgressMsg{done: true, err: errors.New("shutdown progress channel closed before completion")}
		}
		return progress
	}
}

func shutdownQuitCmd(delay time.Duration) tea.Cmd {
	return tea.Tick(delay, func(time.Time) tea.Msg { return shutdownQuitMsg{} })
}

func shutdownServiceLayers(services map[string]*serviceState, order []string) [][]string {
	pending := make(map[string]*serviceState)
	for _, key := range order {
		state := services[key]
		if state == nil || state.config.isComposeService() || state.process == nil {
			continue
		}
		pending[key] = state
	}
	var layers [][]string
	for len(pending) > 0 {
		dependents := make(map[string]bool)
		for _, state := range pending {
			for _, dependency := range state.config.DependsOn {
				if _, ok := pending[dependency]; ok {
					dependents[dependency] = true
				}
			}
		}
		layer := make([]string, 0)
		for i := len(order) - 1; i >= 0; i-- {
			key := order[i]
			if _, ok := pending[key]; ok && !dependents[key] {
				layer = append(layer, key)
			}
		}
		if len(layer) == 0 {
			break
		}
		for _, key := range layer {
			delete(pending, key)
		}
		layers = append(layers, layer)
	}
	return layers
}

func (m *model) requestShutdown(interrupted bool) tea.Cmd {
	if m.shuttingDown {
		// A second quit request is the escape hatch if terminal teardown itself is
		// more important than watching the remaining cleanup. main retains an
		// idempotent shutdown fallback after Bubble Tea returns.
		return tea.Quit
	}
	m.showingInfo, m.selectingText, m.selectionView, m.linkError = false, false, "", ""
	m.shuttingDown = true
	m.interrupted = interrupted
	m.shutdownPhase = "draining in-flight work"
	if m.cancel != nil {
		m.cancel()
	}
	return prepareShutdownCmd(m.bootDone, m.operations)
}

func (m *model) beginVisibleShutdown() tea.Cmd {
	if m.shutdownStart {
		return nil
	}
	m.shutdownStart = true
	m.shutdownPhase = "stopping services"
	m.shutdownCh = beginShutdownServices(m.services, m.order, m.operations.snapshot())
	return waitForShutdownProgressCmd(m.shutdownCh)
}

func (m *model) applyShutdownProgress(msg shutdownProgressMsg) {
	state := m.services[msg.key]
	if state == nil {
		return
	}
	state.startPending = false
	switch msg.phase {
	case "kept":
		state.starting = false
		state.restarting = false
		state.stopping = false
		state.keptRunning = true
	case "stopping":
		state.starting = false
		state.restarting = false
		state.stopping = true
		state.keptRunning = false
	case "stopped":
		state.starting = false
		state.restarting = false
		state.stopping = false
		state.shutdownErr = msg.err
		if msg.err == nil {
			state.running = false
			state.pid = 0
			state.process = nil
			state.shutdownDone = true
			state.stoppedAt = time.Now()
		}
	}
}

func (m *model) handleShutdownProgress(msg shutdownProgressMsg) tea.Cmd {
	if msg.done {
		m.shutdownErr = msg.err
		if m.shutdownErr != nil {
			m.shutdownPhase = "shutdown errors"
			return shutdownQuitCmd(900 * time.Millisecond)
		}
		m.shutdownPhase = "shutdown complete"
		return shutdownQuitCmd(400 * time.Millisecond)
	}
	m.applyShutdownProgress(msg)
	return waitForShutdownProgressCmd(m.shutdownCh)
}
