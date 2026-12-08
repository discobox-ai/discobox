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

// Health returns nil when the server this configuration describes answers
// ready. It reads the configuration and starts nothing. It is the probe a
// container runtime runs: the server image has no HTTP client to ask /healthz
// with, and the configuration already says where the server listens.
func Health(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	return probeReady(ctx, cfg.Listen)
}

// probeReady asks the first listener that is not iroh, because the probe has
// no enrolled identity to dial iroh with. /healthz serves 503 while the server
// starts or waits on its pools and 200 once it is ready, so only ready passes.
func probeReady(ctx context.Context, listen []string) error {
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
	if status.Status != health.StatusReady {
		return fmt.Errorf("%s: the server is %s, not %s", local[0], status.Status, health.StatusReady)
	}
	return nil
}
