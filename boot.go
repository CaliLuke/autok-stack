package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type serviceBootNode struct {
	done  chan struct{}
	state *serviceState
	err   error
}

type serviceBootResultMsg struct {
	key   string
	state *serviceState
	err   error
}

// beginBootServices starts dependency-ready services in the background and
// returns immediately so the dashboard can render boot progress.
func beginBootServices(ctx context.Context, tracker *operationTracker, configs []serviceConfig, exitCh chan<- processExitMsg, maxLogBytes int64) (map[string]*serviceState, []string, <-chan serviceBootResultMsg, <-chan struct{}) {
	configs = dependencyOrderedConfigs(configs)
	wanted := startupServices(configs)
	plan := newPortPlan(configs)
	for i := range configs {
		configs[i].portPlan = plan
	}
	nodes := make(map[string]*serviceBootNode, len(configs))
	services := make(map[string]*serviceState, len(configs))
	order := make([]string, 0, len(configs))
	for _, cfg := range configs {
		nodes[cfg.Key] = &serviceBootNode{done: make(chan struct{})}
		services[cfg.Key] = &serviceState{config: cfg, starting: wanted[cfg.Key], inactive: !wanted[cfg.Key]}
		order = append(order, cfg.Key)
	}

	type bootGroup struct {
		configs []serviceConfig
	}
	groups := make(map[string]*bootGroup)
	for _, cfg := range configs {
		if !wanted[cfg.Key] {
			continue
		}
		key := "process\x00" + cfg.Key
		if cfg.isComposeService() {
			key = "compose\x00" + composeProjectKey(cfg) + "\x00" + strings.Join(cfg.DependsOn, "\x00")
		}
		group := groups[key]
		if group == nil {
			group = &bootGroup{}
			groups[key] = group
		}
		group.configs = append(group.configs, cfg)
	}

	results := make(chan serviceBootResultMsg, len(configs))
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(len(configs))
	finish := func(cfg serviceConfig, state *serviceState, err error) {
		state.starting = false
		state.generation = 1
		tracker.track(state)
		node := nodes[cfg.Key]
		node.state = state
		node.err = err
		close(node.done)
		results <- serviceBootResultMsg{key: cfg.Key, state: state, err: err}
		wg.Done()
	}
	waitDependencies := func(cfg serviceConfig) error {
		for _, dependency := range cfg.DependsOn {
			dependencyNode := nodes[dependency]
			select {
			case <-dependencyNode.done:
			case <-ctx.Done():
				return ctx.Err()
			}
			if dependencyNode.err != nil {
				return fmt.Errorf("dependency %s failed: %w", dependency, dependencyNode.err)
			}
		}
		return nil
	}
	// Inactive rows still emit a result so boot completion includes the catalog.
	for _, cfg := range configs {
		if !wanted[cfg.Key] {
			finish(cfg, &serviceState{config: cfg, inactive: true}, nil)
		}
	}

	for _, group := range groups {
		group := group
		go func() {
			first := group.configs[0]
			if err := waitDependencies(first); err != nil {
				for _, cfg := range group.configs {
					finish(cfg, failedServiceState(cfg, err), err)
				}
				return
			}

			if first.isComposeService() && len(group.configs) > 1 {
				aggregate := first
				aggregate.ComposeServices = nil
				seen := make(map[string]struct{})
				for _, cfg := range group.configs {
					for _, service := range cfg.ComposeServices {
						if _, ok := seen[service]; !ok {
							seen[service] = struct{}{}
							aggregate.ComposeServices = append(aggregate.ComposeServices, service)
						}
					}
				}
				if _, err := startComposeServiceContext(ctx, aggregate); err != nil {
					err = fmt.Errorf("start: %w", err)
					for _, cfg := range group.configs {
						finish(cfg, failedServiceState(cfg, err), err)
					}
					return
				}
				var members sync.WaitGroup
				members.Add(len(group.configs))
				for _, cfg := range group.configs {
					cfg := cfg
					go func() {
						defer members.Done()
						state := &serviceState{config: cfg, running: true, startedAt: time.Now(), lastLogTail: "Compose services are running."}
						state, err := finishBootService(ctx, cfg, state)
						finish(cfg, state, err)
					}()
				}
				members.Wait()
				return
			}

			state, err := bootService(ctx, first, exitCh, maxLogBytes)
			finish(first, state, err)
		}()
	}
	go func() {
		wg.Wait()
		close(results)
		close(done)
	}()
	return services, order, results, done
}

func dependencyOrderedConfigs(configs []serviceConfig) []serviceConfig {
	byKey := make(map[string]serviceConfig, len(configs))
	for _, cfg := range configs {
		byKey[cfg.Key] = cfg
	}
	ordered := make([]serviceConfig, 0, len(configs))
	visited := make(map[string]bool, len(configs))
	var visit func(string)
	visit = func(key string) {
		if visited[key] {
			return
		}
		visited[key] = true
		cfg := byKey[key]
		for _, dependency := range cfg.DependsOn {
			visit(dependency)
		}
		ordered = append(ordered, cfg)
	}
	for _, cfg := range configs {
		visit(cfg.Key)
	}
	return ordered
}

// bootServices is the synchronous test/compatibility wrapper around the
// production streaming boot path.
func bootServices(ctx context.Context, configs []serviceConfig, exitCh chan<- processExitMsg, maxLogBytes int64) (map[string]*serviceState, []string, bool) {
	services, order, results, done := beginBootServices(ctx, nil, configs, exitCh, maxLogBytes)
	failed := false
	for result := range results {
		services[result.key] = result.state
		failed = failed || result.err != nil
	}
	<-done
	return services, order, failed
}

func bootService(ctx context.Context, cfg serviceConfig, exitCh chan<- processExitMsg, maxLogBytes int64) (*serviceState, error) {
	if err := ctx.Err(); err != nil {
		return failedServiceState(cfg, err), err
	}
	state, err := startServiceContext(ctx, cfg, exitCh, 1, maxLogBytes)
	if err != nil {
		return failedServiceState(cfg, fmt.Errorf("start: %w", err)), fmt.Errorf("start: %w", err)
	}

	return finishBootService(ctx, cfg, state)
}

func finishBootService(ctx context.Context, cfg serviceConfig, state *serviceState) (*serviceState, error) {
	cfg = state.config
	if !cfg.isComposeService() {
		state.lastLogTail = readLogTail(cfg.LogFile, logTailLines)
	}
	if err := waitForServiceReadiness(ctx, cfg); err != nil {
		bootErr := fmt.Errorf("readiness: %w", err)
		if !cfg.isComposeService() {
			if stopErr := state.process.stop(); stopErr != nil {
				bootErr = errors.Join(bootErr, stopErr)
				state.running = false
				state.exitErr = bootErr
				state.stoppedAt = time.Now()
				state.lastLogTail = readLogTail(cfg.LogFile, logTailLines)
				return state, bootErr
			}
		}
		failed := failedServiceState(cfg, bootErr)
		failed.lastLogTail = readLogTail(cfg.LogFile, logTailLines)
		if failed.lastLogTail == "" {
			failed.lastLogTail = bootErr.Error()
		}
		return failed, bootErr
	}
	return state, nil
}

func failedServiceState(cfg serviceConfig, err error) *serviceState {
	return &serviceState{
		config:      cfg,
		exitErr:     err,
		stoppedAt:   time.Now(),
		lastLogTail: err.Error(),
	}
}
