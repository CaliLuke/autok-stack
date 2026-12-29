package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// startWrappedService starts cfg behind the stack service wrapper, as the
// real supervisor does, and waits until its log contains ready.
func startWrappedService(t *testing.T, script, ready string) (*serviceState, chan processExitMsg) {
	t.Helper()
	registry, err := openProcessRegistry(filepath.Join(t.TempDir(), "processes.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := serviceConfig{Key: "app", Command: []string{"sh", "-c", script}, LogFile: filepath.Join(t.TempDir(), "app.log"), registry: registry}
	exits := make(chan processExitMsg, 2)
	state, err := startServiceContext(context.Background(), cfg, exits, 1, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-state.pid, syscall.SIGKILL)
	})
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(readLogTail(cfg.LogFile, logTailLines), ready) {
		if time.Now().After(deadline) {
			t.Fatalf("service never logged %q", ready)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return state, exits
}

func waitExit(t *testing.T, exits <-chan processExitMsg) processExitMsg {
	t.Helper()
	select {
	case msg := <-exits:
		return msg
	case <-time.After(15 * time.Second):
		t.Fatal("service did not exit")
		return processExitMsg{}
	}
}

// The wrapper is the group leader, so a group SIGTERM reaches it too. It must
// outlive the service's graceful shutdown; dying first closes the log pipe and
// the service is killed by SIGPIPE on its next write.
func TestWrapperOutlivesGracefulShutdown(t *testing.T) {
	script := `trap 'echo draining; sleep 1.5; echo graceful-done; exit 0' TERM; echo ready; while :; do sleep 0.05; done`
	state, exits := startWrappedService(t, script, "ready")
	if err := stopProcessGroup(state.pid); err != nil {
		t.Fatal(err)
	}
	msg := waitExit(t, exits)
	if logText := readLogTail(state.config.LogFile, logTailLines); !strings.Contains(logText, "graceful-done") {
		t.Fatalf("graceful shutdown output was cut off (exit err %v):\n%s", msg.err, logText)
	}
}

// A service killed by a signal must be reported as such, not as exit 255.
func TestWrapperReportsSignalDeath(t *testing.T) {
	state, exits := startWrappedService(t, `echo ready; sleep 0.2; kill -KILL $$`, "ready")
	msg := waitExit(t, exits)
	if msg.err == nil || !strings.Contains(msg.err.Error(), "signal: killed") {
		t.Fatalf("exit error = %v, want signal: killed (pid %d)", msg.err, state.pid)
	}
}

// Quitting cancels the runtime context; stopping a service must still grant
// the graceful period instead of escalating straight to SIGKILL.
func TestCancelledRestartStillStopsGracefully(t *testing.T) {
	script := `trap 'sleep 0.3; echo graceful-done; exit 0' TERM; echo ready; while :; do sleep 0.05; done`
	state, exits := startWrappedService(t, script, "ready")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	msg := restartServiceCmd(ctx, newOperationTracker(), "app", state.config, state.process, 2, 1<<20, make(chan processExitMsg, 2))()
	if result, ok := msg.(restartResultMsg); !ok || !result.oldStopped {
		t.Fatalf("restart result = %#v", msg)
	}
	waitExit(t, exits)
	if logText := readLogTail(state.config.LogFile, logTailLines); !strings.Contains(logText, "graceful-done") {
		t.Fatalf("cancelled stop skipped the grace period:\n%s", logText)
	}
}

// exec closes a service's output pipe when the log writer fails, and the
// service then dies of SIGPIPE. A log failure must never reach the service.
func TestCappedLogWriterNeverFailsTheService(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	w, err := openCappedLogWriter(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.file.Close(); err != nil {
		t.Fatal(err)
	}
	w.file = readOnly
	if n, err := w.Write([]byte("lost line\n")); err != nil || n != len("lost line\n") {
		t.Fatalf("Write = %d, %v; want the failure absorbed", n, err)
	}
	if err := w.Close(); err == nil {
		t.Fatal("Close did not report the absorbed write failure")
	}
}

func TestCappedLogWriterFollowsExternalChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first string
		next  string
	}{
		{name: "truncated below cap", first: strings.Repeat("a", 10), next: strings.Repeat("b", 10)},
		{name: "truncated then crossing stale cap", first: strings.Repeat("a", 80), next: strings.Repeat("b", 30)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			w, err := openCappedLogWriter(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := w.Close(); err != nil {
					t.Error(err)
				}
			}()
			if _, err := w.Write([]byte(tc.first)); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(tc.next)); err != nil {
				t.Fatalf("write after external truncation: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.next {
				t.Fatalf("log = %q, want %q", got, tc.next)
			}
		})
	}
}

func TestCappedLogWriterKeepsSupervisorEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	w, err := openCappedLogWriter(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := w.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if err := appendSupervisorEvent(path, "process exited pid=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("second\n")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte("process exited pid=1")) || !bytes.HasSuffix(got, []byte("second\n")) || !bytes.HasPrefix(got, []byte("first\n")) {
		t.Fatalf("supervisor event was overwritten: %q", got)
	}
}

func TestComposeReadinessRequiresHealthyContainers(t *testing.T) {
	cfg := serviceConfig{ComposeServices: []string{"db"}}
	for _, tc := range []struct {
		state, health  string
		ready, running bool
	}{
		{state: "running", health: "", ready: true, running: true},
		{state: "running", health: "healthy", ready: true, running: true},
		{state: "running", health: "starting", ready: false, running: true},
		{state: "running", health: "unhealthy", ready: false, running: false},
		{state: "exited", health: "", ready: false, running: false},
	} {
		statuses := []composeServiceStatus{{Service: "db", State: tc.state, Health: tc.health}}
		if got := composeServicesReady(cfg, statuses); got != tc.ready {
			t.Errorf("%s/%s ready = %v, want %v", tc.state, tc.health, got, tc.ready)
		}
		if got := composeServicesRunning(cfg, statuses); got != tc.running {
			t.Errorf("%s/%s running = %v, want %v", tc.state, tc.health, got, tc.running)
		}
	}
}

// composeHealthStub fakes a compose CLI whose status reads report health
// "starting" for the first healthyAfter reads and then final. It counts reads.
func composeHealthStub(t *testing.T, healthyAfter int, final string) (serviceConfig, func() int) {
	t.Helper()
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	stub := filepath.Join(dir, "compose")
	script := `#!/bin/sh
case "$*" in *" ps "*)
  n=$(cat '` + counter + `' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '` + counter + `'
  if [ $n -le ` + strconv.Itoa(healthyAfter) + ` ]; then h=starting; else h=` + final + `; fi
  printf '[{"Service":"db","State":"running","Health":"%s"}]\n' $h ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := serviceConfig{Key: "db", Name: "DB", WorkDir: dir, ComposeFile: "c.yml", ComposeCommand: []string{stub}, ComposeServices: []string{"db"}, ReadinessTimeout: 30 * time.Second}
	reads := func() int {
		count, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(count)))
		return n
	}
	return cfg, reads
}

// Boot and restart must both wait for a container healthcheck, so dependents
// never start against a database that is still initializing.
func TestComposeBootAndRestartWaitForHealthyContainers(t *testing.T) {
	cfg, reads := composeHealthStub(t, 3, "healthy")
	if _, err := bootService(context.Background(), cfg, make(chan processExitMsg, 1), 1<<20); err != nil {
		t.Fatal(err)
	}
	if n := reads(); n <= 3 {
		t.Fatalf("boot returned after %d status reads, before the container was healthy", n)
	}

	cfg, reads = composeHealthStub(t, 3, "healthy")
	msg := restartServiceCmd(context.Background(), newOperationTracker(), "db", cfg, nil, 2, 1<<20, make(chan processExitMsg, 1))().(restartResultMsg)
	if msg.err != nil {
		t.Fatal(msg.err)
	}
	if n := reads(); n <= 3 {
		t.Fatalf("restart returned after %d status reads, before the container was healthy", n)
	}
}

// A healthcheck with a long interval can stay "starting" beyond the readiness
// budget. That container is accepted at the deadline, within one budget for
// health and ports together; an unhealthy one fails.
func TestComposeReadinessDeadline(t *testing.T) {
	for _, tc := range []struct {
		final   string
		wantErr bool
	}{
		{final: "starting"},
		{final: "unhealthy", wantErr: true},
	} {
		t.Run(tc.final, func(t *testing.T) {
			cfg, _ := composeHealthStub(t, 1000, tc.final)
			if tc.final == "unhealthy" {
				cfg, _ = composeHealthStub(t, 0, "unhealthy")
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := listener.Close(); err != nil {
					t.Error(err)
				}
			}()
			cfg.Ports = []string{strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)}
			cfg.ReadinessTimeout = time.Second
			started := time.Now()
			_, err = bootService(context.Background(), cfg, make(chan processExitMsg, 1), 1<<20)
			if (err != nil) != tc.wantErr {
				t.Fatalf("boot err = %v, want error %v", err, tc.wantErr)
			}
			if elapsed := time.Since(started); elapsed > 2500*time.Millisecond {
				t.Fatalf("readiness took %s for a 1s budget", elapsed)
			}
		})
	}
}

// Steady-state status reads are read-only and must not queue behind a long
// compose mutation (an image pull can take minutes) holding the project lock.
func TestComposeHealthCheckDoesNotWaitForProjectLock(t *testing.T) {
	cfg, _ := composeHealthStub(t, 0, "healthy")
	unlock, err := lockComposeProjectContext(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	state := &serviceState{config: cfg, running: true}
	done := make(chan tea.Msg, 1)
	go func() {
		done <- healthCheckCmd(context.Background(), newOperationTracker(), map[string]*serviceState{"db": state})()
	}()
	select {
	case msg := <-done:
		if results := msg.(healthCheckMsg).results; len(results) != 1 || results[0].err != nil {
			t.Fatalf("health results = %+v", results)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("health check waited for the compose project lock")
	}
}

// Without live_url, a hot-reloading dev server legitimately closes its port
// while it rebuilds. Only an explicit liveness endpoint may restart it.
func TestLivenessRequiresExplicitEndpoint(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	closed := "http://127.0.0.1:" + port + "/livez"
	for _, tc := range []struct {
		name    string
		cfg     serviceConfig
		wantErr bool
	}{
		{name: "ports only", cfg: serviceConfig{Ports: []string{port}}},
		{name: "ready url only", cfg: serviceConfig{Ports: []string{port}, ReadyURL: closed}},
		{name: "live url", cfg: serviceConfig{Ports: []string{port}, LiveURL: closed}, wantErr: true},
	} {
		if err := checkServiceHealthOnce(context.Background(), tc.cfg); (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, want error %v", tc.name, err, tc.wantErr)
		}
	}
}

// A port owned by another running stack service is contention, never a
// reason to terminate that sibling.
func TestPortReclaimLeavesSiblingService(t *testing.T) {
	token, err := newProcessOwnerToken()
	if err != nil {
		t.Fatal(err)
	}
	sibling := exec.Command("sh", "-c", "while :; do sleep 1; done", serviceWrapperArg, token)
	sibling.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sibling.Start(); err != nil {
		t.Fatal(err)
	}
	// Reap promptly: macOS reports EPERM for a group holding only a zombie.
	reaped := make(chan struct{})
	go func() { _ = sibling.Wait(); close(reaped) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-sibling.Process.Pid, syscall.SIGKILL)
		<-reaped
	})
	registry, err := openProcessRegistry(filepath.Join(t.TempDir(), "processes.json"))
	if err != nil {
		t.Fatal(err)
	}
	record := processRecord{Key: "sibling", PID: sibling.Process.Pid, PGID: sibling.Process.Pid, Token: token, StartedAt: time.Now()}
	if err := registry.register(record); err != nil {
		t.Fatal(err)
	}
	owned, err := registry.reclaimOwnedPID("app", sibling.Process.Pid)
	if err != nil || owned {
		t.Fatalf("reclaim for another key = %v, %v; want refused", owned, err)
	}
	if err := syscall.Kill(sibling.Process.Pid, 0); err != nil {
		t.Fatalf("sibling service was terminated: %v", err)
	}
	if owned, err := registry.reclaimOwnedPID("sibling", sibling.Process.Pid); err != nil || !owned {
		t.Fatalf("reclaim for the owning key = %v, %v; want reclaimed", owned, err)
	}
}

func TestLoadConfigRejectsSharedLogFile(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `
[[service]]
key = "a"
command = ["true"]
log_file = "shared.log"

[[service]]
key = "b"
command = ["true"]
log_file = "shared.log"
`)
	if _, err := loadConfig(dir); err == nil || !strings.Contains(err.Error(), "log_file") {
		t.Fatalf("shared log_file error = %v", err)
	}
}

func TestLoadConfigRejectsCollidingLogFiles(t *testing.T) {
	for name, logs := range map[string][2]string{
		"case only":        {"Server.log", "server.log"},
		"rotation target":  {"server.log", "server.log.previous"},
		"process registry": {"server.log", "processes.json"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeStackConfig(t, dir, `
[[service]]
key = "a"
command = ["true"]
log_file = "`+logs[0]+`"

[[service]]
key = "b"
command = ["true"]
log_file = "`+logs[1]+`"
`)
			if _, err := loadConfig(dir); err == nil || !strings.Contains(err.Error(), "log_file") {
				t.Fatalf("colliding log_file error = %v", err)
			}
		})
	}
	dir := t.TempDir()
	writeStackConfig(t, dir, `
[[service]]
key = "a"
command = ["true"]
log_file = "stack.pid"
`)
	if _, err := loadConfig(dir); err == nil || !strings.Contains(err.Error(), "log_file") {
		t.Fatalf("lock-file log_file error = %v", err)
	}
}

func TestResolvePathExpandsBareHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	if got := resolvePath("/root", "~"); got != home {
		t.Fatalf("resolvePath(~) = %q, want %q", got, home)
	}
	if got := resolvePath("/root", "~/x"); got != filepath.Join(home, "x") {
		t.Fatalf("resolvePath(~/x) = %q", got)
	}
}

// Each shutdown signal, including SIGHUP from a closed terminal, must reach
// the model as a shutdown request instead of terminating the supervisor.
func TestShutdownSignalsRequestVisibleShutdown(t *testing.T) {
	received := make(chan any, 3)
	stop := forwardShutdownSignals(func(msg tea.Msg) {
		received <- msg
	})
	defer stop()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-received:
			if _, ok := msg.(shutdownMsg); !ok {
				t.Fatalf("%v delivered %T", sig, msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%v did not request shutdown", sig)
		}
	}
}

// An unhealthy container fails at once instead of blocking its dependents for
// the whole readiness budget; a healthy container's port phase shares the
// same budget instead of getting a fresh one.
func TestComposeReadinessFailsFastAndSharesBudget(t *testing.T) {
	cfg, _ := composeHealthStub(t, 0, "unhealthy")
	started := time.Now()
	if _, err := bootService(context.Background(), cfg, make(chan processExitMsg, 1), 1<<20); err == nil {
		t.Fatal("unhealthy container was accepted")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("unhealthy container took %s to fail with a %s budget", elapsed, cfg.ReadinessTimeout)
	}

	cfg, _ = composeHealthStub(t, 4, "healthy")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Ports = []string{strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.ReadinessTimeout = 3 * time.Second
	started = time.Now()
	_, err = bootService(context.Background(), cfg, make(chan processExitMsg, 1), 1<<20)
	if err == nil {
		t.Fatal("closed port was accepted")
	}
	if !strings.Contains(err.Error(), "ports") || !strings.Contains(err.Error(), "within 3s") {
		t.Fatalf("error does not report the configured budget: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 4500*time.Millisecond {
		t.Fatalf("health and port phases took %s for one 3s budget", elapsed)
	}
}

// When stop returns, the exit is fully recorded: the supervisor may exit right
// after shutdown, and an unrecorded exit leaves a stale registry entry and
// loses the final log event.
func TestStopReturnsAfterExitIsRecorded(t *testing.T) {
	state, _ := startWrappedService(t, `echo ready; while :; do sleep 0.05; done`, "ready")
	if err := state.process.stop(); err != nil {
		t.Fatal(err)
	}
	if records := state.config.registry.snapshot(); len(records) != 0 {
		t.Fatalf("registry still holds %v after stop", records)
	}
	if logText := readLogTail(state.config.LogFile, logTailLines); !strings.Contains(logText, "process exited") {
		t.Fatalf("exit event missing after stop:\n%s", logText)
	}
}

type signalProbeModel struct{ sawShutdown bool }

func (m signalProbeModel) Init() tea.Cmd { return nil }
func (m signalProbeModel) View() string  { return "" }
func (m signalProbeModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(shutdownMsg); ok {
		m.sawShutdown = true
		return m, tea.Quit
	}
	return m, nil
}

// SIGTERM must reach the model as a visible-shutdown request. With Bubble
// Tea's own handler active, it would quit the program first and skip it.
func TestProgramRoutesSIGTERMToVisibleShutdown(t *testing.T) {
	program, stop := startProgram(signalProbeModel{}, tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithoutRenderer())
	defer stop()
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
	final, err := program.Run()
	if err != nil {
		t.Fatal(err)
	}
	if !final.(signalProbeModel).sawShutdown {
		t.Fatal("SIGTERM quit the program without the visible shutdown")
	}
}
