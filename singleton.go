package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// acquireSingletonLock ensures only one stack instance runs against this repo.
// Self-heals stale locks (dead PID, recycled PID, missing file). When the recorded
// PID is a live `stack`, prompts the user to take over: replying "y" SIGTERMs the
// existing instance and waits for it to clean up; anything else aborts.
func acquireSingletonLock(rootDir string) (func(), error) {
	lockDir := filepath.Join(rootDir, ".tmp", "dev-stack")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(lockDir, "stack.pid")

	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			// A pre-flock stack binary may still own the PID file. Honor that
			// legacy owner during the transition instead of silently taking over.
			data, _ := os.ReadFile(lockPath)
			existingPID, _ := strconv.Atoi(strings.TrimSpace(string(data)))
			if existingPID > 0 && existingPID != os.Getpid() && isLiveStackProcess(existingPID) {
				_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
				_ = file.Close()
				if !promptTakeover(existingPID) {
					return nil, fmt.Errorf("another stack is already running (pid %d)", existingPID)
				}
				if err := terminateAndWait(existingPID, 10*time.Second); err != nil {
					return nil, fmt.Errorf("failed to stop existing stack (pid %d): %w", existingPID, err)
				}
				continue
			}
			if err := file.Truncate(0); err != nil {
				_ = file.Close()
				return nil, err
			}
			if _, err := file.Seek(0, 0); err != nil {
				_ = file.Close()
				return nil, err
			}
			if _, err := file.WriteString(strconv.Itoa(os.Getpid())); err != nil {
				_ = file.Close()
				return nil, err
			}
			if err := file.Sync(); err != nil {
				_ = file.Close()
				return nil, err
			}

			var once sync.Once
			return func() {
				once.Do(func() {
					// Keep the lock inode stable. Unlinking a flock file allows a
					// waiter on the old inode and a newcomer on the new inode to both
					// become owners.
					_ = file.Truncate(0)
					_ = file.Sync()
					_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
					_ = file.Close()
				})
			}, nil
		} else if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = file.Close()
			return nil, err
		}
		_ = file.Close()

		// Give a just-started owner a brief window to publish its PID.
		var pid int
		for range 10 {
			data, readErr := os.ReadFile(lockPath)
			if readErr == nil {
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			}
			if pid > 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if pid <= 0 || !isLiveStackProcess(pid) {
			return nil, fmt.Errorf("another process holds %s", lockPath)
		}
		if !promptTakeover(pid) {
			return nil, fmt.Errorf("another stack is already running (pid %d)", pid)
		}
		if err := terminateAndWait(pid, 10*time.Second); err != nil {
			return nil, fmt.Errorf("failed to stop existing stack (pid %d): %w", pid, err)
		}
	}
}

// promptTakeover asks the user whether to kill the existing stack. Defaults to no.
func promptTakeover(pid int) bool {
	fmt.Fprintf(os.Stderr, "Another stack is already running (pid %d). Kill it and take over? [y/N] ", pid)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// terminateAndWait SIGTERMs pid and polls until it exits or timeout, then SIGKILLs.
func terminateAndWait(pid int, timeout time.Duration) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	// Brief wait so the OS reaps the process group before we re-bind ports.
	time.Sleep(500 * time.Millisecond)
	return nil
}

// isLiveStackProcess reports whether pid is alive AND is a `stack` binary.
// Falls back to "alive" if we can't read the process command (defensive, since
// a false positive only delays a manual override; a false negative would let
// two stacks fight over services).
func isLiveStackProcess(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return true
	}
	return strings.HasSuffix(strings.TrimSpace(string(out)), "stack")
}
