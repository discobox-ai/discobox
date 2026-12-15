package pools

import (
	"context"
	"log/slog"
	"slices"

	"github.com/discobox-ai/discobox/server/internal/hostmemory"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// WatchHostMemory reads the server's own machine's memory until ctx ends, and
// keeps every pool whose VM runs on that machine carrying whether it is
// critically short (Pool.HostMemoryPressure, ADR 26-12-02-595 §2). Its first
// report writes whatever it reads, which clears a warning a previous server
// process left behind.
func (s *Service) WatchHostMemory(ctx context.Context) {
	types := s.poolVMOnServerHostTypes()
	hostmemory.Watch(ctx, func(ctx context.Context, pressure *hostmemory.Pressure) error {
		var recorded *model.PoolHostMemoryPressure
		if pressure != nil {
			recorded = &model.PoolHostMemoryPressure{Reason: pressure.Reason, Since: pressure.Since.UTC()}
		}
		err := s.store.RecordHostMemoryPressure(ctx, types, recorded)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "record host memory pressure on local pools", "error", err)
		}
		return err
	})
}

// poolVMOnServerHostTypes is every provider type that runs its pools' VMs on
// the server's own machine. Providers register before the server starts, so
// it is read once.
func (s *Service) poolVMOnServerHostTypes() []string {
	if s.providers == nil {
		return nil
	}
	var types []string
	for providerType, definition := range s.providers.ListProviderDefinitions() {
		if definition.PoolVMOnServerHost {
			types = append(types, providerType)
		}
	}
	slices.Sort(types)
	return types
}
