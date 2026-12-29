package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type serviceBootNode struct {
	done chan struct{}
	err  error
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
	// Providers precede consumers, so one reverse pass marks all dependencies.
	wanted := make(map[string]bool, len(configs))
	for i := len(configs) - 1; i >= 0; i-- {
		cfg := configs[i]
		if cfg.ManualStart && !wanted[cfg.Key] {
			continue
		}
		wanted[cfg.Key] = true
		for _, dep := range cfg.DependsOn {
			wanted[dep] = true
		}
	}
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

	groups := make(map[string][]serviceConfig)
	for _, cfg := range configs {
		if !wanted[cfg.Key] {
			continue
		}
		key := "process\x00" + cfg.Key
		if cfg.isComposeService() {
			key = "compose\x00" + composeProjectKey(cfg) + "\x00" + strings.Join(cfg.DependsOn, "\x00")
		}
		groups[key] = append(groups[key], cfg)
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
		go func() {
			first := group[0]
			err := waitDependencies(first)
			if err == nil && len(group) == 1 {
				state, err := bootService(ctx, first, exitCh, maxLogBytes)
				finish(first, state, err)
				return
			}
			// Only Compose services with identical prerequisites share a start.
			var started *serviceState
			if err == nil {
				started, err = startComposeServiceContext(ctx, composeGroupConfig(group))
				if err != nil {
					err = fmt.Errorf("start: %w", err)
				}
			}
			for _, cfg := range group {
				if err != nil {
					finish(cfg, failedServiceState(cfg, err), err)
					continue
				}
				go func() {
					member := *started
					member.config = cfg
					state, err := finishBootService(ctx, &member)
					finish(cfg, state, err)
				}()
			}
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

func bootService(ctx context.Context, cfg serviceConfig, exitCh chan<- processExitMsg, maxLogBytes int64) (*serviceState, error) {
	if err := ctx.Err(); err != nil {
		return failedServiceState(cfg, err), err
	}
	state, err := startServiceContext(ctx, cfg, exitCh, 1, maxLogBytes)
	if err != nil {
		err = fmt.Errorf("start: %w", err)
		return failedServiceState(cfg, err), err
	}

	return finishBootService(ctx, state)
}

func composeGroupConfig(group []serviceConfig) serviceConfig {
	cfg := group[0]
	cfg.ComposeServices = nil
	seen := make(map[string]bool)
	for _, member := range group {
		for _, name := range member.ComposeServices {
			if !seen[name] {
				seen[name] = true
				cfg.ComposeServices = append(cfg.ComposeServices, name)
			}
		}
	}
	return cfg
}

func finishBootService(ctx context.Context, state *serviceState) (*serviceState, error) {
	cfg := state.config
	err := waitUntilReady(ctx, state)
	if err != nil {
		err = errors.Join(fmt.Errorf("readiness: %w", err), state.process.stop())
		state.running = false
		state.startFailed = true
		state.exitErr = err
		state.stoppedAt = time.Now()
		state.retireStoppedProcess()
		state.lastLogTail = err.Error()
	}
	if !cfg.isComposeService() {
		if tail := readLogTail(cfg.LogFile, logTailLines); tail != "" {
			state.lastLogTail = tail
		}
	}
	return state, err
}

// Stop probing a dead child immediately. A late HTTP response from another
// listener cannot turn that generation into a ready dependency.
func waitUntilReady(ctx context.Context, state *serviceState) error {
	cfg := state.config
	if state.process == nil || (cfg.ReadyURL == "" && len(cfg.Ports) == 0) {
		return waitForServiceReadiness(ctx, cfg)
	}
	probe, cancel := context.WithCancel(ctx)
	defer cancel()
	exited := state.process.died
	go func() {
		select {
		case <-exited:
			cancel()
		case <-probe.Done():
		}
	}()
	err := waitForServiceReadiness(probe, cfg)
	select {
	case <-exited:
		return errors.New("process exited before becoming ready")
	default:
		return err
	}
}

func failedServiceState(cfg serviceConfig, err error) *serviceState {
	return &serviceState{
		config:      cfg,
		startFailed: true,
		exitErr:     err,
		stoppedAt:   time.Now(),
		lastLogTail: err.Error(),
	}
}

func (m *model) applyBootResult(msg serviceBootResultMsg) tea.Cmd {
	state := m.services[msg.key]
	if state != nil && state.starting && !msg.state.inactive {
		*state = *msg.state
		m.operations.release(state.process)
		m.applyEarlyExit(state, "startup")
	}
	if m.bootRemaining > 0 {
		m.bootRemaining--
	}
	if m.bootRemaining > 0 {
		return waitForBootResultCmd(m.bootResults)
	}
	if m.shuttingDown && m.shutdownReady {
		return m.beginVisibleShutdown()
	}
	return nil
}
