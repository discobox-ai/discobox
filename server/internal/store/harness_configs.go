package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// withBoundSecrets counts each harness config's use bindings into
// HarnessConfig.BoundSecrets. Every read that returns a harness config applies
// it — including the one a sandbox preloads — because the field is not a
// column, and a read that skipped it would report a harness with credentials
// as having none.
func withBoundSecrets(db *gorm.DB) *gorm.DB {
	return db.Select("harness_configs.*, " +
		"(SELECT COUNT(*) FROM secret_bindings b WHERE b.target_kind = 'harnessConfig' AND b.target_id = harness_configs.id AND b.use) AS bound_secrets")
}

// ListHarnessConfigBundles is the bundle every harness config of every
// project is pinned to, as each config's ID, Bundle and BundleDigest alone:
// what the asset store keeps blobs for (ADR 26-10-16-423 §13).
func (s *Store) ListHarnessConfigBundles(ctx context.Context) ([]model.HarnessConfig, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var configs []model.HarnessConfig
	err = read.
		Select("id", "bundle", "bundle_digest").
		Where("bundle <> '' AND bundle_digest <> ''").
		Find(&configs).Error
	return configs, err
}

// ListSandboxBundles is the bundles the sandboxes of a project, or of every
// project when projectID is empty, are pinned to, as each sandbox's ID and its
// bundle columns alone, either form (model.SandboxManifest.BundlePins) and its
// agent's: what a pool of the project is answered and what the asset store
// keeps blobs for (ADR 26-10-16-423 §§7, 13, ADR 26-10-24-953 §2).
func (s *Store) ListSandboxBundles(ctx context.Context, projectID string) ([]model.Sandbox, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.Model(&model.Sandbox{}).
		Select("id", "created_by_user_id", "bundle", "bundle_digest", "platform_bundle", "platform_bundle_digest", "bundles", "agent_bundle", "agent_bundle_digest").
		Where("bundle_digest <> '' OR platform_bundle_digest <> '' OR agent_bundle_digest <> '' OR NOT " + noBundleList)
	if projectID != "" {
		query = query.Where("project_id = ?", projectID)
	}
	var sandboxes []model.Sandbox
	err = query.Find(&sandboxes).Error
	return sandboxes, err
}

// ListEveryHarnessConfig is every harness config of every project, oldest
// first, for the move of what save-back saved (ADR 26-12-18-506 §3).
func (s *Store) ListEveryHarnessConfig(ctx context.Context) ([]model.HarnessConfig, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var configs []model.HarnessConfig
	err = read.Order("created_at ASC, id ASC").Find(&configs).Error
	return configs, err
}

// UpdateHarnessConfigSavedData writes the config, under the revision it was
// read at, which the write bumps, and the columns save-back wrote as config
// holds them now: its saved files, and no saved secrets. Those columns are
// read-only to every other write. The move of what save-back saved writes
// through here once it has taken it (model.HarnessConfig.TakeSavedData, ADR
// 26-12-18-506 §3), and so does a project copy of a config the move can't
// take yet. A config whose revision moved since it was read is refused with
// ErrGenerationConflict, and nothing is written.
func (s *Store) UpdateHarnessConfigSavedData(ctx context.Context, config *model.HarnessConfig) error {
	return s.Transaction(ctx, func(tx *Store, db *gorm.DB) error {
		if err := tx.UpdateHarnessConfig(ctx, config); err != nil {
			return err
		}
		var files any
		if config.SavedFiles != nil {
			encoded, err := json.Marshal(config.SavedFiles)
			if err != nil {
				return err
			}
			files = string(encoded)
		}
		return db.Exec("UPDATE harness_configs SET configured_files = ?, configured_secret_ids = NULL WHERE id = ? AND project_id = ?",
			files, config.ID, config.ProjectID).Error
	})
}

func (s *Store) ListHarnessConfigs(ctx context.Context, projectID string) ([]model.HarnessConfig, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var configs []model.HarnessConfig
	err = read.
		Scopes(withBoundSecrets).
		Where("project_id = ?", projectID).
		Order("created_at ASC").
		Find(&configs).Error
	return configs, err
}

// HarnessConfigsTransaction serializes bundle publication, relationship writes and
// deletion within a project. Take this lock before reading a parent's snapshot.
func (s *Store) HarnessConfigsTransaction(ctx context.Context, projectID string, fn func(*Store, *gorm.DB) error) error {
	return s.Transaction(ctx, func(tx *Store, db *gorm.DB) error {
		// Harness operations serialize with each other but may hold harness
		// rows a sandbox insert references. Leave the insert's project FK
		// check compatible, even if it already holds a harness key-share.
		var project model.Project
		if err := db.Select("id").Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).
			Take(&project, "id = ?", projectID).Error; err != nil {
			return err
		}
		return fn(tx, db)
	})
}

func (s *Store) CreateHarnessConfig(ctx context.Context, config *model.HarnessConfig) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	// A variant's bundle is its parent's, and so is whose it is.
	if config.ExtendsID == nil {
		config.PersonSet = config.PersonSet || model.PersonWrite(ctx)
	}
	if err := write.Create(config).Error; err != nil {
		if gormdb.IsUniqueViolation(err, "idx_harness_config_project_name", "harness_configs", "project_id", "name") {
			return ErrHarnessConfigNameTaken
		}
		return err
	}
	return nil
}

// ErrHarnessConfigNameTaken is CreateHarnessConfig's and UpdateHarnessConfig's
// refusal of a name another harness config in the project holds, by
// idx_harness_config_project_name. The index is the authority on a harness
// config name's uniqueness, two concurrent creates included, so the service
// checks no name first.
var ErrHarnessConfigNameTaken = errors.New("a harness config in this project already holds that name")

func (s *Store) GetHarnessConfig(ctx context.Context, projectID, configID string) (*model.HarnessConfig, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.HarnessConfig](read.Scopes(withBoundSecrets).Where("project_id = ?", projectID), "id", configID)
}

// LockHarnessConfig takes the config's row FOR UPDATE in the caller's
// transaction. Every write that judges the config's sign-ins takes it first,
// so a sign-in and a sign-out on one config run one at a time (ADR
// 26-12-15-359 §2).
func (s *Store) LockHarnessConfig(ctx context.Context, projectID, configID string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	var locked model.HarnessConfig
	if err := write.Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ? AND id = ?", projectID, configID).First(&locked).Error; err != nil {
		return mapNotFound(err)
	}
	return nil
}

// GetHarnessConfigByID looks a harness config up by ID alone, for reconcilers
// that are handed a resource ID without its project scope.
func (s *Store) GetHarnessConfigByID(ctx context.Context, configID string) (*model.HarnessConfig, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.HarnessConfig](read.Scopes(withBoundSecrets), "id", configID)
}

func (s *Store) GetHarnessConfigByName(ctx context.Context, projectID, name string) (*model.HarnessConfig, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var config model.HarnessConfig
	if err := read.Scopes(withBoundSecrets).Where("project_id = ? AND name = ?", projectID, name).First(&config).Error; err != nil {
		return nil, mapNotFound(err)
	}
	return &config, nil
}

func (s *Store) GetHarnessConfigBySlug(ctx context.Context, projectID, slug string) (*model.HarnessConfig, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var config model.HarnessConfig
	if err := read.Scopes(withBoundSecrets).Where("project_id = ? AND slug = ?", projectID, slug).First(&config).Error; err != nil {
		return nil, mapNotFound(err)
	}
	return &config, nil
}

// GetHarnessConfigBySelector is the harness config a harness selector names,
// wherever one is taken: a create's harnessName, an import's --harness, the
// sign-in states route's harness. It is its stable slug (such as "codex"),
// then its display name, then its ID. None answering is ErrNotFound.
func (s *Store) GetHarnessConfigBySelector(ctx context.Context, projectID, selector string) (*model.HarnessConfig, error) {
	config, err := s.GetHarnessConfigBySlug(ctx, projectID, selector)
	if !errors.Is(err, ErrNotFound) {
		return config, err
	}
	config, err = s.GetHarnessConfigByName(ctx, projectID, selector)
	if !errors.Is(err, ErrNotFound) {
		return config, err
	}
	return s.GetHarnessConfig(ctx, projectID, selector)
}

// UpdateHarnessConfig saves the config's row, all but the egress level a
// person set, which only SetHarnessConfigEgress writes (see egressColumn).
func (s *Store) UpdateHarnessConfig(ctx context.Context, config *model.HarnessConfig) error {
	previousRevision := config.Revision
	err := s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		var previous model.HarnessConfig
		result := tx.Select("name", "slug", "bundle").Where("id = ? AND project_id = ? AND revision = ?", config.ID, config.ProjectID, previousRevision).Find(&previous)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrGenerationConflict
		}
		referenceChanged := previous.Name != config.Name || previous.Slug != config.Slug
		if referenceChanged {
			if err := lockSandboxReference(tx, &model.HarnessConfig{}, config.ID, "UPDATE", ""); err != nil {
				return err
			}
		}
		// Whose bundle it reads is whoever last named one (ADR 26-12-14-049
		// §5). A write that keeps the bundle keeps the record, and a variant
		// carries its parent's (HarnessConfig.InheritBundle).
		if config.Bundle != previous.Bundle && config.ExtendsID == nil {
			config.PersonSet = model.PersonWrite(ctx)
		}
		config.Revision++
		result = tx.Model(&model.HarnessConfig{}).Where("id = ? AND project_id = ? AND revision = ?", config.ID, config.ProjectID, previousRevision).Select("*").Omit(egressColumn, "Project", "Sandboxes").Updates(config)
		if result.Error != nil {
			if gormdb.IsUniqueViolation(result.Error, "idx_harness_config_project_name", "harness_configs", "project_id", "name") {
				return ErrHarnessConfigNameTaken
			}
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrGenerationConflict
		}
		if referenceChanged {
			return txStore.sandboxReferenceChanged(tx, config.ProjectID, "harness_config_id", config.ID)
		}
		return nil
	})
	if err != nil {
		config.Revision = previousRevision
	}
	return err
}

// DeleteHarnessConfig deletes a harness config no live sandbox uses, with the
// bindings on it. onBindingsDeleted, when set, is handed in the delete's
// transaction the
// bindings it took with it: the config's own, and those other discoboxes were
// handed on under its delegate bindings, whose holders it marks.
func (s *Store) DeleteHarnessConfig(ctx context.Context, projectID, configID string, onBindingsDeleted BindingsDeletedFunc) error {
	return s.HarnessConfigsTransaction(ctx, projectID, func(txStore *Store, tx *gorm.DB) error {
		// Locked before its bindings are deleted, as DeleteSandbox does.
		config, err := firstByID[model.HarnessConfig](tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ?", projectID), "id", configID)
		if err != nil {
			return err
		}
		var children []model.HarnessConfig
		if err := tx.Where("project_id = ? AND extends_id = ?", projectID, configID).Order("slug").Find(&children).Error; err != nil {
			return err
		}
		if len(children) > 0 {
			names := make([]string, len(children))
			for i := range children {
				names[i] = children[i].Slug
			}
			return fmt.Errorf("%w: harness config has dependent variants: %s", ErrInUse, strings.Join(names, ", "))
		}
		if err := tx.Model(&model.Project{}).
			Where("id = ? AND default_harness_config_id = ?", projectID, configID).
			Update("default_harness_config_id", "").Error; err != nil {
			return err
		}
		// A live sandbox still using the config blocks deletion with a clear error.
		var liveRefs int64
		if err := tx.Model(&model.Sandbox{}).Where("harness_config_id = ? OR pending_harness_config_id = ?", configID, configID).Count(&liveRefs).Error; err != nil {
			return err
		}
		if liveRefs > 0 {
			return fmt.Errorf("%w: harness config is in use by a sandbox", ErrInUse)
		}
		deleted, err := DeleteSecretBindingsForTargetTx(tx, projectID, model.SecretBindingTargetHarnessConfig, config.ID)
		if err != nil {
			return err
		}
		// Its sign-ins go with it (ADR 26-12-15-359 §2), and every binding
		// of them, which the callback marks the holders of.
		signIns, err := txStore.ListSignIns(ctx, projectID, config.ID)
		if err != nil {
			return err
		}
		for _, signIn := range signIns {
			bindings, err := deleteSecretBindingsBySecretTx(tx, projectID, signIn.ID)
			if err != nil {
				return err
			}
			deleted = append(deleted, bindings...)
			if err := txStore.DeleteSecret(ctx, projectID, signIn.ID); err != nil {
				return err
			}
		}
		if onBindingsDeleted != nil {
			if err := onBindingsDeleted(txStore, tx, deleted); err != nil {
				return err
			}
		}
		// An attachment ends with its harness config (ADR 26-10-27-172 §1):
		// the sandboxes it was attached to, which the callback marked through
		// the deleted bindings, no longer name it.
		if err := detachHarnessConfigTx(tx, projectID, config.ID); err != nil {
			return err
		}
		return tx.Delete(config).Error
	})
}

// detachHarnessConfigTx removes a harness config from every sandbox it was
// attached to.
func detachHarnessConfigTx(tx *gorm.DB, projectID, configID string) error {
	var sandboxes []model.Sandbox
	if err := tx.Select("id", "project_id", sandboxAttachedHarnessColumn).
		Where("project_id = ? AND "+sandboxAttachedHarnessColumn+" LIKE ?", projectID, `%"`+configID+`"%`).
		Find(&sandboxes).Error; err != nil {
		return err
	}
	for i := range sandboxes {
		kept := slices.DeleteFunc(slices.Clone(sandboxes[i].AttachedHarnessConfigIDs), func(id string) bool { return id == configID })
		if err := tx.Model(&sandboxes[i]).Select(sandboxAttachedHarnessColumn).
			Updates(&model.Sandbox{AttachedHarnessConfigIDs: kept}).Error; err != nil {
			return err
		}
	}
	return nil
}
