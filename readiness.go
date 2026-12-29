package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Startup and restart use a single deadline for Compose status, HTTP, TCP,
// and poll delays. A running container still in its healthcheck start period
// may pass at the deadline, but only if its endpoint also passed a probe.
func waitForServiceReadiness(parent context.Context, cfg serviceConfig) error {
	timeout := cfg.ReadinessTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
		if cfg.isComposeService() {
			timeout = composeReadyTimeout
		}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	interval := 100 * time.Millisecond
	switch {
	case cfg.isComposeService():
		interval = 500 * time.Millisecond
	case cfg.ReadyURL != "":
		interval = 250 * time.Millisecond
	}
	var lastErr error
	allowStarting := false
	for ctx.Err() == nil {
		var probeErr error
		starting := false
		if cfg.isComposeService() {
			statuses, err := readComposeStatusesContext(ctx, cfg)
			switch {
			case err != nil:
				probeErr = err
			case composeServicesFailed(cfg, statuses):
				return fmt.Errorf("compose services failed: %s", singleLine(composeStatusSummary(cfg, statuses)))
			case !composeServicesRunning(cfg, statuses):
				probeErr = fmt.Errorf("compose services not running: %s", singleLine(composeStatusSummary(cfg, statuses)))
			default:
				starting = !composeServicesReady(cfg, statuses)
			}
		}
		if probeErr == nil {
			probeErr = checkReadyEndpoint(ctx, cfg)
			if probeErr == nil && ctx.Err() == nil && !starting {
				return nil
			}
		}
		// A canceled poll is not a new observation. Preserve only the last
		// completed combined status and endpoint check.
		if ctx.Err() != nil {
			break
		}
		lastErr = probeErr
		allowStarting = starting && probeErr == nil
		select {
		case <-ctx.Done():
		case <-time.After(interval):
		}
	}
	if err := parent.Err(); err != nil {
		return err
	}
	if lastErr == nil {
		if allowStarting {
			return nil
		}
		lastErr = ctx.Err()
	}
	target := cfg.Key
	if cfg.ReadyURL == "" && len(cfg.Ports) > 0 {
		target = "ports " + strings.Join(cfg.Ports, ", ")
	}
	return fmt.Errorf("%s did not become ready within %s: %w", target, timeout, lastErr)
}

// A URL is authoritative. Otherwise all declared ports must be reachable
// during the same poll, even if a listener disappeared after an earlier one.
func checkReadyEndpoint(ctx context.Context, cfg serviceConfig) error {
	if cfg.ReadyURL != "" {
		return checkHealthURLContext(ctx, cfg.ReadyURL)
	}
	dialer := net.Dialer{Timeout: 250 * time.Millisecond}
	for _, port := range cfg.Ports {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			return err
		}
		_ = conn.Close()
	}
	return nil
}

// Only HTTP 200 counts as a successful health check.
func checkHealthURLContext(ctx context.Context, rawURL string) error {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s", rawURL, response.Status)
	}
	return nil
}

// checkServiceHealthOnce is the steady-state liveness probe. Only an explicit
// live_url can fail it: readiness endpoints and ports legitimately go away
// while a dev server rebuilds, and treating that as death would kill a
// hot-reloader whenever a compile error lasts a few seconds. Without
// live_url, process exit (or container state) is the liveness signal.
func checkServiceHealthOnce(ctx context.Context, cfg serviceConfig) error {
	if cfg.LiveURL == "" {
		return nil
	}
	return checkHealthURLContext(ctx, cfg.LiveURL)
}
