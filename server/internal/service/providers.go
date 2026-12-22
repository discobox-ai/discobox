package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/discobox-ai/discobox/server/internal/resources/providers"
)

func (s *Service) EnsureExistingSandboxProviderInstances(ctx context.Context) error {
	return s.providers().EnsureExistingSandboxProviderInstances(ctx)
}

// watchProviderInstances resolves, every poll of a lease, each provider
// instance this server has not tried yet: one created through another server
// sharing the database. Resolving it starts this server's watch of its pools'
// control-plane channels, so a channel fails over to this server within a
// lease's TTL and a poll, whichever server the provider was created through.
func (s *Service) watchProviderInstances(ctx context.Context) {
	if s.options.Cluster.SingleNode() {
		// No other server can create or change an instance here: the
		// startup pass and this server's own writes resolve every one.
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.stopWatchingProviders = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(s.options.Cluster.TTL() / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if err := s.EnsureExistingSandboxProviderInstances(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "resolve the provider instances created since this server started", "error", err)
			}
		}
	}()
}

func (s *Service) enqueueProviderPools(ctx context.Context, projectID, providerID string) error {
	return s.providers().EnqueueProviderPools(ctx, projectID, providerID)
}

func (s *Service) providers() *providers.Service {
	if s.providerService == nil {
		return providers.NewService(s.store, nil, s.poolControlPlane, providers.Configured{}, DefaultUserID)
	}
	return s.providerService
}
