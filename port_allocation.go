package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// A plan belongs to one stack session. Allocate all endpoints before launching
// any process, including consumers that start before their providers.
type portPlan struct {
	mu          sync.Mutex
	initialized bool
	originals   map[string]serviceConfig
	order       []string
	assigned    map[string][]string
	declared    map[string]bool
}

func newPortPlan(configs []serviceConfig) *portPlan {
	p := &portPlan{originals: map[string]serviceConfig{}, assigned: map[string][]string{}, declared: map[string]bool{}}
	for _, cfg := range configs {
		cfg.portPlan = nil
		p.originals[cfg.Key] = cfg
		p.order = append(p.order, cfg.Key)
		p.assigned[cfg.Key] = slices.Clone(cfg.Ports)
		for _, port := range cfg.Ports {
			p.declared[port] = true
		}
	}
	return p
}

func (p *portPlan) prepare(ctx context.Context, key string) (serviceConfig, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return serviceConfig{}, err
	}
	var err error
	if !p.initialized {
		for _, service := range p.order {
			// An allocation failure affects only its own branch. Other services
			// retry their allocations when their own launches begin.
			if allocationErr := p.allocate(ctx, service); service == key {
				err = allocationErr
			}
		}
		p.initialized = ctx.Err() == nil
	} else {
		err = p.allocate(ctx, key)
	}
	if err != nil {
		return serviceConfig{}, err
	}
	if err := ctx.Err(); err != nil {
		return serviceConfig{}, err
	}
	return p.resolve(key)
}

func (p *portPlan) allocate(ctx context.Context, key string) error {
	cfg := p.originals[key]
	if cfg.isComposeService() || len(cfg.Ports) == 0 {
		return nil
	}
	// Publish all assignments together. A failed multi-port allocation must
	// not cause consumers to restart against a partially updated endpoint.
	assigned := slices.Clone(p.assigned[key])
	for i, port := range assigned {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := probePort(port)
		if errors.Is(err, syscall.EADDRINUSE) && cfg.registry != nil {
			probe := cfg
			probe.Ports = []string{port}
			var conflict *portContentionError
			if reclaimErr := ensurePortsAvailable(ctx, probe); reclaimErr == nil {
				err = probePort(port)
			} else if !errors.As(reclaimErr, &conflict) {
				return reclaimErr
			}
		}
		if err == nil && !p.usedByOther(key, port) {
			continue
		}
		if err != nil && !errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("inspect port %s: %w", port, err)
		}
		_, overridesPort := cfg.Env["PORT"]
		original := cfg.Ports[i]
		if (len(cfg.Ports) > 1 || overridesPort) && !hasPortBinding(cfg, original) {
			return fmt.Errorf("%s: port %s is occupied; bind it in command or env with {{port:%s}}", key, port, original)
		}
		replacement, err := p.nextFreePort(ctx, key, port, assigned)
		if err != nil {
			return err
		}
		assigned[i] = replacement
	}
	p.assigned[key] = assigned
	return nil
}

func (p *portPlan) nextFreePort(ctx context.Context, key, port string, assigned []string) (string, error) {
	number, _ := strconv.Atoi(port)
	for range 65535 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		number++
		if number > 65535 {
			number = 1024
		}
		candidate := strconv.Itoa(number)
		if p.declared[candidate] || slices.Contains(assigned, candidate) || p.usedByOther(key, candidate) {
			continue
		}
		if err := probePort(candidate); err != nil {
			if errors.Is(err, syscall.EADDRINUSE) {
				continue
			}
			return "", fmt.Errorf("inspect port %s: %w", candidate, err)
		}
		return candidate, nil
	}
	return "", fmt.Errorf("%s: no free TCP port for %s", key, port)
}

func (p *portPlan) usedByOther(key, port string) bool {
	for other, ports := range p.assigned {
		if other != key && slices.Contains(ports, port) {
			return true
		}
	}
	return false
}

// Bind wildcard addresses to catch listeners on any interface and either IP
// family. Probes close before exec: arbitrary programs cannot inherit listeners.
func probePort(port string) error {
	// On macOS a wildcard bind can coexist with a loopback-specific listener.
	// Probe both forms separately so SO_REUSEADDR cannot hide that conflict.
	for _, address := range []struct{ network, host string }{{"tcp4", ""}, {"tcp4", "127.0.0.1"}, {"tcp6", ""}, {"tcp6", "::1"}} {
		listener, err := net.Listen(address.network, net.JoinHostPort(address.host, port))
		if address.network == "tcp6" && (errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPROTONOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)) {
			continue
		}
		if err != nil {
			return err
		}
		_ = listener.Close()
	}
	return nil
}

var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var portReference = regexp.MustCompile(`\{\{port(?::[^{}]*)?\}\}`)

func (p *portPlan) expand(key, value string) (string, error) {
	var expandErr error
	result := portReference.ReplaceAllStringFunc(value, func(token string) string {
		parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(token, "{{"), "}}"), ":")
		service, port := key, ""
		switch len(parts) {
		case 1:
			if ports := p.originals[key].Ports; len(ports) > 0 {
				port = ports[0]
			}
		case 2:
			port = parts[1]
		case 3:
			service, port = parts[1], parts[2]
		default:
			expandErr = fmt.Errorf("invalid port reference %s", token)
			return token
		}
		original, ok := p.originals[service]
		if ok {
			if i := slices.Index(original.Ports, port); i >= 0 {
				return p.assigned[service][i]
			}
		}
		expandErr = fmt.Errorf("unknown port reference %s in service %s", token, key)
		return token
	})
	if strings.Contains(result, "{{port") && expandErr == nil {
		expandErr = fmt.Errorf("invalid port reference in %q", value)
	}
	return result, expandErr
}

func hasPortBinding(cfg serviceConfig, port string) bool {
	tokens := []string{"{{port:" + port + "}}", "{{port:" + cfg.Key + ":" + port + "}}"}
	if len(cfg.Ports) > 0 && cfg.Ports[0] == port {
		tokens = append(tokens, "{{port}}")
	}
	var values []string
	if len(cfg.Command) > 1 {
		values = slices.Clone(cfg.Command[1:])
	}
	for _, value := range cfg.Env {
		values = append(values, value)
	}
	for _, value := range values {
		for _, token := range tokens {
			if strings.Contains(value, token) {
				return true
			}
		}
	}
	return false
}

func (p *portPlan) resolve(key string) (serviceConfig, error) {
	cfg := p.originals[key]
	cfg.portPlan = p
	cfg.Ports = slices.Clone(p.assigned[key])
	cfg.Command = slices.Clone(cfg.Command)
	cfg.Env = maps.Clone(cfg.Env)
	if cfg.Env == nil {
		cfg.Env = map[string]string{}
	}
	// PORT is the conventional default for a single-port command service.
	if !cfg.isComposeService() && len(cfg.Ports) == 1 {
		if _, explicit := cfg.Env["PORT"]; !explicit {
			cfg.Env["PORT"] = cfg.Ports[0]
		}
	}
	for i := 1; i < len(cfg.Command); i++ {
		value, err := p.expand(key, cfg.Command[i])
		if err != nil {
			return cfg, err
		}
		cfg.Command[i] = value
	}
	for name, value := range cfg.Env {
		expanded, err := p.expand(key, value)
		if err != nil {
			return cfg, err
		}
		cfg.Env[name] = expanded
	}
	for _, field := range []*string{&cfg.ReadyURL, &cfg.LiveURL} {
		if *field == "" {
			continue
		}
		value, err := p.expand(key, *field)
		if err != nil {
			return cfg, err
		}
		// A literal loopback port follows reassignment even if the path or
		// query contains other references. A templated port is authoritative.
		original, err := url.Parse(*field)
		if err == nil && (strings.EqualFold(original.Hostname(), "localhost") || net.ParseIP(original.Hostname()).IsLoopback()) {
			if i := slices.Index(p.originals[key].Ports, original.Port()); i >= 0 && cfg.Ports[i] != original.Port() {
				parsed, err := url.Parse(value)
				if err != nil {
					return cfg, err
				}
				parsed.Host = net.JoinHostPort(parsed.Hostname(), cfg.Ports[i])
				value = parsed.String()
			}
		}
		*field = value
	}
	return cfg, nil
}

func (p *portPlan) changed(cfg serviceConfig) bool {
	if !p.mu.TryLock() {
		return false
	}
	defer p.mu.Unlock()
	next, err := p.resolve(cfg.Key)
	return err == nil && (!maps.Equal(cfg.Env, next.Env) || !slices.Equal(cfg.Command, next.Command) || cfg.ReadyURL != next.ReadyURL || cfg.LiveURL != next.LiveURL)
}

func serviceEnvironment(cfg serviceConfig) []string {
	env := os.Environ()
	for _, name := range slices.Sorted(maps.Keys(cfg.Env)) {
		env = append(env, name+"="+cfg.Env[name])
	}
	return env
}

func validatePortConfig(configs []serviceConfig) error {
	p := newPortPlan(configs)
	for _, cfg := range configs {
		if cfg.isComposeService() && (len(cfg.Env) > 0 || strings.Contains(cfg.ReadyURL+cfg.LiveURL, "{{port")) {
			return fmt.Errorf("%s: env and port references are supported only for command services", cfg.Key)
		}
		seen := map[string]bool{}
		for _, port := range cfg.Ports {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
				return fmt.Errorf("%s: invalid TCP port %q", cfg.Key, port)
			}
			if seen[port] {
				return fmt.Errorf("%s: duplicate port %s", cfg.Key, port)
			}
			seen[port] = true
		}
		for name, value := range cfg.Env {
			if !environmentName.MatchString(name) || strings.ContainsRune(value, 0) {
				return fmt.Errorf("%s: invalid environment entry %q", cfg.Key, name)
			}
		}
		if len(cfg.Command) > 0 && strings.Contains(cfg.Command[0], "{{port") {
			return fmt.Errorf("%s: port references are not supported in command[0]", cfg.Key)
		}
		resolved, err := p.resolve(cfg.Key)
		if err != nil {
			return err
		}
		if err := validateHealthURL("ready_url", resolved.ReadyURL); err != nil {
			return fmt.Errorf("%s: %w", cfg.Key, err)
		}
		if err := validateHealthURL("live_url", resolved.LiveURL); err != nil {
			return fmt.Errorf("%s: %w", cfg.Key, err)
		}
	}
	return nil
}
