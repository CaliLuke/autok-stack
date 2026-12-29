package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const configFileName = "stack.toml"
const defaultDirEnv = "STACK_DEFAULT_DIR"

// fileConfig mirrors the TOML layout. Paths are relative to the directory
// containing stack.toml unless they're already absolute.
type fileConfig struct {
	Stack    stackBlock     `toml:"stack"`
	Services []serviceBlock `toml:"service"`
}

type stackBlock struct {
	Title          string   `toml:"title"`
	LogDir         string   `toml:"log_dir"`
	RequiredTools  []string `toml:"required_tools"`
	ComposeCommand []string `toml:"compose_command"`
	// CleanupPatterns is retained only so unsafe legacy configurations fail
	// loudly instead of silently reverting to broad process-name matching.
	CleanupPatterns []string `toml:"cleanup_patterns"`
}

type serviceBlock struct {
	Key              string            `toml:"key"`
	Name             string            `toml:"name"`
	DependsOn        []string          `toml:"depends_on"`
	Ports            []string          `toml:"ports"`
	WorkDir          string            `toml:"work_dir"`
	LogFile          string            `toml:"log_file"`
	Command          []string          `toml:"command"`
	Env              map[string]string `toml:"env"`
	ComposeFile      string            `toml:"compose_file"`
	ComposeServices  []string          `toml:"compose_services"`
	AutoRestart      bool              `toml:"auto_restart"`
	Autostart        *bool             `toml:"autostart"`
	ReadinessTimeout string            `toml:"readiness_timeout"`
	ReadyURL         string            `toml:"ready_url"`
	LiveURL          string            `toml:"live_url"`
}

type loadedConfig struct {
	rootDir        string
	title          string
	logDir         string
	requiredTools  []string
	composeCommand []string
	services       []serviceConfig
}

// findConfigFile walks up from start until it finds a stack.toml or hits the
// filesystem root. Returns the absolute path of the file.
func findConfigFile(start string) (string, error) {
	if path, err := findConfigFileUpward(start); path != "" || err != nil {
		return path, err
	}
	if fallback := os.Getenv(defaultDirEnv); fallback != "" {
		if path, err := findConfigFileUpward(fallback); path != "" || err != nil {
			return path, err
		}
		return "", fmt.Errorf("no %s found in %s or any parent directory, and %s=%s did not contain one", configFileName, start, defaultDirEnv, fallback)
	}
	return "", fmt.Errorf("no %s found in %s or any parent directory", configFileName, start)
}

// An empty result means no config exists. Do not launch a different project
// from a parent or STACK_DEFAULT_DIR when the local config is inaccessible.
func findConfigFileUpward(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		candidate := filepath.Join(dir, configFileName)
		info, err := os.Lstat(candidate)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				info, err = os.Stat(candidate)
				if err != nil {
					return "", err
				}
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("%s is not a regular file", candidate)
			}
			return candidate, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

func loadConfig(start string) (*loadedConfig, error) {
	path, err := findConfigFile(start)
	if err != nil {
		return nil, err
	}
	rootDir := filepath.Dir(path)

	var raw fileConfig
	metadata, err := toml.DecodeFile(path, &raw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if unknown := metadata.Undecoded(); len(unknown) > 0 {
		return nil, fmt.Errorf("%s: unknown setting %s", path, unknown[0])
	}

	if len(raw.Services) == 0 {
		return nil, fmt.Errorf("%s declares no [[service]] blocks", path)
	}

	title := raw.Stack.Title
	if title == "" {
		title = "STACK"
	}

	logDir := raw.Stack.LogDir
	if logDir == "" {
		logDir = filepath.Join(".tmp", "dev-stack")
	}
	logDir = resolvePath(rootDir, logDir)

	if len(raw.Stack.CleanupPatterns) > 0 {
		return nil, fmt.Errorf("cleanup_patterns is no longer supported; stack now reclaims only token-verified process groups")
	}

	composeCommand := raw.Stack.ComposeCommand
	if len(composeCommand) == 0 {
		composeCommand = []string{"podman", "compose"}
	} else if strings.TrimSpace(composeCommand[0]) == "" {
		return nil, errors.New("compose_command requires an executable")
	} else if looksLikeRelativePath(composeCommand[0]) {
		composeCommand[0] = resolvePath(rootDir, composeCommand[0])
	}

	services := make([]serviceConfig, 0, len(raw.Services))
	seenKeys := make(map[string]struct{}, len(raw.Services))
	for i, s := range raw.Services {
		cfg, err := buildServiceConfig(rootDir, logDir, s)
		if err != nil {
			return nil, fmt.Errorf("service[%d]: %w", i, err)
		}
		if _, dup := seenKeys[cfg.Key]; dup {
			return nil, fmt.Errorf("service[%d]: duplicate key %q", i, cfg.Key)
		}
		seenKeys[cfg.Key] = struct{}{}
		services = append(services, cfg)
	}
	if err := validateLogPaths(rootDir, logDir, services); err != nil {
		return nil, err
	}
	if err := validateServiceDependencies(services); err != nil {
		return nil, fmt.Errorf("invalid service dependencies: %w", err)
	}

	if err := validatePortConfig(services); err != nil {
		return nil, err
	}

	return &loadedConfig{
		rootDir:        rootDir,
		title:          title,
		logDir:         logDir,
		requiredTools:  raw.Stack.RequiredTools,
		composeCommand: composeCommand,
		services:       services,
	}, nil
}

func buildServiceConfig(rootDir, logDir string, s serviceBlock) (serviceConfig, error) {
	if strings.TrimSpace(s.Key) == "" {
		return serviceConfig{}, errors.New("missing key")
	}
	if s.Name == "" {
		s.Name = s.Key
	}

	isCompose := len(s.ComposeServices) > 0
	if len(s.Command) > 0 && (isCompose || s.ComposeFile != "") {
		return serviceConfig{}, fmt.Errorf("%s: command cannot be combined with compose_file or compose_services", s.Key)
	}
	if isCompose && s.ComposeFile == "" {
		return serviceConfig{}, fmt.Errorf("%s: compose_services requires compose_file", s.Key)
	}
	for _, service := range s.ComposeServices {
		if strings.TrimSpace(service) == "" || strings.HasPrefix(service, "-") {
			return serviceConfig{}, fmt.Errorf("%s: invalid compose service %q", s.Key, service)
		}
	}
	if !isCompose && (len(s.Command) == 0 || strings.TrimSpace(s.Command[0]) == "") {
		return serviceConfig{}, fmt.Errorf("%s: command is required (or set compose_services)", s.Key)
	}

	workDir := rootDir
	if s.WorkDir != "" {
		workDir = resolvePath(rootDir, s.WorkDir)
	}

	logFile := s.LogFile
	if logFile == "" {
		logFile = s.Key + ".log"
	}
	if !filepath.IsAbs(logFile) {
		logFile = filepath.Join(logDir, logFile)
	} else {
		logFile = filepath.Clean(logFile)
	}

	command := slices.Clone(s.Command)
	// Bare executable names stay on PATH. Service scripts run from work_dir.
	if len(command) > 0 && looksLikeRelativePath(command[0]) {
		command[0] = resolvePath(workDir, command[0])
	}

	composeFile := s.ComposeFile
	if composeFile != "" {
		composeFile = resolvePath(rootDir, composeFile)
	}

	var readiness time.Duration
	if s.ReadinessTimeout != "" {
		d, err := time.ParseDuration(s.ReadinessTimeout)
		if err != nil {
			return serviceConfig{}, fmt.Errorf("%s: invalid readiness_timeout: %w", s.Key, err)
		}
		if d <= 0 {
			return serviceConfig{}, fmt.Errorf("%s: readiness_timeout must be greater than zero", s.Key)
		}
		readiness = d
	}
	if err := validateHealthURL("ready_url", portReference.ReplaceAllString(s.ReadyURL, "12345")); err != nil {
		return serviceConfig{}, fmt.Errorf("%s: %w", s.Key, err)
	}
	if err := validateHealthURL("live_url", portReference.ReplaceAllString(s.LiveURL, "12345")); err != nil {
		return serviceConfig{}, fmt.Errorf("%s: %w", s.Key, err)
	}

	return serviceConfig{
		Key:              s.Key,
		Name:             s.Name,
		DependsOn:        append([]string(nil), s.DependsOn...),
		Ports:            s.Ports,
		WorkDir:          workDir,
		LogFile:          logFile,
		Command:          command,
		Env:              s.Env,
		ComposeFile:      composeFile,
		ComposeServices:  s.ComposeServices,
		AutoRestart:      s.AutoRestart,
		ManualStart:      s.Autostart != nil && !*s.Autostart,
		ReadinessTimeout: readiness,
		ReadyURL:         s.ReadyURL,
		LiveURL:          s.LiveURL,
	}, nil
}

func validateServiceDependencies(services []serviceConfig) error {
	byKey := make(map[string]serviceConfig, len(services))
	for _, service := range services {
		byKey[service.Key] = service
	}

	for _, service := range services {
		seen := make(map[string]struct{}, len(service.DependsOn))
		for _, dependency := range service.DependsOn {
			if dependency == service.Key {
				return fmt.Errorf("%s cannot depend on itself", service.Key)
			}
			if _, ok := byKey[dependency]; !ok {
				return fmt.Errorf("%s depends on unknown service %q", service.Key, dependency)
			}
			if _, duplicate := seen[dependency]; duplicate {
				return fmt.Errorf("%s lists dependency %q more than once", service.Key, dependency)
			}
			seen[dependency] = struct{}{}
		}
	}

	const (
		unvisited = iota
		visiting
		visited
	)
	marks := make(map[string]int, len(services))
	path := make([]string, 0, len(services))
	var visit func(string) error
	visit = func(key string) error {
		switch marks[key] {
		case visiting:
			return fmt.Errorf("dependency cycle: %s -> %s", strings.Join(path[slices.Index(path, key):], " -> "), key)
		case visited:
			return nil
		}

		marks[key] = visiting
		path = append(path, key)
		for _, dependency := range byKey[key].DependsOn {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		marks[key] = visited
		return nil
	}

	for _, service := range services {
		if err := visit(service.Key); err != nil {
			return err
		}
	}
	return nil
}

func validateHealthURL(field, rawURL string) error {
	if rawURL == "" {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("%s must be an absolute HTTP(S) URL", field)
	}
	if port := parsed.Port(); port != "" || strings.HasSuffix(parsed.Host, ":") {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return fmt.Errorf("%s has invalid TCP port %q", field, port)
		}
	}
	return nil
}

func resolvePath(rootDir, p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
		}
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(rootDir, p)
}

func looksLikeRelativePath(s string) bool {
	return filepath.IsAbs(s) || s == "~" || strings.HasPrefix(s, "~/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../")
}

// Compare paths through directory aliases before opening or rotating any log.
func logPathKey(path string) string {
	// The lock and log directories may not exist on the first launch.
	dir, tail := filepath.Dir(path), filepath.Base(path)
	for {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return strings.ToLower(filepath.Join(resolved, tail))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return strings.ToLower(filepath.Clean(path))
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		dir = parent
	}
}

func validateLogPaths(rootDir, logDir string, services []serviceConfig) error {
	path := filepath.Join(rootDir, configFileName)
	// Each service owns its log: two capped writers on one file would trim and
	// rotate each other's output. Compare case-insensitively (macOS default
	// filesystems) and include each log's rotation target and stack's own files.
	logOwners := map[string]string{
		logPathKey(path): configFileName,
		logPathKey(filepath.Join(logDir, "processes.json")):                  "the process registry",
		logPathKey(filepath.Join(rootDir, ".tmp", "dev-stack", "stack.pid")): "the stack lock",
	}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		resolved := logPathKey(target)
		if owner := logOwners[resolved]; owner != "" && owner != configFileName {
			return fmt.Errorf("%s collides with %s", configFileName, owner)
		}
		logOwners[resolved] = configFileName
	}

	for i, cfg := range services {
		for _, path := range []string{cfg.LogFile, cfg.LogFile + ".previous"} {
			if owner, shared := logOwners[logPathKey(path)]; shared {
				return fmt.Errorf("service[%d]: %s log_file %s collides with %s", i, cfg.Key, cfg.LogFile, owner)
			}
		}
		logOwners[logPathKey(cfg.LogFile)] = cfg.Key
		logOwners[logPathKey(cfg.LogFile+".previous")] = cfg.Key + " (rotated log)"
	}
	return nil
}

// A dangling directory alias can become valid as Stack creates its first
// session directories. Recheck the paths before opening the lock or registry.
func (cfg *loadedConfig) prepareDirectories() error {
	for _, dir := range []string{cfg.logDir, filepath.Join(cfg.rootDir, ".tmp", "dev-stack")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	return validateLogPaths(cfg.rootDir, cfg.logDir, cfg.services)
}
