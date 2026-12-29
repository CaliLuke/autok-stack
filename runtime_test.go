package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func registeredTestService(t *testing.T, script string) serviceConfig {
	t.Helper()
	dir := t.TempDir()
	cfg := testBootService(dir, "provider", "")
	registry, err := openProcessRegistry(filepath.Join(dir, "processes.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.registry = registry
	cfg.Command = []string{"sh", "-c", script}
	return cfg
}

func TestWrapperLaunchFailureBlocksConsumers(t *testing.T) {
	cfg := registeredTestService(t, "")
	cfg.Command = []string{filepath.Join(cfg.WorkDir, "missing")}
	consumer := testBootService(cfg.WorkDir, "client", "")
	consumer.DependsOn = []string{cfg.Key}
	services, order, failed := bootServices(context.Background(), []serviceConfig{cfg, consumer}, make(chan processExitMsg, 4), 1024)
	t.Cleanup(func() { _ = shutdownServices(services, order) })
	if !failed || services[cfg.Key].running || services[consumer.Key].exitErr == nil || len(cfg.registry.snapshot()) != 0 {
		t.Fatalf("a failed exec was published as ready: %+v, %+v", services[cfg.Key], services[consumer.Key])
	}
}

func TestWrapperCannotLaunchBeforeRegistration(t *testing.T) {
	cfg := registeredTestService(t, "touch started")
	cfg.registry.path = cfg.WorkDir // renaming a regular file over a directory fails
	state, err := startServiceContext(context.Background(), cfg, make(chan processExitMsg, 1), 1, 1024)
	if err == nil {
		_ = state.process.stop()
		t.Fatal("registration unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(cfg.WorkDir, "started")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child launch marker: %v", err)
	}
}

func TestReadinessCannotOutliveWrappedCommand(t *testing.T) {
	cfg := registeredTestService(t, "sleep 10 & exit 7")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cfg.ReadyURL = server.URL
	state, err := bootService(context.Background(), cfg, make(chan processExitMsg, 1), 1024)
	if err == nil {
		_ = state.process.stop()
		t.Fatal("late probe made a dead service ready")
	}
	if !strings.Contains(err.Error(), "exited before") {
		t.Fatalf("unexpected readiness error: %v", err)
	}
}

func TestExitEventHonorsLogCap(t *testing.T) {
	cfg := registeredTestService(t, "printf '%0512d' 0")
	exits := make(chan processExitMsg, 1)
	_, err := startServiceContext(context.Background(), cfg, exits, 1, 128)
	if err != nil {
		t.Fatal(err)
	}
	if msg := waitExit(t, exits); msg.err != nil {
		t.Fatal(msg.err)
	}
	data, err := os.ReadFile(cfg.LogFile)
	if err != nil || len(data) > 128 || !strings.Contains(string(data), "process exited") {
		t.Fatalf("log length %d: %q, %v", len(data), data, err)
	}
}

func TestStopReportsBookkeepingError(t *testing.T) {
	cfg := registeredTestService(t, "exec sleep 30")
	state, err := startServiceContext(context.Background(), cfg, make(chan processExitMsg, 1), 1, 1024)
	if err != nil {
		t.Fatal(err)
	}
	cfg.registry.mu.Lock()
	cfg.registry.path = cfg.WorkDir
	cfg.registry.mu.Unlock()
	if err := state.process.stop(); err == nil {
		t.Fatal("failed registry removal was silently ignored")
	}
}

func TestLogDirectoryCannotBeSharedThroughAlias(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	first, err := lockLogDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	if second, err := lockLogDirectory(alias); err == nil {
		_ = second.Close()
		t.Fatal("shared registry not protected")
	}
	writeStackConfig(t, dir, "[stack]\nlog_dir='alias'\n[[service]]\nkey='app'\nlog_file='stack.toml'\ncommand=['true']\n")
	if _, err := loadConfig(dir); err == nil {
		t.Fatal("symlink alias bypassed log collision check")
	}
}

func TestPrepareLogsRejectsLinkedFilesBeforeRotation(t *testing.T) {
	dir := t.TempDir()
	first, linked := filepath.Join(dir, "app.log"), filepath.Join(dir, "linked")
	if err := os.WriteFile(first, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(first, linked); err != nil {
		t.Fatal(err)
	}
	if err := prepareLogs([]serviceConfig{{LogFile: first}, {LogFile: linked}}); err == nil {
		t.Fatal("linked log was accepted")
	}
	assertFileContents(t, first, "keep")
}

func TestShutdownLeavesInfoAndTextSelection(t *testing.T) {
	for _, msg := range []tea.Msg{tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}, tea.KeyMsg{Type: tea.KeyCtrlC}, shutdownMsg{}} {
		m := newFakeModel()
		m.showingInfo = true
		updated, _ := m.Update(msg)
		got := updated.(model)
		if got.showingInfo || !got.shuttingDown {
			t.Fatalf("shutdown obscured by info: %v", msg)
		}
		m.showingInfo = false
		m.selectingText, m.selectionView = true, "frozen"
		updated, _ = m.Update(msg)
		got = updated.(model)
		if got.selectingText || !got.shuttingDown || got.selectionView != "" {
			t.Fatalf("shutdown obscured by selection: %v", msg)
		}
	}
}

func TestTickShowsStartupLogsAndCompactFailure(t *testing.T) {
	cfg := testBootService(t.TempDir(), "app", "")
	if err := os.WriteFile(cfg.LogFile, []byte("warming up"), 0600); err != nil {
		t.Fatal(err)
	}
	state := &serviceState{config: cfg, starting: true}
	m := testSupervisorModel(map[string]*serviceState{"app": state}, []string{"app"})
	m.width, m.height = 50, 10
	m.tick(time.Now())
	if !strings.Contains(m.View(), "warming up") {
		t.Fatalf("missing startup logs: %s", m.View())
	}
	state.starting = false
	state.exitErr = errors.New("dependency db failed")
	m.refreshSelectedLog()
	if !strings.Contains(m.View(), state.exitErr.Error()) {
		t.Fatalf("missing error: %s", m.View())
	}
}

func TestComposeReadinessKeepsLastCompletedObservation(t *testing.T) {
	cfg := serviceConfig{Key: "db", ComposeServices: []string{"db"}, ReadinessTimeout: 850 * time.Millisecond, WorkDir: t.TempDir(),
		ComposeCommand: []string{"sh", "-c", `if test -f seen; then sleep 5; fi; touch seen; echo '{"Service":"db","State":"running","Health":"starting"}'`}}
	if err := waitForServiceReadiness(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

func TestFailedComposeStartNeedsReadinessAndExplicitRestart(t *testing.T) {
	cfg := serviceConfig{Key: "db", ComposeServices: []string{"db"}, WorkDir: t.TempDir(),
		ComposeCommand: []string{"sh", "-c", `case "$*" in *restart*) touch restarted;; *) echo '{"Service":"db","State":"running"}';; esac`}}
	state := failedServiceState(cfg, errors.New("failed startup"))
	m := testSupervisorModel(map[string]*serviceState{"db": state}, []string{"db"})
	if checks := healthCheckCmd(m.runtimeCtx, m.operations, m.services)().(healthCheckMsg); len(checks.results) != 0 {
		t.Fatal("status check can bypass readiness")
	}
	cmd := m.handleKey("r")
	m.applyRestartResult(cmd().(restartResultMsg))
	if _, err := os.Stat(filepath.Join(cfg.WorkDir, "restarted")); err != nil || !state.running {
		t.Fatalf("restart did not cycle containers: %v, %v", err, state.exitErr)
	}
}

func TestDeadHandleIsRetiredEvenWhenCleanupFails(t *testing.T) {
	for _, manual := range []bool{true, false} {
		process := &serviceProcess{pid: 42, exited: make(chan struct{}), cleanupErr: errors.New("registry unavailable")}
		process.stopped.Store(true)
		close(process.exited)
		state := &serviceState{config: serviceConfig{Key: "app", AutoRestart: true}, running: true, process: process, pid: process.pid, generation: 1}
		m := testSupervisorModel(map[string]*serviceState{"app": state}, []string{"app"})
		var cmd tea.Cmd
		if manual {
			cmd = m.restart(state)
		} else {
			state.restarting = true
			cmd = stopServiceCmd(m.operations, "app", process, 1)
		}
		m.applyProcessExit(processExitMsg{key: "app", pid: process.pid, generation: 1})
		m.handleMessage(cmd())
		if state.running || state.exitErr == nil || state.process != nil || state.pid != 0 || state.nextRestartAt.IsZero() {
			t.Fatalf("manual=%t: failed cleanup left %+v", manual, state)
		}
	}
}

func TestLinkedConfigTargetIsProtected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "actual.toml"), []byte("[[service]]\nkey='app'\nlog_file='../../actual.toml'\ncommand=['true']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("actual.toml", filepath.Join(dir, configFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(dir); err == nil {
		t.Fatal("log could replace the config target")
	}
}

func TestComposeStatusIncludesStoppedReplicasButNotOneOffJobs(t *testing.T) {
	cfg := serviceConfig{ComposeServices: []string{"app"}, ComposeCommand: []string{"sh", "-c", `
 case "$*" in *--all*) ;; *) exit 2;; esac
 echo '[{"Service":"app","State":"running"},{"Service":"app","State":"exited","Labels":"com.docker.compose.oneoff=True"},{"Service":"app","State":"exited","Labels":{"com.docker.compose.oneoff":"true"}},{"Service":"app","State":"exited","Labels":"com.docker.compose.oneoff=False"}]'
 `}}
	rows, err := readComposeStatusesContext(context.Background(), cfg)
	if err != nil || len(rows) != 2 || !composeServicesFailed(cfg, rows) || composeServicesRunning(cfg, rows) {
		t.Fatalf("reported replicas = %+v, err=%v", rows, err)
	}
}

func TestLogAliasCannotRotateLockOnFirstLaunch(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(".", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	writeStackConfig(t, dir, "[[service]]\nkey='app'\nlog_file='../../alias/.tmp/dev-stack/stack.pid'\ncommand=['true']\n")
	if _, err := loadConfig(dir); err == nil {
		t.Fatal("log could replace the lock through a missing directory")
	}
}

func TestFirstLaunchRechecksDanglingDirectoryAliases(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(".tmp/dev-stack", filepath.Join(dir, "logs")); err != nil {
		t.Fatal(err)
	}
	writeStackConfig(t, dir, "[[service]]\nkey='app'\nlog_file='../../logs/stack.pid'\ncommand=['true']\n")
	cfg, err := loadConfig(dir)
	if err == nil {
		err = cfg.prepareDirectories()
	}
	if err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("first-launch alias error = %v", err)
	}
}

func TestRegistryRejectsAliasesToAnotherStack(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "other.json")
	if err := os.WriteFile(source, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]func(string, string) error{"symlink": os.Symlink, "hardlink": os.Link} {
		path := filepath.Join(dir, name)
		if err := link(source, path); err != nil {
			t.Fatal(err)
		}
		if _, err := openProcessRegistry(path); err == nil {
			t.Fatalf("registry accepted %s", name)
		}
	}
}
