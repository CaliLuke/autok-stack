package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	tea "github.com/charmbracelet/bubbletea"
)

var version = "dev"

func main() {
	if len(os.Args) >= 4 && os.Args[1] == serviceWrapperArg {
		os.Exit(runServiceWrapper(os.Args[3:]))
	}

	showVersion := flag.Bool("version", false, "Print the stack version and exit")
	flag.Usage = func() {
		_, _ = fmt.Fprintln(flag.CommandLine.Output(), "Usage: stack [--version] [--help]")
		_, _ = fmt.Fprintln(flag.CommandLine.Output(), "\nRun from a repository with stack.toml, or set STACK_DEFAULT_DIR.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Printf("stack %s\n", version)
		return
	}
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}

	os.Exit(runStack())
}

// Return through the deferred lock and signal cleanup on every error path.
func runStack() int {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to determine cwd: %v\n", err)
		return 1
	}

	cfg, err := loadConfig(cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	maxLogBytes, err := parseMaxLogBytes()
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid MAX_LOG_BYTES: %v\n", err)
		return 1
	}

	for _, tool := range cfg.requiredTools {
		if _, err := exec.LookPath(tool); err != nil {
			fmt.Fprintf(os.Stderr, "%s is required but was not found in PATH\n", tool)
			return 1
		}
	}

	if err := cfg.prepareDirectories(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to prepare stack directories: %v\n", err)
		return 1
	}

	releaseLock, err := acquireSingletonLock(cfg.rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer releaseLock()
	logLock, err := lockLogDirectory(cfg.logDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = logLock.Close() }()

	registry, err := openProcessRegistry(filepath.Join(cfg.logDir, "processes.json"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to open process registry: %v\n", err)
		return 1
	}
	warnings, err := registry.reapStale()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to recover stale processes: %v\n", err)
		return 1
	}
	for _, warning := range warnings {
		fmt.Fprintf(os.Stderr, "stack recovery warning: %s\n", warning)
	}

	if err := prepareLogs(cfg.services); err != nil {
		fmt.Fprintf(os.Stderr, "failed to prepare logs: %v\n", err)
		return 1
	}

	exitCh := make(chan processExitMsg, len(cfg.services)*2)
	for i := range cfg.services {
		cfg.services[i].ComposeCommand = cfg.composeCommand
		cfg.services[i].registry = registry
	}
	runtimeCtx, cancelRuntime := context.WithCancel(context.Background())
	operations := newOperationTracker()
	services, order, bootResults, bootDone := beginBootServices(runtimeCtx, operations, cfg.services, exitCh, maxLogBytes)

	m := model{
		rootDir:       cfg.rootDir,
		logDir:        cfg.logDir,
		title:         cfg.title,
		maxLogBytes:   maxLogBytes,
		services:      services,
		order:         order,
		exitCh:        exitCh,
		styles:        newStyles(),
		runtimeCtx:    runtimeCtx,
		cancel:        cancelRuntime,
		operations:    operations,
		bootResults:   bootResults,
		bootRemaining: len(cfg.services),
		bootDone:      bootDone,
	}

	// Keep signals captured through the fallback cleanup below: once the TUI
	// has exited, a second Ctrl-C or a closed terminal must not kill the
	// supervisor halfway through stopping services. Sends then become no-ops.
	program, stopSignals := startProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	defer stopSignals()

	finalModel, err := program.Run()
	cancelRuntime()
	<-bootDone
	operations.drain()
	fm, _ := finalModel.(model)
	shutdownErr := errors.Join(finishShutdown(beginShutdownServices(services, order, operations.snapshot())), fm.shutdownErr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stack terminal failed: %v\n", err)
	}
	if shutdownErr != nil {
		fmt.Fprintf(os.Stderr, "failed to stop services cleanly: %v\n", shutdownErr)
	}
	switch {
	case err != nil || shutdownErr != nil:
		return 1
	case fm.interrupted:
		return 130
	case fm.anyExited:
		return 1
	default:
		return 0
	}
}

// startProgram builds the dashboard program with the supervisor owning signal
// handling: Bubble Tea's own handler would turn SIGTERM into an immediate quit
// that skips the visible shutdown. Call the returned function to stop
// forwarding signals.
func startProgram(m tea.Model, options ...tea.ProgramOption) (*tea.Program, func()) {
	program := tea.NewProgram(m, append(options, tea.WithoutSignalHandler())...)
	return program, forwardShutdownSignals(program.Send)
}

// shutdownSignals request the graceful, visible shutdown. SIGHUP is included
// so closing the terminal stops services instead of killing the supervisor
// outright and leaving them running on their ports.
var shutdownSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// forwardShutdownSignals delivers each shutdown signal to send as a
// shutdownMsg until the returned stop function is called.
func forwardShutdownSignals(send func(tea.Msg)) func() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, shutdownSignals...)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-signals:
				send(shutdownMsg{})
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(signals)
		close(done)
	}
}
