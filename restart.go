package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func restartServiceCmd(ctx context.Context, tracker *operationTracker, key string, cfg serviceConfig, previous *serviceProcess, generation uint64, maxLogBytes int64, exitCh chan<- processExitMsg) tea.Cmd {
	return tracker.command(func() tea.Msg {
		result := restartResultMsg{key: key, generation: generation, oldStopped: previous == nil}
		if cfg.isComposeService() {
			if err := restartComposeServicesContext(ctx, cfg); err != nil {
				result.err = err
				return result
			}
			next := &serviceState{
				config:      cfg,
				running:     true,
				startedAt:   time.Now(),
				lastLogTail: "Compose services are running.",
				generation:  generation,
			}
			if err := waitForServiceReadiness(ctx, cfg); err != nil {
				next.running = false
				next.exitErr = fmt.Errorf("readiness: %w", err)
				next.stoppedAt = time.Now()
				result.next = next
				result.err = next.exitErr
				return result
			}
			result.next = next
			return result
		}

		if previous != nil {
			if err := previous.stop(); err != nil {
				result.err = err
				return result
			}
			result.oldStopped = true
		}
		if err := ctx.Err(); err != nil {
			result.err = err
			return result
		}

		next, err := startServiceContext(ctx, cfg, exitCh, generation, maxLogBytes)
		if err != nil {
			result.err = err
			return result
		}
		tracker.track(next)
		if err := waitForReadinessContext(ctx, next.config); err != nil {
			stopErr := next.process.stop()
			if stopErr == nil {
				tracker.release(next.process)
				result.err = err
				return result
			}
			next.running = false
			next.exitErr = errors.Join(err, stopErr)
			next.stoppedAt = time.Now()
			result.next = next
			result.err = next.exitErr
			return result
		}
		result.next = next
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
		if earlyErr, exited := m.earlyExits[serviceGeneration{msg.key, state.generation}]; exited {
			delete(m.earlyExits, serviceGeneration{msg.key, state.generation})
			state.running = false
			if earlyErr == nil {
				earlyErr = errors.New("process exited during restart")
			}
			state.exitErr = earlyErr
			state.retireStoppedProcess()
			state.stoppedAt = time.Now()
			msg.err = earlyErr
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
		if msg.next != nil {
			state.running = false
		}
		if state.config.AutoRestart {
			state.restartAttempt++
			state.nextRestartAt = time.Now().Add(backoffDelay(state.restartAttempt))
		}
		return
	}

	state.running = true
	state.exitErr = nil
	state.stoppedAt = time.Time{}
	// Preserve crash history until the healthy-window check resets it.
	state.nextRestartAt = time.Time{}
	state.liveFailures = 0
}
