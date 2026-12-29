package main

import (
	"bufio"
	"errors"
	"fmt"
	"math"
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
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			return nil, err
		}
		if info, err := file.Stat(); err != nil || !unsharedFile(info) {
			_ = file.Close()
			return nil, fmt.Errorf("cannot use %s as an unshared lock file", lockPath)
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			// A pre-flock stack binary may still own the PID file. Honor that
			// legacy owner during the transition instead of silently taking over.
			data, _ := os.ReadFile(lockPath)
			existingPID, _ := strconv.Atoi(strings.TrimSpace(string(data)))
			if existingPID > 0 && existingPID != os.Getpid() && isLiveStackProcess(existingPID) {
				_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
				_ = file.Close()
				if err := takeOverStack(existingPID); err != nil {
					return nil, err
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
		if err := takeOverStack(pid); err != nil {
			return nil, err
		}
	}
}

// Give the old supervisor time to stop each layer of dependencies. Never
// kill a supervisor halfway through cleanup or signal an unverified PID.
func takeOverStack(pid int) error {
	if pid == os.Getpid() || !promptTakeover(pid) {
		return fmt.Errorf("another stack is already running (pid %d)", pid)
	}
	if !isLiveStackProcess(pid) {
		return fmt.Errorf("stack owner changed while awaiting confirmation, retry startup")
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("stack pid %d is still shutting down, retry after it exits", pid)
}

// promptTakeover asks the user whether to kill the existing stack. Defaults to no.
func promptTakeover(pid int) bool {
	fmt.Fprintf(os.Stderr, "Another stack is already running (pid %d). Stop it and take over? [y/N] ", pid)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

func isLiveStackProcess(pid int) bool {
	if pid <= 1 || pid > math.MaxInt32 || syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return false
	}
	name := filepath.Base(strings.TrimSpace(string(out)))
	return name == "stack" || name == "autok-stack"
}

// The PID lock protects a repository. The directory lock additionally
// prevents another repository from recovering this session's registry.
func lockLogDirectory(path string) (*os.File, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("cannot lock log directory %s: %w", path, err)
	}
	return dir, nil
}
