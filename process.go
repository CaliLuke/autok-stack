package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

func startServiceContext(ctx context.Context, cfg serviceConfig, exitCh chan<- processExitMsg, generation uint64, maxLogBytes int64) (*serviceState, error) {
	if cfg.isComposeService() {
		return startComposeServiceContext(ctx, cfg)
	}

	if cfg.portPlan == nil {
		cfg.portPlan = newPortPlan([]serviceConfig{cfg})
	}
	resolved, err := cfg.portPlan.prepare(ctx, cfg.Key)
	if err != nil {
		return nil, err
	}
	cfg = resolved

	logFile, err := openCappedLogWriter(cfg.LogFile, maxLogBytes)
	if err != nil {
		return nil, err
	}

	for i, port := range cfg.Ports {
		preferred := cfg.portPlan.originals[cfg.Key].Ports[i]
		if port != preferred {
			_, _ = fmt.Fprintf(logFile, "[stack] port %s occupied; using %s\n", preferred, port)
		}
	}

	ownerToken, err := newProcessOwnerToken()
	if err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("create process ownership token: %w", err)
	}
	command := append([]string(nil), cfg.Command...)
	if cfg.registry != nil {
		executable, err := os.Executable()
		if err != nil {
			_ = logFile.Close()
			return nil, fmt.Errorf("resolve stack executable: %w", err)
		}
		command = append([]string{executable, serviceWrapperArg, ownerToken}, command...)
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = cfg.WorkDir
	cmd.Env = serviceEnvironment(cfg)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = processPipeDrainTimeout

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, err
	}
	if cfg.registry != nil {
		record := processRecord{
			Key:       cfg.Key,
			PID:       cmd.Process.Pid,
			PGID:      cmd.Process.Pid,
			Token:     ownerToken,
			Command:   append([]string(nil), cfg.Command...),
			WorkDir:   cfg.WorkDir,
			LogFile:   cfg.LogFile,
			StartedAt: time.Now(),
		}
		if err := cfg.registry.register(record); err != nil {
			_ = stopProcessGroup(cmd.Process.Pid)
			_ = cmd.Wait()
			_ = logFile.Close()
			return nil, fmt.Errorf("record process ownership: %w", err)
		}
	}
	_, _ = fmt.Fprintf(logFile, "[stack] started pid=%d generation=%d at=%s\n", cmd.Process.Pid, generation, time.Now().Format(time.RFC3339Nano))

	process := &serviceProcess{pid: cmd.Process.Pid, exited: make(chan struct{})}
	state := &serviceState{
		config:     cfg,
		process:    process,
		pid:        cmd.Process.Pid,
		running:    true,
		startedAt:  time.Now(),
		generation: generation,
	}

	go func(key, token string, child *exec.Cmd, file *cappedLogWriter, generation uint64) {
		err := child.Wait()
		// WaitDelay guarantees inherited output pipes cannot postpone cleanup.
		cleanupErr := process.stopGroup()
		err = errors.Join(err, cleanupErr)
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
		_ = appendSupervisorEvent(cfg.LogFile, "process exited pid=%d generation=%d error=%q", child.Process.Pid, generation, errorText(err))
		if cfg.registry != nil {
			if cleanupErr == nil {
				cleanupErr = cfg.registry.removeIfMatch(key, child.Process.Pid, token)
			}
			if cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
				_ = appendSupervisorEvent(cfg.LogFile, "process cleanup failed pid=%d generation=%d error=%q", child.Process.Pid, generation, cleanupErr.Error())
			}
		}
		close(process.exited)
		exitCh <- processExitMsg{key: key, pid: child.Process.Pid, generation: generation, err: err}
	}(cfg.Key, ownerToken, cmd, logFile, generation)

	return state, nil
}

// runServiceWrapper keeps a stack-owned, token-identifiable process as the
// group leader while the configured command runs as its child. Group signals
// reach both. The wrapper ignores the termination signals so it outlives the
// service's graceful shutdown: if it died first, the supervisor would stop
// draining the log pipe and the service would be killed by SIGPIPE on its next
// write. SIGKILL escalation still ends both. The wrapper mirrors the
// command's exit status, including death by signal.
func runServiceWrapper(command []string) int {
	if len(command) == 0 {
		fmt.Fprintln(os.Stderr, "stack service wrapper: missing command")
		return 127
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, wrapperForwardedSignals...)
	child := exec.Command(command[0], command[1:]...)
	child.Stdin = os.Stdin
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	err := child.Run()
	signal.Stop(signals)
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		fmt.Fprintf(os.Stderr, "stack service wrapper: %v\n", err)
		return 127
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return exitErr.ExitCode()
	}
	// Re-raise signals whose default Go action is death by that signal, so the
	// supervisor reports "signal: killed" rather than an opaque exit code.
	sig := status.Signal()
	switch sig {
	case syscall.SIGKILL, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP:
		signal.Reset(sig)
		if err := syscall.Kill(os.Getpid(), sig); err == nil {
			time.Sleep(time.Second)
		}
	}
	// Shell convention for signals Go cannot re-raise as a plain death.
	return 128 + int(sig)
}

// wrapperForwardedSignals reach the wrapper as group leader; the service
// receives them directly, so the wrapper only needs to survive them.
var wrapperForwardedSignals = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT}

// stopProcessGroup sends SIGTERM, waits out the graceful period, and only
// then escalates to SIGKILL.
func stopProcessGroup(pid int) error {
	if pid <= 0 {
		return nil
	}

	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(-pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			waitForPIDReap(pid, 500*time.Millisecond)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
			waitForPIDReap(pid, 500*time.Millisecond)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("process group %d did not exit after SIGKILL", pid)
}

func waitForPIDReap(pid int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
