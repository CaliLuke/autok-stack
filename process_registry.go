package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const serviceWrapperArg = "__autok_stack_service_wrapper"
const ownerTokenBytes = 24

type processRecord struct {
	Key       string    `json:"key"`
	PID       int       `json:"pid"`
	PGID      int       `json:"pgid"`
	Token     string    `json:"token"`
	LogFile   string    `json:"log_file"`
	StartedAt time.Time `json:"started_at"`
}

// The wrapper is always the group leader. In particular, never let an
// invalid group ID turn a group signal into kill(-1, sig) or overflow pid_t.
func (r processRecord) valid() bool {
	if r.Key == "" || r.PID <= 1 || r.PID > math.MaxInt32 || r.PGID != r.PID || len(r.Token) != ownerTokenBytes*2 {
		return false
	}
	_, err := hex.DecodeString(r.Token)
	return err == nil
}

type processRegistry struct {
	mu      sync.Mutex
	path    string
	records map[string]processRecord
}

func openProcessRegistry(path string) (*processRegistry, error) {
	registry := &processRegistry{path: path, records: make(map[string]processRecord)}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return registry, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !unsharedFile(info) {
		return nil, fmt.Errorf("registry %s must be a regular unshared file", path)
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(raw, &registry.records)
	if err == nil && registry.records == nil {
		err = errors.New("expected a JSON object, got null")
	}
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w (remove the file only after confirming no stack-owned processes remain)", path, err)
	}
	for key, record := range registry.records {
		if record.Key != key || !record.valid() {
			return nil, fmt.Errorf("invalid process ownership record for %q in %s", key, path)
		}
	}
	return registry, nil
}

func newProcessOwnerToken() (string, error) {
	raw := make([]byte, ownerTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func (r *processRegistry) register(record processRecord) error {
	if r == nil {
		return nil
	}
	if !record.valid() {
		return errors.New("invalid process ownership record")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	previous, hadPrevious := r.records[record.Key]
	r.records[record.Key] = record
	if err := r.writeLocked(); err != nil {
		if hadPrevious {
			r.records[record.Key] = previous
		} else {
			delete(r.records, record.Key)
		}
		return err
	}
	return nil
}

func (r *processRegistry) removeIfMatch(key string, pid int, token string) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[key]
	if !ok || record.PID != pid || record.Token != token {
		return nil
	}
	delete(r.records, key)
	if err := r.writeLocked(); err != nil {
		r.records[key] = record
		return err
	}
	return nil
}

func (r *processRegistry) snapshot() []processRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	records := make([]processRecord, 0, len(r.records))
	for _, record := range r.records {
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Key < records[j].Key })
	return records
}

func (r *processRegistry) writeLocked() error {
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(r.path), ".processes-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	encoder := json.NewEncoder(temporary)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(r.records); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, r.path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(r.path))
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	return directory.Sync()
}

// reapStale terminates only groups that still carry the exact random token
// recorded by a prior stack instance. A reused PGID is never sufficient proof.
func (r *processRegistry) reapStale() ([]string, error) {
	var warnings []string
	for _, record := range r.snapshot() {
		alive, owned, err := inspectProcessGroup(record)
		if err != nil {
			return warnings, fmt.Errorf("inspect stale %s process group %d: %w", record.Key, record.PGID, err)
		}
		switch {
		case owned:
			if err := stopProcessGroup(record.PGID); err != nil {
				return warnings, fmt.Errorf("stop stale %s process group %d: %w", record.Key, record.PGID, err)
			}
			_ = appendSupervisorEvent(record.LogFile, "recovered stale process group pgid=%d started_at=%s after an unclean supervisor exit", record.PGID, record.StartedAt.Format(time.RFC3339Nano))
		case alive:
			warnings = append(warnings, fmt.Sprintf("ignored reused process group %d from stale %s record because its ownership token did not match", record.PGID, record.Key))
		}
		if err := r.removeIfMatch(record.Key, record.PID, record.Token); err != nil {
			return warnings, err
		}
	}
	return warnings, nil
}

// reclaimOwnedPID stops the token-verified group that holds pid when it was
// recorded for service key, reporting whether the port owner is gone.
func (r *processRegistry) reclaimOwnedPID(key string, pid int) (bool, error) {
	pgid, err := syscall.Getpgid(pid)
	if errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// A sibling holding the port is contention, never a stop target.
	r.mu.Lock()
	record, ok := r.records[key]
	r.mu.Unlock()
	if !ok || record.PGID != pgid {
		return false, nil
	}
	alive, owned, err := inspectProcessGroup(record)
	if err != nil || (alive && !owned) {
		return false, err
	}
	if owned {
		if err := stopProcessGroup(record.PGID); err != nil {
			return false, err
		}
	}
	return true, r.removeIfMatch(key, record.PID, record.Token)
}

// Read the leader's group and command in one snapshot. A token in a child
// process or a prefix of a longer argument cannot establish ownership.
func inspectProcessGroup(record processRecord) (alive bool, owned bool, err error) {
	output, err := exec.Command("ps", "-ww", "-p", strconv.Itoa(record.PID), "-o", "pgid=,command=").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return false, false, err
		}
	}
	fields := strings.Fields(string(output))
	if len(fields) == 0 || fields[0] != strconv.Itoa(record.PGID) {
		// The group may have outlived its original leader.
		err := syscall.Kill(-record.PGID, 0)
		return !errors.Is(err, syscall.ESRCH), false, nil
	}
	for i := 2; i+1 < len(fields); i++ {
		if fields[i] == serviceWrapperArg {
			return true, fields[i+1] == record.Token, nil
		}
	}
	return true, false, nil
}

type portOwner struct {
	port string
	pid  int
}

type portContentionError struct {
	owners []portOwner
}

func (e *portContentionError) Error() string {
	details := make([]string, 0, len(e.owners))
	for _, owner := range e.owners {
		details = append(details, fmt.Sprintf("port %s: pid %d", owner.port, owner.pid))
	}
	return "refusing to terminate unrelated port owner; " + strings.Join(details, "; ")
}

func ensurePortsAvailable(ctx context.Context, cfg serviceConfig) error {
	if len(cfg.Ports) == 0 {
		return nil
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		return fmt.Errorf("lsof is required to inspect service ports: %w", err)
	}

	owners, err := listeningPortOwners(ctx, cfg.Ports)
	if err != nil {
		return err
	}
	if len(owners) == 0 {
		return nil
	}

	reclaimed := false
	seenPIDs := make(map[int]struct{})
	for _, owner := range owners {
		if _, seen := seenPIDs[owner.pid]; seen || cfg.registry == nil {
			continue
		}
		seenPIDs[owner.pid] = struct{}{}
		owned, err := cfg.registry.reclaimOwnedPID(cfg.Key, owner.pid)
		if err != nil {
			return fmt.Errorf("reclaim stack-owned listener pid %d: %w", owner.pid, err)
		}
		reclaimed = reclaimed || owned
	}
	if reclaimed {
		owners, err = listeningPortOwners(ctx, cfg.Ports)
		if err != nil {
			return err
		}
		if len(owners) == 0 {
			return nil
		}
	}

	return &portContentionError{owners: owners}
}

func listeningPortOwners(ctx context.Context, ports []string) ([]portOwner, error) {
	owners := make(map[portOwner]struct{})
	for _, port := range ports {
		cmd := exec.CommandContext(ctx, "lsof", "-nP", "-tiTCP:"+port, "-sTCP:LISTEN")
		configureHelperProcess(cmd)
		output, err := cmd.Output()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				continue
			}
			return nil, fmt.Errorf("inspect port %s: %w", port, err)
		}
		for _, line := range strings.Fields(string(output)) {
			pid, err := strconv.Atoi(line)
			if err != nil || pid <= 0 {
				continue
			}
			owners[portOwner{port: port, pid: pid}] = struct{}{}
		}
	}
	result := make([]portOwner, 0, len(owners))
	for owner := range owners {
		result = append(result, owner)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].port == result[j].port {
			return result[i].pid < result[j].pid
		}
		return result[i].port < result[j].port
	})
	return result, nil
}
