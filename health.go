package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type serviceHealthResult struct {
	key        string
	generation uint64
	running    bool
	summary    string
	err        error
}

type healthCheckMsg struct {
	results []serviceHealthResult
}

// Snapshot on the model goroutine. Each project shares one status read,
// while HTTP probes run independently, including within a Compose project.
func healthCheckCmd(ctx context.Context, tracker *operationTracker, services map[string]*serviceState) tea.Cmd {
	type project struct {
		members  []serviceConfig
		statuses []composeServiceStatus
		err      error
	}
	type probe struct {
		cfg        serviceConfig
		generation uint64
		project    *project
	}
	groups := make(map[string]*project)
	probes := make([]probe, 0, len(services))
	for _, state := range services {
		if state == nil || state.inactive || state.startPending || state.starting || state.restarting || state.startFailed {
			continue
		}
		cfg := state.config
		var group *project
		if cfg.isComposeService() {
			key := composeProjectKey(cfg)
			group = groups[key]
			if group == nil {
				group = &project{}
				groups[key] = group
			}
			group.members = append(group.members, cfg)
		} else if !state.running {
			continue
		}
		probes = append(probes, probe{cfg, state.generation, group})
	}
	return tracker.command(func() tea.Msg {
		var wg sync.WaitGroup
		for _, group := range groups {
			wg.Add(1)
			go func() {
				defer wg.Done()
				group.statuses, group.err = readComposeStatusesContext(ctx, composeGroupConfig(group.members))
			}()
		}
		results := make([]serviceHealthResult, len(probes))
		for i, p := range probes {
			results[i] = serviceHealthResult{key: p.cfg.Key, generation: p.generation, running: true}
			if p.cfg.LiveURL == "" {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i].err = checkServiceHealthOnce(ctx, p.cfg)
			}()
		}
		wg.Wait()
		for i, p := range probes {
			g := p.project
			if g == nil {
				continue
			}
			result := &results[i]
			result.running = g.err == nil && composeServicesRunning(p.cfg, g.statuses)
			if g.err != nil {
				result.err = g.err
				continue
			}
			result.summary = composeStatusSummary(p.cfg, g.statuses)
			if !result.running {
				result.err = errors.New("one or more compose services are not running")
			}
		}
		sort.Slice(results, func(i, j int) bool { return results[i].key < results[j].key })
		return healthCheckMsg{results: results}
	})
}

func (m *model) applyHealthChecks(msg healthCheckMsg) tea.Cmd {
	m.healthBusy = false
	if m.shuttingDown {
		return nil
	}
	var commands []tea.Cmd
	for _, result := range msg.results {
		state := m.services[result.key]
		if state == nil || state.inactive || state.startPending || state.starting || state.restarting || state.generation != result.generation {
			continue
		}
		if state.config.isComposeService() {
			state.lastLogTail = result.summary
			if result.err != nil && result.running && state.config.LiveURL != "" {
				state.liveFailures++
				if state.running && state.liveFailures < 3 {
					continue
				}
			} else {
				state.liveFailures = 0
			}
			if result.err != nil {
				if state.running {
					state.scheduleRestart()
				}
				state.running = false
				state.exitErr = result.err
				state.stoppedAt = time.Now()
				if state.lastLogTail == "" {
					state.lastLogTail = result.err.Error()
				}
			} else {
				if !state.running {
					state.startedAt = time.Now()
				}
				state.running = result.running
				state.exitErr = nil
				state.stoppedAt = time.Time{}
			}
			continue
		}
		if !state.running {
			continue
		}
		if result.err == nil {
			state.liveFailures = 0
			state.exitErr = nil
			continue
		}
		state.liveFailures++
		if state.liveFailures < 3 || state.process == nil {
			continue
		}
		state.exitErr = fmt.Errorf("liveness failed: %w", result.err)
		state.restarting = true
		commands = append(commands, stopServiceCmd(m.operations, state.config.Key, state.process, state.generation))
	}
	return tea.Batch(commands...)
}
