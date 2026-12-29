package main

import (
	"context"
	"fmt"
	"sort"
	"sync"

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

func healthCheckCmd(ctx context.Context, tracker *operationTracker, services map[string]*serviceState) tea.Cmd {
	type healthSnapshot struct {
		config     serviceConfig
		generation uint64
	}
	configs := make([]healthSnapshot, 0, len(services))
	for _, state := range services {
		if state == nil || state.inactive || state.startPending || state.starting || state.restarting {
			continue
		}
		if !state.config.isComposeService() && !state.running {
			continue
		}
		configs = append(configs, healthSnapshot{config: state.config, generation: state.generation})
	}

	return tracker.command(func() tea.Msg {
		type composeGroup struct {
			config  serviceConfig
			members []healthSnapshot
			seen    map[string]struct{}
		}
		groups := make(map[string]*composeGroup)
		plain := make([]healthSnapshot, 0, len(configs))
		for _, snapshot := range configs {
			cfg := snapshot.config
			if !cfg.isComposeService() {
				plain = append(plain, snapshot)
				continue
			}
			key := composeProjectKey(cfg)
			group := groups[key]
			if group == nil {
				group = &composeGroup{config: cfg, seen: make(map[string]struct{})}
				group.config.ComposeServices = nil
				groups[key] = group
			}
			group.members = append(group.members, snapshot)
			for _, service := range cfg.ComposeServices {
				if _, ok := group.seen[service]; !ok {
					group.seen[service] = struct{}{}
					group.config.ComposeServices = append(group.config.ComposeServices, service)
				}
			}
		}

		resultCh := make(chan serviceHealthResult, len(configs))
		var checks sync.WaitGroup
		for _, snapshot := range plain {
			checks.Add(1)
			go func() {
				defer checks.Done()
				resultCh <- serviceHealthResult{
					key:        snapshot.config.Key,
					generation: snapshot.generation,
					running:    true,
					err:        checkServiceHealthOnce(ctx, snapshot.config),
				}
			}()
		}
		for _, group := range groups {
			checks.Add(1)
			go func() {
				defer checks.Done()
				// Status reads are read-only, so they never wait behind a
				// mutation holding the project lock. Results for services that
				// are starting or restarting are discarded by Update.
				statuses, readErr := readComposeStatusesContext(ctx, group.config)
				for _, snapshot := range group.members {
					cfg := snapshot.config
					result := serviceHealthResult{
						key:        cfg.Key,
						generation: snapshot.generation,
						running:    readErr == nil && composeServicesRunning(cfg, statuses),
						summary:    composeStatusSummary(cfg, statuses),
						err:        readErr,
					}
					if result.err == nil && !result.running {
						result.err = fmt.Errorf("one or more compose services are not running")
					}
					if result.err == nil {
						result.err = checkServiceHealthOnce(ctx, cfg)
					}
					resultCh <- result
				}
			}()
		}
		checks.Wait()
		close(resultCh)
		results := make([]serviceHealthResult, 0, len(configs))
		for result := range resultCh {
			results = append(results, result)
		}
		sort.Slice(results, func(i, j int) bool { return results[i].key < results[j].key })
		return healthCheckMsg{results: results}
	})
}
