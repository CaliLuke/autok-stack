package main

import (
	"strings"
	"time"
)

type serviceConfig struct {
	Key             string
	Name            string
	DependsOn       []string
	Ports           []string
	WorkDir         string
	LogFile         string
	Command         []string
	Env             map[string]string
	portPlan        *portPlan
	ComposeFile     string
	ComposeServices []string
	ComposeCommand  []string
	// AutoRestart enables exponential-backoff restart of crashed processes.
	AutoRestart bool
	// ManualStart excludes this service from boot unless a dependency needs it.
	ManualStart bool
	// ReadinessTimeout bounds how long startup waits for the service to become ready.
	ReadinessTimeout time.Duration
	// ReadyURL is authoritative when configured; a listening port alone is not readiness.
	ReadyURL string
	LiveURL  string
	registry *processRegistry
}

type serviceState struct {
	config         serviceConfig
	process        *serviceProcess
	pid            int
	running        bool
	starting       bool
	inactive       bool
	startPending   bool
	startFailed    bool // A status poll cannot substitute for a failed startup gate.
	restarting     bool
	generation     uint64
	exitErr        error
	startedAt      time.Time
	stoppedAt      time.Time
	lastLogTail    string
	restartAttempt int
	nextRestartAt  time.Time
	liveFailures   int
	stopping       bool
	shutdownDone   bool
	keptRunning    bool
	shutdownErr    error
}

type serviceGeneration struct {
	key        string
	generation uint64
}

type processExitMsg struct {
	key        string
	pid        int
	generation uint64
	err        error
}

type restartResultMsg struct {
	key        string
	generation uint64
	next       *serviceState
	err        error
	oldStopped bool
}

type stopResultMsg struct {
	key        string
	pid        int
	generation uint64
	err        error
}

func (cfg serviceConfig) commandText() string {
	if cfg.isComposeService() {
		return "compose: " + strings.Join(cfg.ComposeServices, " ")
	}
	return strings.Join(cfg.Command, " ")
}

// backoffDelay returns an exponential backoff capped at 30s.
// Used by AutoRestart services to avoid hot-looping a permanently-broken process.
func backoffDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := time.Duration(1<<uint(min(attempt-1, 5))) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func resetRestartBackoffAfterHealthy(state *serviceState, now time.Time) {
	if state == nil || !state.running || state.starting || state.restarting || state.exitErr != nil || state.liveFailures > 0 || state.restartAttempt == 0 || state.startedAt.IsZero() {
		return
	}
	if now.Sub(state.startedAt) >= 30*time.Second {
		state.restartAttempt = 0
		state.nextRestartAt = time.Time{}
	}
}
