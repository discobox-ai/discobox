// Package pooltelemetry keeps the telemetry of the pool's agent and of its proxy
// in step with the settings the server holds for the pool (ADR 26-12-30-975).
package pooltelemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/proxy"
)

const (
	// Route is the server's route for the settings, under
	// /api/pool-agent/{poolId}/.
	Route = "telemetry"

	pollInterval = 30 * time.Second
	// firstRetry is the wait after the first failed request of a process that
	// has no settings yet. It doubles up to the interval: a process often starts
	// before it can reach the server.
	firstRetry     = time.Second
	requestTimeout = 15 * time.Second
	// failureLogInterval is how often requests that keep failing are logged.
	failureLogInterval = 10 * time.Minute
)

// Config says whose telemetry to run, and how it reaches the server.
type Config struct {
	// Service is telemetry.ServicePoolAgent or telemetry.ServicePoolProxy.
	Service string
	PoolID  string
	// OutboundFile is where the pool's managed outbound route is
	// (pooloutbound.RuntimeFile). A pool without the file uses the process's
	// environment.
	OutboundFile string
	// VersionFile is where the pool's maker placed the version of the pool
	// bundle (bundle.VersionFile).
	VersionFile string
	// Fetch asks the server for the settings.
	Fetch  func(ctx context.Context) (telemetry.PoolSettings, error)
	Logger *slog.Logger
	// Interval is the time between two requests; zero is pollInterval.
	Interval time.Duration
}

// Start makes the process's telemetry and keeps asking the server for its
// settings until ctx ends. It exports nothing until the server has answered, and
// a request that fails changes nothing. Its caller ends it with Stop.
func Start(ctx context.Context, cfg Config) (*telemetry.Pool, error) {
	release, err := readVersion(cfg.VersionFile)
	if err != nil {
		// Telemetry is optional: it must not stop a process.
		cfg.Logger.Warn("telemetry carries no version", "error", err)
	}
	pool, err := telemetry.NewPool(ctx, telemetry.PoolOptions{
		Service: cfg.Service,
		Version: release,
		PoolID:  cfg.PoolID,
		Logger:  cfg.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("make the process's telemetry: %w", err)
	}
	if cfg.Interval == 0 {
		cfg.Interval = pollInterval
	}
	p := &poller{cfg: cfg, pool: pool}
	go p.run(ctx)
	return pool, nil
}

// Stop sends what is still queued and ends pool, within
// telemetry.ShutdownTimeout. ctx may have ended: a process that stops does so
// because its context did.
func Stop(ctx context.Context, logger *slog.Logger, pool *telemetry.Pool) {
	if err := pool.Shutdown(context.WithoutCancel(ctx)); err != nil {
		logger.Warn("the last telemetry was not all sent before the process stopped", "error", err)
	}
}

type poller struct {
	cfg  Config
	pool *telemetry.Pool

	// answered is whether the server has answered at all.
	answered bool
	// applied is what pool now exports with, nil while there is nothing it
	// could be given: an attempt that failed is made again at the next poll.
	applied *applied
	// unusable is why what the server last answered could not be used.
	unusable string

	failures int
	logged   time.Time
}

// applied is everything an export depends on. The outbound route is part of it:
// the pool's route and CA certificates can change while the process runs.
type applied struct {
	settings telemetry.PoolSettings
	outbound *pooloutbound.Resolved
}

func (p *poller) run(ctx context.Context) {
	retry := min(firstRetry, p.cfg.Interval)
	for {
		wait := p.cfg.Interval
		if !p.poll(ctx) && !p.answered {
			wait = retry
			retry = min(2*retry, p.cfg.Interval)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// poll asks for the settings once and applies them if they changed. It reports
// whether the server answered.
func (p *poller) poll(ctx context.Context) bool {
	fetchCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	settings, err := p.cfg.Fetch(fetchCtx)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			p.failed(err)
		}
		return false
	}
	if !p.logged.IsZero() {
		p.cfg.Logger.Info("telemetry settings are read again", "failures", p.failures)
	}
	p.failures, p.logged, p.answered = 0, time.Time{}, true
	outbound, err := readOutbound(p.cfg.OutboundFile)
	next := &applied{settings: settings, outbound: outbound}
	if err == nil && p.applied != nil && reflect.DeepEqual(next, p.applied) {
		return true
	}
	if err == nil {
		err = p.apply(next)
	}
	if err != nil {
		// Off, rather than on with settings that were replaced.
		_ = p.pool.Apply(telemetry.Target{})
		p.applied = nil
		if reason := err.Error(); reason != p.unusable {
			p.cfg.Logger.Warn("telemetry is off: its settings cannot be used", "error", err)
			p.unusable = reason
		}
		return true
	}
	p.unusable = ""
	p.applied = next
	return true
}

func (p *poller) apply(next *applied) error {
	settings := next.settings.Telemetry
	if settings == nil || (!settings.Traces && !settings.Metrics) {
		if err := p.pool.Apply(telemetry.Target{}); err != nil {
			return err
		}
		p.cfg.Logger.Info("telemetry is off")
		return nil
	}
	client, err := proxy.NewExportClient(proxy.ExportRoute{Outbound: next.outbound, Destinations: next.settings.Destinations})
	if err != nil {
		return err
	}
	if err := p.pool.Apply(telemetry.Target{
		Endpoint:      settings.Endpoint,
		Headers:       settings.Headers,
		Traces:        settings.Traces,
		Metrics:       settings.Metrics,
		SamplingRatio: settings.SamplingRatio,
		Client:        client,
	}); err != nil {
		return err
	}
	p.cfg.Logger.Info("telemetry settings applied", "traces", settings.Traces, "metrics", settings.Metrics, "samplingRatio", settings.SamplingRatio)
	return nil
}

// failed logs a request that failed, once the retries of a starting process are
// used up, and then every failureLogInterval while they go on failing. A server
// from before the settings answers every request with an error.
func (p *poller) failed(err error) {
	p.failures++
	if !p.answered && p.failures < 6 {
		return
	}
	if time.Since(p.logged) < failureLogInterval {
		return
	}
	p.logged = time.Now()
	p.cfg.Logger.Warn("cannot read the pool's telemetry settings; keeping the ones in use", "error", err, "failures", p.failures)
}

// readVersion is the version placed with the pool bundle, or else the one this
// binary carries, or "" when neither is known.
func readVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read the pool bundle's version: %w", err)
	}
	if placed := strings.TrimSpace(string(data)); placed != "" {
		return placed, nil
	}
	if own := version.String(); own != version.Unknown {
		return own, nil
	}
	return "", nil
}

func readOutbound(path string) (*pooloutbound.Resolved, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the pool's outbound route: %w", err)
	}
	outbound := &pooloutbound.Resolved{}
	if err := json.Unmarshal(data, outbound); err != nil {
		return nil, fmt.Errorf("read the pool's outbound route: %w", err)
	}
	return outbound, nil
}
