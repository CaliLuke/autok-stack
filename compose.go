package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type composeServiceStatus struct {
	Service  string `json:"Service"`
	Name     string `json:"Name"`
	State    string `json:"State"`
	Status   string `json:"Status"`
	Health   string `json:"Health"`
	ExitCode int    `json:"ExitCode"`
}

var composeProjectLocks sync.Map

const (
	// composeMutationTimeout bounds up/restart, which can include image pulls
	// on a fresh machine; cancellation still stops them at once.
	composeMutationTimeout = 10 * time.Minute
	// composeReadyTimeout is the default readiness budget for compose services.
	// It covers a 10s healthcheck interval; a container whose healthcheck is
	// slower is accepted at the deadline once it runs and is not unhealthy.
	composeReadyTimeout  = 30 * time.Second
	composeStatusTimeout = 5 * time.Second
)

type composeProjectLock struct {
	permit chan struct{}
}

func newComposeProjectLock() *composeProjectLock {
	lock := &composeProjectLock{permit: make(chan struct{}, 1)}
	lock.permit <- struct{}{}
	return lock
}

// startComposeServiceContext brings the containers up without waiting for
// their health; each service waits for its own containers in
// finishBootService, so one slow healthcheck never delays a sibling.
func startComposeServiceContext(ctx context.Context, cfg serviceConfig) (*serviceState, error) {
	unlock, err := lockComposeProjectContext(ctx, cfg)
	if err != nil {
		return nil, err
	}
	err = startComposeServicesLocked(ctx, cfg)
	unlock()
	if err != nil {
		return nil, err
	}

	return &serviceState{
		config:      cfg,
		running:     true,
		startedAt:   time.Now(),
		lastLogTail: "Compose services are running.",
	}, nil
}

func (cfg serviceConfig) isComposeService() bool {
	return len(cfg.ComposeServices) > 0
}

func (cfg serviceConfig) composeBaseArgs() []string {
	return []string{"-f", cfg.ComposeFile}
}

func (cfg serviceConfig) composeCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	command := cfg.ComposeCommand
	if len(command) == 0 {
		command = []string{"podman", "compose"}
	}
	cmd := exec.CommandContext(ctx, command[0], append(command[1:], args...)...)
	cmd.Dir = cfg.WorkDir
	configureHelperProcess(cmd)
	return cmd
}

func composeProjectKey(cfg serviceConfig) string {
	return strings.Join(cfg.ComposeCommand, "\x00") + "\x00" + cfg.WorkDir + "\x00" + cfg.ComposeFile
}

func lockComposeProjectContext(ctx context.Context, cfg serviceConfig) (func(), error) {
	value, _ := composeProjectLocks.LoadOrStore(composeProjectKey(cfg), newComposeProjectLock())
	lock := value.(*composeProjectLock)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-lock.permit:
		return func() { lock.permit <- struct{}{} }, nil
	}
}

// startComposeServicesLocked runs `up -d` unless the containers already run.
// The caller holds the project lock; readiness is awaited separately.
func startComposeServicesLocked(ctx context.Context, cfg serviceConfig) error {
	statuses, err := readComposeStatusesContext(ctx, cfg)
	if err != nil {
		return err
	}
	if composeServicesRunning(cfg, statuses) {
		return nil
	}
	args := append(cfg.composeBaseArgs(), append([]string{"up", "-d"}, cfg.ComposeServices...)...)
	commandCtx, cancel := context.WithTimeout(ctx, composeMutationTimeout)
	defer cancel()
	if output, err := cfg.composeCommandContext(commandCtx, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("start compose services: %w%s", err, formatCommandOutput(output))
	}
	return nil
}

func restartComposeServicesContext(ctx context.Context, cfg serviceConfig) error {
	unlock, err := lockComposeProjectContext(ctx, cfg)
	if err != nil {
		return err
	}
	args := append(cfg.composeBaseArgs(), append([]string{"restart"}, cfg.ComposeServices...)...)
	commandCtx, cancel := context.WithTimeout(ctx, composeMutationTimeout)
	output, err := cfg.composeCommandContext(commandCtx, args...).CombinedOutput()
	cancel()
	if err == nil {
		err = startComposeServicesLocked(ctx, cfg)
	} else {
		err = fmt.Errorf("restart compose services: %w%s", err, formatCommandOutput(output))
	}
	unlock()
	return err
}

func readComposeStatusesContext(ctx context.Context, cfg serviceConfig) ([]composeServiceStatus, error) {
	commandCtx, cancel := context.WithTimeout(ctx, composeStatusTimeout)
	defer cancel()
	args := append(cfg.composeBaseArgs(), append([]string{"ps", "--format", "json"}, cfg.ComposeServices...)...)
	cmd := cfg.composeCommandContext(commandCtx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read compose status: %w%s", err, formatCommandOutput(stderr.Bytes()))
	}

	// Newer Docker Compose emits a JSON array; older versions emit one
	// JSON object per line (NDJSON). Detect by the first non-whitespace byte.
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var statuses []composeServiceStatus
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &statuses); err != nil {
			return nil, fmt.Errorf("parse compose status (array): %w", err)
		}
		return statuses, nil
	}

	for _, line := range strings.Split(string(trimmed), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var status composeServiceStatus
		if err := json.Unmarshal([]byte(line), &status); err != nil {
			return nil, fmt.Errorf("parse compose status: %w", err)
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

// composeServicesRunning reports whether every container is up and not
// failing its healthcheck. A container still in its start period counts as
// running, so steady-state checks do not flap during a container restart.
func composeServicesRunning(cfg serviceConfig, statuses []composeServiceStatus) bool {
	return composeServicesAll(cfg, statuses, func(status composeServiceStatus) bool {
		return !strings.EqualFold(status.Health, "unhealthy")
	})
}

// composeServicesReady reports whether every container is up and, when it
// declares a healthcheck, healthy.
func composeServicesReady(cfg serviceConfig, statuses []composeServiceStatus) bool {
	return composeServicesAll(cfg, statuses, func(status composeServiceStatus) bool {
		return status.Health == "" || strings.EqualFold(status.Health, "healthy")
	})
}

// composeServicesFailed reports whether any container has stopped or failed
// its healthcheck, so waiting longer cannot make it ready.
func composeServicesFailed(cfg serviceConfig, statuses []composeServiceStatus) bool {
	byService := make(map[string]composeServiceStatus, len(statuses))
	for _, status := range statuses {
		byService[status.Service] = status
	}
	for _, service := range cfg.ComposeServices {
		status, ok := byService[service]
		if !ok {
			continue
		}
		if strings.EqualFold(status.Health, "unhealthy") || strings.EqualFold(status.State, "exited") || strings.EqualFold(status.State, "dead") {
			return true
		}
	}
	return false
}

func composeServicesAll(cfg serviceConfig, statuses []composeServiceStatus, healthy func(composeServiceStatus) bool) bool {
	byService := make(map[string]composeServiceStatus, len(statuses))
	for _, status := range statuses {
		byService[status.Service] = status
	}
	for _, service := range cfg.ComposeServices {
		status, ok := byService[service]
		if !ok || !strings.EqualFold(status.State, "running") || !healthy(status) {
			return false
		}
	}
	return true
}

func composeStatusSummary(cfg serviceConfig, statuses []composeServiceStatus) string {
	if len(statuses) == 0 {
		return "No compose containers found for this service."
	}

	byService := make(map[string]composeServiceStatus, len(statuses))
	for _, status := range statuses {
		byService[status.Service] = status
	}

	lines := make([]string, 0, len(cfg.ComposeServices))
	for _, service := range cfg.ComposeServices {
		status, ok := byService[service]
		if !ok {
			lines = append(lines, fmt.Sprintf("%-10s missing", service))
			continue
		}
		summary := fmt.Sprintf("%-10s %-7s %s", service, status.State, status.Status)
		if status.Health != "" {
			summary += " health=" + status.Health
		}
		lines = append(lines, summary)
	}

	return strings.Join(lines, "\n")
}

func formatCommandOutput(output []byte) string {
	text := strings.TrimSpace(string(output))
	if text == "" {
		return ""
	}
	return ": " + text
}
