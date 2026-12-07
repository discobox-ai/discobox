package docker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
)

// TeardownPool removes the Docker pool through the same engine that owns
// regular pool deletion, without starting the provider's drift watchers.
func TeardownPool(ctx context.Context, cfg Config, defaults dockerworker.ServerDefaults, pool *model.Pool) error {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	driver, err := NewLocalDriver(probe, cfg.Host, effectiveAgentPort(cfg.AgentPort))
	expired := probe.Err() == context.DeadlineExceeded
	cancel()
	if err != nil {
		if expired && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("no response from the Docker daemon: %w: %w", sandbox.ErrProviderNotReachable, err)
		}
		return err
	}
	defer driver.Close()
	engine, err := dockerworker.New(poolEngineConfig(cfg, defaults), driver)
	if err != nil {
		return err
	}
	err = engine.RemovePool(ctx, nil, nil, pool)
	if client.IsErrConnectionFailed(err) && ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		checkErr := driver.Check(probe)
		if errors.Is(checkErr, sandbox.ErrProviderNotReachable) ||
			probe.Err() == context.DeadlineExceeded && errors.Is(checkErr, context.DeadlineExceeded) {
			return fmt.Errorf("no response from the Docker daemon at %s: %w: %w", driver.DaemonHost(), sandbox.ErrProviderNotReachable, checkErr)
		}
	}
	return err
}
