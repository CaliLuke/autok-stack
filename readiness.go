package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// waitForReadiness blocks until the configured health URL returns 200 or every
// declared port accepts a TCP connection. A URL is authoritative when present.
func waitForReadiness(cfg serviceConfig) error {
	return waitForReadinessContext(context.Background(), cfg)
}

func waitForReadinessContext(ctx context.Context, cfg serviceConfig) error {
	timeout := cfg.ReadinessTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return waitForReadinessUntil(ctx, cfg, time.Now().Add(timeout), timeout)
}

// waitForReadinessUntil polls the ready URL, or else every port, until
// deadline. Errors report budget, the configured readiness_timeout, rather
// than whatever part of it was left for this phase.
func waitForReadinessUntil(ctx context.Context, cfg serviceConfig, deadline time.Time, budget time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cfg.ReadyURL == "" && len(cfg.Ports) == 0 {
		return nil
	}
	timeout := budget
	if cfg.ReadyURL != "" {
		client := &http.Client{Timeout: 500 * time.Millisecond}
		for time.Now().Before(deadline) {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ReadyURL, nil)
			if err != nil {
				return err
			}
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return nil
				}
			}
			if err := waitForPoll(ctx, 250*time.Millisecond); err != nil {
				return err
			}
		}
		return fmt.Errorf("%s did not become ready within %s", cfg.ReadyURL, timeout)
	}
	pending := make(map[string]struct{}, len(cfg.Ports))
	for _, port := range cfg.Ports {
		pending[port] = struct{}{}
	}
	for time.Now().Before(deadline) {
		for port := range pending {
			addr := net.JoinHostPort("127.0.0.1", port)
			dialer := net.Dialer{Timeout: 250 * time.Millisecond}
			conn, err := dialer.DialContext(ctx, "tcp", addr)
			if err == nil {
				_ = conn.Close()
				delete(pending, port)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		if err := waitForPoll(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	ports := make([]string, 0, len(pending))
	for _, port := range cfg.Ports {
		if _, ok := pending[port]; ok {
			ports = append(ports, port)
		}
	}
	return fmt.Errorf("ports %s did not become ready within %s", strings.Join(ports, ", "), timeout)
}

func waitForPoll(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// checkHealthURL accepts only HTTP 200 so a bound but degraded service is not treated as live.
func checkHealthURL(rawURL string) error {
	return checkHealthURLContext(context.Background(), rawURL)
}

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
	defer response.Body.Close()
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

// waitForServiceReadiness gates startup and restart. Compose containers must
// first be ready, then the ports or URL; both phases share one readiness
// budget, so readiness_timeout bounds the whole wait.
func waitForServiceReadiness(ctx context.Context, cfg serviceConfig) error {
	if !cfg.isComposeService() {
		return waitForReadinessContext(ctx, cfg)
	}
	timeout := cfg.ReadinessTimeout
	if timeout <= 0 {
		timeout = composeReadyTimeout
	}
	deadline := time.Now().Add(timeout)
	if err := waitForComposeServicesReady(ctx, cfg, deadline, timeout); err != nil {
		return err
	}
	// Published ports accept as soon as containers run, so a short floor
	// suffices when the health wait used the whole budget.
	return waitForReadinessUntil(ctx, cfg, later(deadline, time.Now().Add(time.Second)), timeout)
}

// later returns the later of two instants.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// waitForComposeServicesReady waits until every container is running and,
// when it declares a healthcheck, healthy. An unhealthy, exited, or dead
// container fails at once. A healthcheck with a long interval can report
// "starting" past any reasonable budget, so at the deadline a container that
// is running and not unhealthy is accepted; Docker has not judged it failing.
// The final status read may finish up to composeStatusTimeout after deadline.
func waitForComposeServicesReady(ctx context.Context, cfg serviceConfig, deadline time.Time, timeout time.Duration) error {
	for {
		statuses, err := readComposeStatusesContext(ctx, cfg)
		if err == nil && composeServicesReady(cfg, statuses) {
			return nil
		}
		if err == nil && composeServicesFailed(cfg, statuses) {
			return fmt.Errorf("compose services failed: %s", singleLine(composeStatusSummary(cfg, statuses)))
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				return err
			}
			if composeServicesRunning(cfg, statuses) {
				return nil
			}
			return fmt.Errorf("compose services did not become ready within %s: %s", timeout, singleLine(composeStatusSummary(cfg, statuses)))
		}
		if err := waitForPoll(ctx, min(500*time.Millisecond, time.Until(deadline))); err != nil {
			return err
		}
	}
}
