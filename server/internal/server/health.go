package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/health"
)

// healthProbeTimeout is under the 5 seconds server/Dockerfile's HEALTHCHECK
// allows, so a server that does not answer is reported rather than the probe
// killed.
const healthProbeTimeout = 4 * time.Second

// Health returns nil when the server this configuration describes has started
// and is serving. It reads the configuration and starts nothing. It is the probe a
// container runtime runs: the server image has no HTTP client to ask /healthz
// with, and the configuration already says where the server listens.
func Health(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	return probeHealthy(ctx, cfg.Listen)
}

// probeHealthy asks the first listener that is not iroh, because the probe has
// no enrolled identity to dial iroh with. It passes on ready and on
// upgrading_pools, and fails on starting and on any answer that is not a
// Discobox health document. upgrading_pools passes because the server has
// started and is serving: it lasts up to health.PoolUpgradeWait after every
// new image version, longer than a container runtime's start period, and a
// runtime that restarts an unhealthy task would restart the upgrade with it.
func probeHealthy(ctx context.Context, listen []string) error {
	local, _ := splitIrohEndpoints(listen)
	if len(local) == 0 {
		return errors.New("every listener is iroh, which the health probe cannot dial: add a unix:// listener")
	}
	parsed, err := endpoint.Parse(local[0])
	if err != nil {
		return err
	}
	base, client, err := endpoint.HTTPClient(parsed, nil)
	if err != nil {
		return err
	}
	status, err := endpoint.ProbeHealth(ctx, base, client)
	if err != nil {
		return fmt.Errorf("%s: %w", local[0], err)
	}
	if status.Status != health.StatusReady && !status.UpgradingPools() {
		return fmt.Errorf("%s: the server is %s, not %s", local[0], status.Status, health.StatusReady)
	}
	return nil
}
