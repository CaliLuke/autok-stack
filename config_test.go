package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadConfigDefaultsComposeCommand(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `
[stack]
required_tools = ["go", "podman"]

[[service]]
key = "db"
compose_file = "docker-compose.yml"
compose_services = ["postgres"]
`)
	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"podman", "compose"}
	if !reflect.DeepEqual(cfg.composeCommand, want) {
		t.Fatalf("composeCommand = %#v, want %#v", cfg.composeCommand, want)
	}
}

func TestLoadConfigRejectsUnsafeCleanupPatterns(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `
[stack]
cleanup_patterns = ["scripts/dev.sh"]

[[service]]
key = "app"
command = ["echo", "ok"]
`)
	_, err := loadConfig(dir)
	if err == nil || !strings.Contains(err.Error(), "no longer supported") {
		t.Fatalf("cleanup_patterns error = %v", err)
	}
}

func TestLoadConfigAcceptsComposeCommandOverride(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `
[stack]
required_tools = ["go", "docker"]
compose_command = ["docker", "compose"]

[[service]]
key = "db"
compose_file = "docker-compose.yml"
compose_services = ["postgres"]
`)
	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"docker", "compose"}
	if !reflect.DeepEqual(cfg.composeCommand, want) {
		t.Fatalf("composeCommand = %#v, want %#v", cfg.composeCommand, want)
	}
}

func TestFindConfigFileUsesDefaultDirWhenStartHasNoConfig(t *testing.T) {
	dir := t.TempDir()
	fallback := filepath.Join(dir, "fallback")
	other := filepath.Join(dir, "other")
	if err := os.MkdirAll(fallback, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStackConfig(t, fallback, `
[stack]

[[service]]
key = "app"
command = ["echo", "ok"]
`)
	t.Setenv(defaultDirEnv, fallback)

	got, err := findConfigFile(other)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(fallback, configFileName)
	if got != want {
		t.Fatalf("findConfigFile() = %q, want %q", got, want)
	}
}

func TestFindConfigFilePrefersNearestConfigOverDefaultDir(t *testing.T) {
	dir := t.TempDir()
	fallback := filepath.Join(dir, "fallback")
	project := filepath.Join(dir, "project")
	nested := filepath.Join(project, "nested")
	for _, path := range []string{fallback, nested} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeStackConfig(t, fallback, `
[stack]

[[service]]
key = "fallback"
command = ["echo", "fallback"]
`)
	writeStackConfig(t, project, `
[stack]

[[service]]
key = "project"
command = ["echo", "project"]
`)
	t.Setenv(defaultDirEnv, fallback)

	got, err := findConfigFile(nested)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(project, configFileName)
	if got != want {
		t.Fatalf("findConfigFile() = %q, want %q", got, want)
	}
}

func TestLoadConfigRejectsUnknownDependency(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `
[[service]]
key = "app"
command = ["echo", "ok"]
depends_on = ["missing"]
`)

	if _, err := loadConfig(dir); err == nil {
		t.Fatal("expected unknown dependency rejection")
	}
}

func TestLoadConfigRejectsDependencyCycle(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `
[[service]]
key = "api"
command = ["echo", "api"]
depends_on = ["db"]

[[service]]
key = "db"
command = ["echo", "db"]
depends_on = ["api"]
`)

	if _, err := loadConfig(dir); err == nil {
		t.Fatal("expected dependency cycle rejection")
	}
}

func TestBuildServiceConfigExpandsHomeCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := buildServiceConfig(t.TempDir(), t.TempDir(), serviceBlock{
		Key:     "tool",
		Command: []string{"~/bin/tool", "--flag"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "bin", "tool")
	if cfg.Command[0] != want {
		t.Fatalf("command path = %q, want %q", cfg.Command[0], want)
	}
}

func TestBuildServiceConfigKeepsBareDotCommandOnPath(t *testing.T) {
	cfg, err := buildServiceConfig(t.TempDir(), t.TempDir(), serviceBlock{
		Key:     "tool",
		Command: []string{"tool.dev"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Command[0] != "tool.dev" {
		t.Fatalf("bare command was rewritten: %q", cfg.Command[0])
	}
}

func TestBuildServiceConfigRejectsNonPositiveReadinessTimeout(t *testing.T) {
	for _, timeout := range []string{"0s", "-1s"} {
		t.Run(strings.ReplaceAll(timeout, "-", "negative-"), func(t *testing.T) {
			_, err := buildServiceConfig(t.TempDir(), t.TempDir(), serviceBlock{
				Key:              "app",
				Command:          []string{"app"},
				ReadinessTimeout: timeout,
			})
			if err == nil {
				t.Fatalf("expected %s to be rejected", timeout)
			}
		})
	}
}

func writeStackConfig(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigPortEnvironmentReferences(t *testing.T) {
	root := t.TempDir()
	text := `[[service]]
key = "server"
ports = ["8000"]
command = ["server", "--port", "{{port}}"]
ready_url = "http://localhost:{{port}}/ready"
env = { API_PORT = "{{port}}" }
[[service]]
key = "client"
command = ["client"]
env = { API_URL = "http://localhost:{{port:server:8000}}" }
`
	if err := os.WriteFile(filepath.Join(root, "stack.toml"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.services[0].Env["API_PORT"] != "{{port}}" || cfg.services[1].Env["API_URL"] != "http://localhost:{{port:server:8000}}" {
		t.Fatal("port templates were not preserved")
	}
}

func TestInvalidNearestConfigDoesNotLaunchFallback(t *testing.T) {
	project, fallback := t.TempDir(), t.TempDir()
	writeStackConfig(t, fallback, "[[service]]\nkey='other'\ncommand=['app']")
	t.Setenv(defaultDirEnv, fallback)
	if err := os.Symlink("missing", filepath.Join(project, configFileName)); err != nil {
		t.Fatal(err)
	}
	if path, err := findConfigFile(project); err == nil || !strings.Contains(err.Error(), project) {
		t.Fatalf("broken project config resolved to %q with %v", path, err)
	}
}

func TestRejectsAmbiguousOrInvalidServiceSettings(t *testing.T) {
	for _, tc := range []struct{ setting, want string }{
		{"command=['app']\nauto_start=false", "auto_start"},
		{"command=['app']\ncompose_file='project.yml'\ncompose_services=['db']", "cannot be combined"},
		{"command=['']", "command"},
		{"compose_file='project.yml'\ncompose_services=['--help']", "invalid compose service"},
		{"command=['app']\nready_url='http://:8080/'", "ready_url"},
		{"command=['app']\nlive_url='http://localhost:65536/'", "live_url"},
		{"command=['app']\nlive_url='http://localhost:/'", "live_url"},
		{"command=['app']\nlog_file='../../stack.toml'", "log_file"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			dir := t.TempDir()
			writeStackConfig(t, dir, "[[service]]\nkey='app'\n"+tc.setting)
			if _, err := loadConfig(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestAbsoluteLogPathCannotAliasAnotherLog(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `[[service]]
key='one'
command=['app']
[[service]]
key='two'
command=['app']
log_file='`+dir+`/.tmp/dev-stack/./one.log.previous'
`)
	if _, err := loadConfig(dir); err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("log alias accepted: %v", err)
	}
}

func TestComposeExecutableResolvesAtProjectRoot(t *testing.T) {
	dir := t.TempDir()
	writeStackConfig(t, dir, `[stack]
compose_command = ["./bin/compose", "-p", "test"]
[[service]]
key = "db"
work_dir = "backend"
compose_file = "backend/compose.yml"
compose_services = ["db"]
`)
	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.composeCommand[0] != filepath.Join(dir, "bin/compose") {
		t.Fatalf("wrong compose executable: %v", cfg.composeCommand)
	}
}
