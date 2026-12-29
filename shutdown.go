package main

import (
	"errors"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type shutdownMsg struct{}

type shutdownReadyMsg struct {
	pendingErr error
}

type shutdownProgressMsg struct {
	key   string
	phase string
	err   error
	done  bool
}

type shutdownQuitMsg struct{}

// shutdownServices stops independent consumers concurrently, then proceeds
// toward their providers one dependency layer at a time. Compose services are
// intentionally left running across dashboard restarts.
func shutdownServices(services map[string]*serviceState, order []string) error {
	var shutdownErr error
	for progress := range beginShutdownServices(services, order, nil) {
		if progress.done {
			shutdownErr = progress.err
		}
	}
	return shutdownErr
}

// beginShutdownServices streams lifecycle events while stopping a frozen
// service snapshot. The unbuffered channel deliberately gives Bubble Tea a
// render opportunity between transitions instead of racing straight to done.
func beginShutdownServices(services map[string]*serviceState, order []string, initialErr error) <-chan shutdownProgressMsg {
	progress := make(chan shutdownProgressMsg)
	go func() {
		defer close(progress)
		active := make(map[string]bool)
		for _, layer := range shutdownServiceLayers(services, order) {
			for _, key := range layer {
				active[key] = true
			}
		}
		for _, key := range order {
			state := services[key]
			if state == nil || state.inactive {
				continue
			}
			if state.config.isComposeService() {
				progress <- shutdownProgressMsg{key: key, phase: "kept"}
			} else if !active[key] {
				progress <- shutdownProgressMsg{key: key, phase: "stopped"}
			}
		}

		var errs []error
		if initialErr != nil {
			errs = append(errs, initialErr)
		}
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
					err := state.process.stop()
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

func cloneServiceStates(services map[string]*serviceState) map[string]*serviceState {
	cloned := make(map[string]*serviceState, len(services))
	for key, state := range services {
		if state == nil {
			continue
		}
		copy := *state
		cloned[key] = &copy
	}
	return cloned
}

func prepareShutdownCmd(bootDone <-chan struct{}, operations *operationTracker) tea.Cmd {
	return func() tea.Msg {
		if bootDone != nil {
			<-bootDone
		}
		var pendingErr error
		if operations != nil {
			pendingErr = operations.waitAndStopPending()
		}
		return shutdownReadyMsg{pendingErr: pendingErr}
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

func (m model) requestShutdown(interrupted bool) (tea.Model, tea.Cmd) {
	if m.shuttingDown {
		// A second quit request is the escape hatch if terminal teardown itself is
		// more important than watching the remaining cleanup. main retains an
		// idempotent shutdown fallback after Bubble Tea returns.
		return m, tea.Quit
	}
	m.shuttingDown = true
	m.interrupted = interrupted
	m.shutdownPhase = "draining in-flight work"
	if m.cancel != nil {
		m.cancel()
	}
	return m, prepareShutdownCmd(m.bootDone, m.operations)
}

func (m *model) beginVisibleShutdown(pendingErr error) tea.Cmd {
	if m.shutdownStart {
		return nil
	}
	m.shutdownStart = true
	m.shutdownPhase = "stopping services"
	snapshot := cloneServiceStates(m.services)
	m.shutdownCh = beginShutdownServices(snapshot, append([]string(nil), m.order...), pendingErr)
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
