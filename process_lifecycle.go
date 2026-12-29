package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// serviceProcess is shared by workers, pending results, and UI snapshots. A
// completed handle never signals its numeric PID again, even if it is reused.
type serviceProcess struct {
	pid     int
	mu      sync.Mutex
	stopped atomic.Bool
	// exited closes once the exit watcher has closed the log, recorded the
	// exit event, and released the registry record. startServiceContext always
	// sets it; only hand-built test handles leave it nil.
	died       chan struct{} // Wrapper exited, possibly before inherited pipes drain.
	exited     chan struct{}
	cleanupErr error // Published by closing exited.
}

func (state *serviceState) retireStoppedProcess() {
	if state.process == nil || state.process.stopped.Load() {
		state.pid = 0
		state.process = nil
	}
}

// exitBookkeepingTimeout bounds how long a stop waits for the exit watcher,
// which only closes files and records the exit once the group is gone.
const exitBookkeepingTimeout = 5 * time.Second

// stop ends the process group with the full graceful period, then waits for
// the exit watcher so the exit event and registry cleanup are not lost when
// the supervisor exits right after shutdown. Stopping is cleanup, so it is
// deliberately not cancellable: a canceled runtime must not turn a graceful
// SIGTERM into an immediate SIGKILL.
func (p *serviceProcess) stop() error {
	if p == nil {
		return nil
	}
	if err := p.stopGroup(); err != nil {
		return err
	}
	if p.exited != nil {
		select {
		case <-p.exited:
			return p.cleanupErr
		case <-time.After(exitBookkeepingTimeout):
			return fmt.Errorf("timed out waiting for exit cleanup of pid %d", p.pid)
		}
	}
	return nil
}

// stopGroup ends the process group without waiting for the exit watcher; the
// watcher itself uses it.
func (p *serviceProcess) stopGroup() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped.Load() {
		return nil
	}
	if err := stopProcessGroup(p.pid); err != nil {
		return err
	}
	p.stopped.Store(true)
	return nil
}

const processPipeDrainTimeout = time.Second

// Helper commands own a separate group so context cancellation also reaches
// descendants. WaitDelay bounds output draining when a descendant escapes it.
func configureHelperProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = processPipeDrainTimeout
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

type operationTracker struct {
	mu      sync.Mutex
	running sync.WaitGroup
	closed  bool
	pending map[*serviceProcess]serviceConfig
}

func newOperationTracker() *operationTracker {
	return &operationTracker{pending: make(map[*serviceProcess]serviceConfig)}
}

func (t *operationTracker) command(run func() tea.Msg) tea.Cmd {
	return func() tea.Msg {
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return nil
		}
		t.running.Add(1)
		t.mu.Unlock()
		defer t.running.Done()
		return run()
	}
}

func (t *operationTracker) track(state *serviceState) {
	if t == nil || state == nil || state.process == nil {
		return
	}
	t.mu.Lock()
	t.pending[state.process] = state.config
	t.mu.Unlock()
}

func (t *operationTracker) release(process *serviceProcess) {
	if t == nil || process == nil {
		return
	}
	t.mu.Lock()
	delete(t.pending, process)
	t.mu.Unlock()
}

// Freeze admission before waiting. Pending handles stay available to both
// the visible shutdown and the fallback if the program exits mid-cleanup.
func (t *operationTracker) drain() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.running.Wait()
}

func (t *operationTracker) snapshot() map[*serviceProcess]serviceConfig {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.pending)
}
