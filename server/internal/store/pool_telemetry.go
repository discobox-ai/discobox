package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// ErrTelemetryHeadersUnsealed refuses telemetry headers, which can hold a
// credential, on a server that would store them unsealed.
var ErrTelemetryHeadersUnsealed = errors.New("telemetry headers require a configured encryption provider")

// OpenPoolTelemetry returns the pool's telemetry settings, nil when it has none.
func (s *Store) OpenPoolTelemetry(ctx context.Context, pool *model.Pool) (*telemetry.Settings, error) {
	if len(pool.TelemetrySettings) == 0 {
		return nil, nil
	}
	raw, err := s.keyring.Open(s.keyContext(ctx), encryption.PoolTelemetrySettings(pool.ProjectID, pool.ID), pool.TelemetrySettings)
	if err != nil {
		return nil, err
	}
	var settings telemetry.Settings
	if err := json.Unmarshal(raw, &settings); err != nil {
		// The parser's error can quote what it read.
		return nil, errors.New("invalid saved pool telemetry settings")
	}
	return &settings, nil
}

// SetPoolTelemetry seals settings onto pool, or removes them when nil. A new
// pool is stored with them by CreatePool, and a stored one by
// UpdatePoolTelemetry.
func (s *Store) SetPoolTelemetry(ctx context.Context, pool *model.Pool, settings *telemetry.Settings) error {
	pool.TelemetrySettings = nil
	if settings == nil {
		return nil
	}
	if s.keyring == nil && len(settings.Headers) > 0 {
		return ErrTelemetryHeadersUnsealed
	}
	if pool.ID == "" {
		if err := pool.BeforeCreate(nil); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	pool.TelemetrySettings, err = s.keyring.Seal(s.keyContext(ctx), encryption.PoolTelemetrySettings(pool.ProjectID, pool.ID), raw)
	return err
}

// UpdatePoolTelemetry stores the settings SetPoolTelemetry put on pool.
// UpdatePool leaves them alone, so that no other edit of a pool can write back
// settings it read before they were changed.
func (s *Store) UpdatePoolTelemetry(ctx context.Context, pool *model.Pool) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Model(pool).Select("telemetry_settings").Updates(pool).Error
}
