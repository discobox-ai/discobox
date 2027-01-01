package harnessconfigs

import (
	"context"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// ResetHarnessConfig returns the config to its bundle's defaults: it signs
// out every sign-in on it, which deletes the sign-in's secret and marks the
// sandboxes holding it. The bundle-declared baseline and every secret bound to
// the config are left as they are, a secret a box once saved included: since
// save-back's removal that is an ordinary bound secret (ADR 26-12-18-506 §4).
//
// A person's FileOverrides and EnvOverrides are theirs, so a reset keeps them
// unless includeOverrides asks for a config with nothing but its bundle (ADR
// 26-11-04-711 §1, ADR 26-12-15-359 §4). Cleared, the file set is empty,
// never nil: nil means a config not yet split.
func (s *Service) ResetHarnessConfig(ctx context.Context, projectID, configID string, includeOverrides bool) (*model.HarnessConfig, error) {
	if _, err := s.store.GetHarnessConfig(ctx, projectID, configID); err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	if err := s.store.RestartingTransaction(ctx, func(tx *store.Store, db *gorm.DB) error {
		config, err := lockHarnessConfig(ctx, tx, projectID, configID)
		if err != nil {
			return err
		}
		// Claim the row first, so a save racing this one fails its revision.
		if err := tx.UpdateHarnessConfig(ctx, config); err != nil {
			return err
		}
		// A sign-in is the config's too (ADR 26-12-15-359 §2).
		signIns, err := tx.ListSignIns(ctx, projectID, configID)
		if err != nil {
			return err
		}
		for i := range signIns {
			if err := s.signOutTx(ctx, tx, db, config, &signIns[i]); err != nil {
				return err
			}
		}
		if includeOverrides {
			if config.FileOverrides != nil {
				config.FileOverrides = []model.HarnessConfigFile{}
			}
			config.EnvOverrides = nil
		}
		return tx.UpdateHarnessConfig(ctx, config)
	}); err != nil {
		return nil, err
	}
	return s.store.GetHarnessConfig(ctx, projectID, configID)
}
