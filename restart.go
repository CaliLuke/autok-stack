package main

import (
	"errors"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// Start and restart share generation ownership, readiness and rollback.
// Only an explicit Compose restart must cycle already running containers.
func (m model) replaceService(state *serviceState, restart bool) tea.Cmd {
	cfg, previous, generation := state.config, state.process, state.generation+1
	return m.operations.command(func() tea.Msg {
		result := restartResultMsg{key: cfg.Key, generation: generation}
		if err := previous.stop(); err != nil {
			result.oldStopped = previous.stopped.Load()
			result.err = err
			return result
		}
		result.oldStopped = true
		ctx := m.runtimeCtx
		if err := ctx.Err(); err != nil {
			result.err = err
			return result
		}
		var next *serviceState
		var err error
		if restart && cfg.isComposeService() {
			err = restartComposeServicesContext(ctx, cfg)
			next = &serviceState{config: cfg, running: true, startedAt: time.Now(), lastLogTail: "Compose services are running."}
		} else {
			next, err = startServiceContext(ctx, cfg, m.exitCh, generation, m.maxLogBytes)
		}
		if err != nil {
			result.err = fmt.Errorf("start: %w", err)
			return result
		}
		next.generation = generation
		next, result.err = finishBootService(ctx, next)
		if result.err == nil || next.process != nil || cfg.isComposeService() {
			m.operations.track(next)
			result.next = next
		}
		return result
	})
}

func stopServiceCmd(tracker *operationTracker, key string, process *serviceProcess, generation uint64) tea.Cmd {
	return tracker.command(func() tea.Msg {
		return stopResultMsg{key: key, pid: process.pid, generation: generation, err: process.stop()}
	})
}

func (m *model) applyRestartResult(msg restartResultMsg) {
	state := m.services[msg.key]
	if state == nil {
		return
	}
	if msg.generation <= state.generation {
		return
	}
	preservedAttempt := state.restartAttempt
	state.restarting = false
	state.starting = false

	if msg.next != nil {
		m.operations.release(msg.next.process)
		*state = *msg.next
		state.restartAttempt = preservedAttempt
		m.applyEarlyExit(state, "restart")
		if msg.err == nil {
			msg.err = state.exitErr
		}
	} else {
		delete(m.earlyExits, serviceGeneration{msg.key, msg.generation})
		if msg.oldStopped {
			state.generation = msg.generation
		}
	}
	if msg.next == nil && msg.oldStopped {
		state.process = nil
		state.pid = 0
		state.running = false
		state.stoppedAt = time.Now()
	}

	if msg.err != nil {
		state.exitErr = msg.err
		state.startFailed = msg.oldStopped
		if state.config.isComposeService() {
			state.lastLogTail = msg.err.Error()
		}
		if msg.next != nil {
			state.running = false
		}
		state.scheduleRestart()
		return
	}

	state.running = true
	state.exitErr = nil
	state.startFailed = false
	state.stoppedAt = time.Time{}
	// Preserve crash history until the healthy-window check resets it.
	state.nextRestartAt = time.Time{}
	state.liveFailures = 0
}

func (m *model) applyStopResult(msg stopResultMsg) tea.Cmd {
	state := m.services[msg.key]
	if state != nil && state.pid == msg.pid && state.generation == msg.generation {
		state.restarting = false
		if msg.err != nil {
			state.exitErr = errors.Join(state.exitErr, msg.err)
			state.liveFailures = 0
			if state.process != nil && !state.process.stopped.Load() {
				return nil
			}
		}
		state.running = false
		state.process = nil
		state.pid = 0
		state.stoppedAt = time.Now()
		state.scheduleRestart()
	}
	return nil
}

func (m *model) restart(state *serviceState) tea.Cmd {
	state.restarting = true
	return m.replaceService(state, true)
}

func (m *model) applyProcessExit(msg processExitMsg) {
	state := m.services[msg.key]
	if state == nil || msg.generation < state.generation {
		return
	}
	if msg.generation > state.generation {
		if m.earlyExits == nil {
			m.earlyExits = make(map[serviceGeneration]error)
		}
		m.earlyExits[serviceGeneration{msg.key, msg.generation}] = msg.err
		return
	}
	if state.restarting || state.pid != msg.pid {
		return
	}
	state.running = false
	state.retireStoppedProcess()
	state.exitErr = msg.err
	state.stoppedAt = time.Now()
	state.lastLogTail = readLogTail(state.config.LogFile, logTailLines)
	if !m.shuttingDown {
		state.scheduleRestart()
	}
}

func (state *serviceState) scheduleRestart() {
	if state.config.AutoRestart {
		state.restartAttempt++
		state.nextRestartAt = time.Now().Add(backoffDelay(state.restartAttempt))
	}
}

// An exit and its corresponding start result travel through independent
// channels. Reconcile them only after the model owns the new generation.
func (m *model) applyEarlyExit(state *serviceState, phase string) {
	id := serviceGeneration{state.config.Key, state.generation}
	err, exited := m.earlyExits[id]
	delete(m.earlyExits, id)
	if !exited || state.exitErr != nil {
		return
	}
	if err == nil {
		err = fmt.Errorf("process exited during %s", phase)
	}
	state.running = false
	state.exitErr = err
	state.retireStoppedProcess()
	state.stoppedAt = time.Now()
}
