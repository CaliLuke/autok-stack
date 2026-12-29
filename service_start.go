package main

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// Requests and dependency decisions stay on the model goroutine. Workers only
// receive config/process snapshots, and shared dependencies are queued once.
func (m *model) requestStart(key string) {
	state := m.services[key]
	if state == nil || state.startPending || state.starting || state.restarting || state.running {
		return
	}
	state.inactive = false
	state.startPending = true
	state.exitErr = nil
	state.nextRestartAt = time.Time{}
	for _, dependency := range state.config.DependsOn {
		m.requestStart(dependency)
	}
}

func (m *model) advanceStarts(command tea.Cmd) tea.Cmd {
	commands := []tea.Cmd{command}

	// Production order is topological, so a failure propagates through all
	// queued dependents in this pass, before any dependent process can launch.
	for _, key := range m.order {
		state := m.services[key]
		if state == nil || !state.startPending {
			continue
		}
		waiting := false
		var dependencyErr error
		for _, dependency := range state.config.DependsOn {
			dep := m.services[dependency]
			if dep != nil && (dep.startPending || dep.starting || dep.restarting) {
				waiting = true
				continue
			}
			if dep == nil || !dep.running || dep.exitErr != nil {
				dependencyErr = fmt.Errorf("dependency %s is not ready", dependency)
				if dep != nil && dep.exitErr != nil {
					dependencyErr = fmt.Errorf("dependency %s failed: %w", dependency, dep.exitErr)
				}
				break
			}
		}
		if dependencyErr != nil {
			state.startPending = false
			state.startFailed = true
			state.exitErr = dependencyErr
			state.lastLogTail = dependencyErr.Error()
			state.stoppedAt = time.Now()
			continue
		}
		if waiting {
			continue
		}
		state.startPending = false
		state.starting = true
		commands = append(commands, m.replaceService(state, false))
	}
	return tea.Batch(commands...)
}
