package pools

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// GetPoolTelemetry returns what a pool's own agent and proxy export and where,
// header values included, with the limit on the addresses they may export to
// (ADR 26-12-30-975 §§2, 5).
func (s *Service) GetPoolTelemetry(ctx context.Context, poolID string) (*telemetry.PoolSettings, error) {
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	settings, err := s.store.OpenPoolTelemetry(ctx, pool)
	if err != nil {
		return nil, err
	}
	destinations, err := DestinationRule(ctx, s.store, s.providers, pool)
	if err != nil {
		return nil, err
	}
	return &telemetry.PoolSettings{Telemetry: settings, Destinations: destinations}, nil
}

// readTelemetry sets what a read of the pool shows of its telemetry settings.
func (s *Service) readTelemetry(ctx context.Context, pool *model.Pool) error {
	pool.Telemetry = nil
	settings, err := s.store.OpenPoolTelemetry(ctx, pool)
	if err != nil || settings == nil {
		return err
	}
	pool.Telemetry = &model.PoolTelemetry{
		Endpoint:      settings.Endpoint,
		HeaderNames:   slices.Sorted(maps.Keys(settings.Headers)),
		Traces:        settings.Traces,
		Metrics:       settings.Metrics,
		SamplingRatio: settings.SamplingRatio,
	}
	return nil
}

// updateTelemetry replaces or, for null, removes a stored pool's settings.
func updateTelemetry(ctx context.Context, txStore *store.Store, projectID, poolID string, input apigen.OptNilPoolTelemetry) error {
	pool, err := txStore.GetPool(ctx, projectID, poolID)
	if err != nil {
		return err
	}
	var value *apimodel.PoolTelemetry
	var old *telemetry.Settings
	// Removing the settings does not open the old ones, so it works on a pool
	// whose settings no longer open.
	if given, ok := input.Get(); ok {
		value = &given
		if old, err = txStore.OpenPoolTelemetry(ctx, pool); err != nil {
			return err
		}
	}
	if err := setTelemetry(ctx, txStore, pool, value, old); err != nil {
		return err
	}
	return txStore.UpdatePoolTelemetry(ctx, pool)
}

// setTelemetry puts input on pool, or no settings when it is nil.
func setTelemetry(ctx context.Context, txStore *store.Store, pool *model.Pool, input *apimodel.PoolTelemetry, old *telemetry.Settings) error {
	var settings *telemetry.Settings
	if input != nil {
		var err error
		if settings, err = telemetryWrite(*input, old); err != nil {
			return apperrors.NewStatusError(http.StatusBadRequest, err.Error())
		}
	}
	err := txStore.SetPoolTelemetry(ctx, pool, settings)
	if errors.Is(err, store.ErrTelemetryHeadersUnsealed) {
		return apperrors.NewStatusError(http.StatusConflict, err.Error())
	}
	return err
}

// telemetryWrite is the settings input asks for in place of old. It replaces
// them whole, but for the stored headers: a read returns only their names, so
// leaving them out keeps them while the endpoint stays the same. They never
// follow an endpoint that changes, which would send them to a collector they
// were not given for.
func telemetryWrite(input apimodel.PoolTelemetry, old *telemetry.Settings) (*telemetry.Settings, error) {
	settings := &telemetry.Settings{
		Endpoint:      strings.TrimSpace(input.Endpoint.Or("")),
		Traces:        input.Traces.Or(false),
		Metrics:       input.Metrics.Or(false),
		SamplingRatio: input.SamplingRatio.Or(1),
	}
	if headers, ok := input.Headers.Get(); ok {
		settings.Headers = headers
	} else if old != nil && len(old.Headers) > 0 {
		if settings.Endpoint != old.Endpoint {
			return nil, errors.New("the telemetry endpoint changed while headers are stored for the old one: send headers with it, an empty object to clear them")
		}
		settings.Headers = old.Headers
	}
	return settings, settings.Validate()
}
