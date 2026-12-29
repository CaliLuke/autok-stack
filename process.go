package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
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

	var ownerToken string
	command := cfg.Command
	if cfg.registry != nil {
		ownerToken, err = newProcessOwnerToken()
		if err != nil {
			_ = logFile.Close()
			return nil, fmt.Errorf("create process ownership token: %w", err)
		}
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

	process := &serviceProcess{exited: make(chan struct{}), died: make(chan struct{})}
	if cfg.registry != nil {
		err = startRegisteredCommand(ctx, cmd, cfg, ownerToken, process.died)
	} else {
		err = cmd.Start()
	}
	if err != nil {
		_ = logFile.Close()
		return nil, err
	}
	_, _ = fmt.Fprintf(logFile, "[stack] started pid=%d generation=%d at=%s\n", cmd.Process.Pid, generation, time.Now().Format(time.RFC3339Nano))

	process.pid = cmd.Process.Pid
	state := &serviceState{
		config:     cfg,
		process:    process,
		pid:        cmd.Process.Pid,
		running:    true,
		startedAt:  time.Now(),
		generation: generation,
	}

	go func() {
		err := cmd.Wait()
		if cfg.registry == nil {
			close(process.died)
		}
		// WaitDelay bounds draining if a descendant inherited the pipe.
		cleanupErr := process.stopGroup()
		if cleanupErr == nil && cfg.registry != nil {
			cleanupErr = cfg.registry.removeIfMatch(cfg.Key, process.pid, ownerToken)
		}
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("process cleanup failed: %w", cleanupErr))
		}
		_, _ = fmt.Fprintf(logFile, "[stack] at=%s process exited pid=%d generation=%d error=%q\n", time.Now().Format(time.RFC3339Nano), process.pid, generation, errorText(err))
		closeErr := logFile.Close()
		process.cleanupErr = errors.Join(cleanupErr, closeErr)
		err = errors.Join(err, closeErr)
		close(process.exited)
		exitCh <- processExitMsg{key: cfg.Key, pid: process.pid, generation: generation, err: err}
	}()

	return state, nil
}

// The wrapper waits for a byte on stdin before launching the command. If the
// supervisor dies before the registry is durable, EOF leaves no orphan. FD 3
// reports exec success so dependencies never start behind a missing command.
func startRegisteredCommand(ctx context.Context, cmd *exec.Cmd, cfg serviceConfig, token string, died chan struct{}) (launchErr error) {
	status, report, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() {
		if launchErr != nil {
			_ = status.Close()
		}
	}()
	cmd.ExtraFiles = []*os.File{report}
	gate, err := cmd.StdinPipe()
	if err != nil {
		_ = report.Close()
		return err
	}
	err = cmd.Start()
	_ = report.Close()
	if err != nil {
		_ = gate.Close()
		return err
	}
	pid := cmd.Process.Pid
	record := processRecord{Key: cfg.Key, PID: pid, PGID: pid, Token: token, LogFile: cfg.LogFile, StartedAt: time.Now()}
	if err := cfg.registry.register(record); err != nil {
		_ = gate.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("record process ownership: %w", err)
	}
	err = ctx.Err()
	if err == nil {
		_, err = gate.Write([]byte{1})
	}
	_ = gate.Close()
	if err == nil {
		// After granting permission, wait for exec before honoring a quit.
		// Otherwise SIGTERM can reach only the wrapper, missing the child.
		handshake, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		stop := context.AfterFunc(handshake, func() { _ = status.Close() })
		var ack [1]byte
		_, err = io.ReadFull(status, ack[:])
		if !stop() {
			err = handshake.Err()
		}
		if err == nil && ack[0] != 1 {
			// The wrapper reports an exec error only if no child was created.
			_ = cmd.Wait()
			return errors.Join(fmt.Errorf("could not launch %s (see %s)", cfg.Command[0], cfg.LogFile), cfg.registry.removeIfMatch(cfg.Key, pid, token))
		}
		if err == nil {
			// FD 3 is held only by the wrapper, never by grandchildren.
			// EOF signals death even while cmd.Wait drains inherited stdout.
			go func() {
				_, _ = status.Read(ack[:])
				close(died)
				_ = status.Close()
			}()
			return nil
		}
	}
	// No successful start was reported. Reap concurrently while stopping
	// the group so a zombie cannot consume the entire grace period.
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	cleanupErr := stopProcessGroup(pid)
	<-reaped
	if errors.Is(cleanupErr, syscall.EPERM) && errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
		cleanupErr = nil
	}
	if cleanupErr == nil {
		cleanupErr = cfg.registry.removeIfMatch(cfg.Key, pid, token)
	}
	return errors.Join(fmt.Errorf("launch %s (see %s): %w", cfg.Command[0], cfg.LogFile, err), cleanupErr)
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
	report := os.NewFile(3, "launch status")
	syscall.CloseOnExec(3)
	var permit [1]byte
	if _, err := io.ReadFull(os.Stdin, permit[:]); err != nil || permit[0] != 1 {
		return 127
	}
	child := exec.Command(command[0], command[1:]...)
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	err := child.Start()
	if err == nil {
		_, _ = report.Write([]byte{1})
		err = child.Wait()
	} else {
		_, _ = report.Write([]byte{0})
	}
	_ = report.Close()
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
	if pid <= 1 || pid > math.MaxInt32 {
		return fmt.Errorf("invalid process group %d", pid)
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
