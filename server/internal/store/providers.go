package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func (s *Store) ListSandboxProviderInstances(ctx context.Context, projectID string) ([]model.SandboxProviderInstance, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var providers []model.SandboxProviderInstance
	err = read.
		Where("project_id = ?", projectID).
		Order("created_at ASC").
		Find(&providers).Error
	return providers, err
}

// ListDefaultSandboxProviderInstances is every instance, in any project, the
// operator marked for each project a person creates, disabled ones left out.
func (s *Store) ListDefaultSandboxProviderInstances(ctx context.Context) ([]model.SandboxProviderInstance, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var providers []model.SandboxProviderInstance
	err = read.
		Where("default_for_new_projects = ? AND disabled = ?", true, false).
		Order("created_at ASC").
		Find(&providers).Error
	return providers, err
}

// SandboxProviderInstanceVersion is which version of a provider instance a
// row holds: enough to tell whether a provider built from it is current,
// without reading its config.
type SandboxProviderInstanceVersion struct {
	ID        string
	ProjectID string
	Type      string
	Revision  int64
}

// ListSandboxProviderInstanceVersions lists every project's provider
// instances, by version only, in one query: what a server polls to find the
// instances created or changed through another server.
func (s *Store) ListSandboxProviderInstanceVersions(ctx context.Context) ([]SandboxProviderInstanceVersion, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var versions []SandboxProviderInstanceVersion
	err = read.Model(&model.SandboxProviderInstance{}).
		Select("id", "project_id", "type", "revision").
		Order("project_id ASC, created_at ASC").
		Find(&versions).Error
	return versions, err
}

// ErrProviderManaged is a delete through the API of a provider instance the
// server configuration file has taken over since the caller read it (ADR
// 26-12-21-261 §6).
var ErrProviderManaged = errors.New("provider is kept by the server configuration file (server.yaml)")

// CreateSandboxProviderInstance writes a new provider instance, sealing its
// EncryptedConfig when it holds the secret fields in the clear. ManagedBy
// empty is the API's.
func (s *Store) CreateSandboxProviderInstance(ctx context.Context, provider *model.SandboxProviderInstance) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	if provider.ID == "" {
		if err := provider.BeforeCreate(nil); err != nil {
			return err
		}
	}
	if provider.ManagedBy == "" {
		provider.ManagedBy = model.ProviderManagedByAPI
	}
	if err := s.sealProviderSecrets(ctx, provider); err != nil {
		return err
	}
	return write.Create(provider).Error
}

// ConfigManagedProviderNamed reports whether the server configuration file
// keeps a provider instance of the project named name, other than exceptID.
// Read it after LockProject, in the same transaction, to decide a write on
// it: the configuration file's apply holds the project's row to write one.
func (s *Store) ConfigManagedProviderNamed(ctx context.Context, projectID, name, exceptID string) (bool, error) {
	write, err := s.getWrite(ctx)
	if err != nil {
		return false, err
	}
	var count int64
	err = write.Model(&model.SandboxProviderInstance{}).
		Where("project_id = ? AND name = ? AND managed_by = ? AND id <> ?", projectID, name, model.ProviderManagedByConfig, exceptID).
		Count(&count).Error
	return count > 0, err
}

// LockProject locks a project's row in the transaction this store was handed.
// A writer of a project's provider instances takes it before it locks any of
// them: it is what the configuration file's apply holds while it decides from
// them (ADR 26-12-21-261 §3).
func (s *Store) LockProject(ctx context.Context, projectID string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	if err := lockIDs(write, &model.Project{}, s.parentStrength(), projectID); err != nil {
		return err
	}
	if !held(write, "projects", projectID, lockorder.NoKeyUpdate) {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// LockProjects locks several projects, as LockProject does, in ID order. A
// transaction that changes what several projects hold calls it before it
// changes any. An ID that names no project is skipped.
func (s *Store) LockProjects(ctx context.Context, projectIDs ...string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return lockIDs(write, &model.Project{}, s.parentStrength(), projectIDs...)
}

func (s *Store) GetSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.SandboxProviderInstance](read.Where("project_id = ?", projectID), "id", providerID)
}

// LockSandboxProviderInstance reads a provider instance with its row locked, for
// a transaction that decides from the row what it writes over it: an update
// keeps the sealed fields it reads, and two updates that each read them
// unlocked could write a replaced key back (store/REVIEW.md). Call it on the
// store a Store.Transaction callback was handed.
func (s *Store) LockSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error) {
	write, err := s.getWrite(ctx)
	if err != nil {
		return nil, err
	}
	if err := holdProject(write, projectID); err != nil {
		return nil, err
	}
	return firstByID[model.SandboxProviderInstance](write.Clauses(locking(lockorder.NoKeyUpdate)).Where("project_id = ?", projectID), "id", providerID)
}

// LockProjectProviders locks projects and then every provider instance of
// theirs, each in ID order, for a transaction that writes the providers of
// several projects one project after the other (the server configuration
// file's).
func (s *Store) LockProjectProviders(ctx context.Context, projectIDs ...string) error {
	if err := s.LockProjects(ctx, projectIDs...); err != nil {
		return err
	}
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return lockMatching(write, &model.SandboxProviderInstance{}, lockorder.Update, "project_id IN ?", projectIDs)
}

// UpdateSandboxProviderInstance writes provider, sealing its EncryptedConfig
// when it holds the secret fields in the clear, and advances its revision.
func (s *Store) UpdateSandboxProviderInstance(ctx context.Context, provider *model.SandboxProviderInstance) error {
	if err := s.sealProviderSecrets(ctx, provider); err != nil {
		return err
	}
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		return saveSandboxProviderInstance(tx, provider)
	})
}

// SetSandboxProviderConfigConflict records why the configuration file's
// entry for an instance was not applied, or clears it with "" (ADR
// 26-12-21-261 §5). It writes that column alone: the instance resolves to
// what it did, so its revision and updated_at stay as they are.
func (s *Store) SetSandboxProviderConfigConflict(ctx context.Context, projectID, providerID, conflict string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Model(&model.SandboxProviderInstance{}).
		Where("project_id = ? AND id = ?", projectID, providerID).
		UpdateColumn("config_conflict", conflict).Error
}

// saveSandboxProviderInstance writes every column of provider but its
// revision, then advances that in SQL and reads it back into provider: every
// whole-row write of an instance goes through it. The revision is the version
// the servers sharing a database poll (ListSandboxProviderInstanceVersions),
// so it advances in the statement rather than from the copy the caller read,
// and a concurrent writer's advance is never written back over (store
// DESIGN, "Conditional Writes"). The two writes of the row are the caller's
// transaction, so a row is never left changed at its old revision, and its
// project is held before the first.
func saveSandboxProviderInstance(tx *gorm.DB, provider *model.SandboxProviderInstance) error {
	if err := holdProject(tx, provider.ProjectID); err != nil {
		return err
	}
	if err := tx.Omit("revision").Save(provider).Error; err != nil {
		return err
	}
	if err := tx.Model(&model.SandboxProviderInstance{}).Where("project_id = ? AND id = ?", provider.ProjectID, provider.ID).
		UpdateColumn("revision", gorm.Expr("revision + 1")).Error; err != nil {
		return err
	}
	return tx.Model(&model.SandboxProviderInstance{}).Select("revision").Where("project_id = ? AND id = ?", provider.ProjectID, provider.ID).
		Scan(&provider.Revision).Error
}

// DeleteSandboxProviderInstance deletes an instance that managedBy manages
// (model.ProviderManagedByAPI or ProviderManagedByConfig). One the other
// manages is left, and answered with ErrProviderManaged: the API passes its
// own, so it never deletes one the configuration file keeps, even when the
// file took it over since the caller read it.
func (s *Store) DeleteSandboxProviderInstance(ctx context.Context, projectID, providerID, managedBy string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	provider, err := firstByID[model.SandboxProviderInstance](write.Where("project_id = ?", projectID), "id", providerID)
	if err != nil {
		return err
	}
	result := write.Where("managed_by = ?", managedBy).Delete(provider)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		return nil
	}
	// Gone since the read, or managed by the other.
	if _, err := firstByID[model.SandboxProviderInstance](write.Where("project_id = ?", projectID), "id", providerID); err != nil {
		return err
	}
	return fmt.Errorf("%w: provider %s", ErrProviderManaged, provider.Name)
}

// SetSandboxProviderSecrets puts fields in provider's EncryptedConfig, in the
// clear, for the next create or update of it to seal. No fields empties it.
func SetSandboxProviderSecrets(provider *model.SandboxProviderInstance, fields map[string]json.RawMessage) error {
	if len(fields) == 0 {
		provider.EncryptedConfig = nil
		return nil
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("encode provider secret fields: %w", err)
	}
	provider.EncryptedConfig = data
	return nil
}

// OpenSandboxProviderSecrets opens a provider instance's sealed config fields:
// the values of the fields its definition types secret, by key. It returns
// nil when there are none, and does not modify provider.
func (s *Store) OpenSandboxProviderSecrets(ctx context.Context, provider *model.SandboxProviderInstance) (map[string]json.RawMessage, error) {
	if provider == nil || len(provider.EncryptedConfig) == 0 {
		return nil, nil
	}
	// A server with no provider keeps them as it keeps a secret's value: in
	// the clear.
	plaintext, err := s.keyring.Open(s.keyContext(ctx), encryption.SandboxProviderSecrets(provider.ProjectID, provider.ID), provider.EncryptedConfig)
	if err != nil {
		return nil, fmt.Errorf("decrypt provider %s secret fields: %w", provider.ID, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(plaintext, &fields); err != nil {
		return nil, fmt.Errorf("decode provider %s secret fields: %w", provider.ID, err)
	}
	return fields, nil
}

func (s *Store) sealProviderSecrets(ctx context.Context, provider *model.SandboxProviderInstance) error {
	sealed, err := s.keyring.SealForWrite(s.keyContext(ctx), encryption.SandboxProviderSecrets(provider.ProjectID, provider.ID), provider.EncryptedConfig)
	if err != nil {
		return fmt.Errorf("encrypt provider %s secret fields: %w", provider.ID, err)
	}
	provider.EncryptedConfig = sealed
	return nil
}

// storedProviderCredential is one config field a provider type stored a
// credential in before ADR 26-10-31-694, and the environment references that
// named the process variable holding it instead.
type storedProviderCredential struct {
	key string
	// envKey is the field that named an environment variable in place of the
	// value, if the type had one.
	envKey string
}

// storedProviderCredentials are the credentials SealProviderCredentials moves,
// by provider type. They are what was stored before the decision, written
// out here rather than read from the provider definitions, so that a later
// definition cannot change what the migration moves (ADR 26-10-31-694 §4).
//
// The keys are the types' stored type strings — the ProviderType constants —
// not their package names: the removed exec provider's package was execvm, its type
// "exec".
var storedProviderCredentials = map[string][]storedProviderCredential{
	"digitalocean": {
		{key: "token", envKey: "tokenEnv"},
		{key: "sshPrivateKey", envKey: "sshPrivateKeyEnv"},
	},
	"exec": {
		{key: "sshPrivateKey", envKey: "sshPrivateKeyEnv"},
	},
	"vm": {
		{key: "apiKey"},
	},
}

// SealProviderCredentials moves the credentials a provider instance's config
// held in the clear into its sealed EncryptedConfig (ADR 26-10-31-694 §4).
//
// It runs at every start, before the instances are resolved, and leaves a row
// with nothing left to move alone. Each instance moves in its own
// transaction. A non-empty value is sealed, merged over what is sealed
// already. An environment reference is resolved here, once, through
// lookupEnv: a variable that is set is sealed as a value would be, and either
// way the reference goes, so the provider resolves with its key or fails
// naming the field to set. No instance is deleted or recreated. An instance
// that cannot be moved is logged and left; only a store error fails it.
func (s *Store) SealProviderCredentials(ctx context.Context, lookupEnv func(string) (string, bool)) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	var types []string
	for providerType := range storedProviderCredentials {
		types = append(types, providerType)
	}
	var ids []model.SandboxProviderInstance
	if err := write.Select("id", "project_id").Where("type IN ?", types).Find(&ids).Error; err != nil {
		return err
	}
	for _, row := range ids {
		if err := s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
			provider, err := txStore.LockSandboxProviderInstance(ctx, row.ProjectID, row.ID)
			if err != nil {
				return err
			}
			return txStore.sealProviderCredentials(ctx, tx, provider, lookupEnv)
		}); err != nil {
			// One instance's row does not stop the server, as one that
			// does not resolve does not: what is left in the clear fails
			// its resolve instead, and never reaches its provider.
			slog.ErrorContext(ctx, "provider credentials were not sealed", "project", row.ProjectID, "provider", row.ID, "error", err)
		}
	}
	return nil
}

func (s *Store) sealProviderCredentials(ctx context.Context, tx *gorm.DB, provider *model.SandboxProviderInstance, lookupEnv func(string) (string, bool)) error {
	var config map[string]json.RawMessage
	if len(provider.Config) > 0 {
		if err := json.Unmarshal(provider.Config, &config); err != nil {
			return fmt.Errorf("decode config: %w", err)
		}
	}
	sealed, err := s.OpenSandboxProviderSecrets(ctx, provider)
	if err != nil {
		return err
	}
	moved := maps.Clone(sealed)
	if moved == nil {
		moved = map[string]json.RawMessage{}
	}
	changed := false
	for _, credential := range storedProviderCredentials[provider.Type] {
		value, hasValue := config[credential.key]
		envName, hasEnv := "", false
		if credential.envKey != "" {
			var raw json.RawMessage
			if raw, hasEnv = config[credential.envKey]; hasEnv {
				_ = json.Unmarshal(raw, &envName)
			}
		}
		if hasValue {
			delete(config, credential.key)
			changed = true
		}
		if hasEnv {
			delete(config, credential.envKey)
			changed = true
		}
		// The value moves as it was stored, byte for byte: the provider
		// trims it as it did before.
		if stringField(value) != "" {
			moved[credential.key] = value
			continue
		}
		if _, ok := moved[credential.key]; ok {
			continue
		}
		name := strings.TrimSpace(envName)
		if name == "" {
			continue
		}
		if fromEnv, ok := lookupEnv(name); ok && strings.TrimSpace(fromEnv) != "" {
			value, err := json.Marshal(strings.TrimSpace(fromEnv))
			if err != nil {
				return fmt.Errorf("encode %s from %s: %w", credential.key, name, err)
			}
			moved[credential.key] = value
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if len(config) == 0 {
		provider.Config = nil
	} else {
		data, err := json.Marshal(config)
		if err != nil {
			return fmt.Errorf("encode config: %w", err)
		}
		provider.Config = data
	}
	if err := SetSandboxProviderSecrets(provider, moved); err != nil {
		return err
	}
	if err := s.sealProviderSecrets(ctx, provider); err != nil {
		return err
	}
	return saveSandboxProviderInstance(tx, provider)
}

// stringField is a config value's string, trimmed, or empty when it is not a
// string.
func stringField(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// ListProjectsWithConfiguredProviders returns the IDs of the projects holding
// a provider instance the configuration file keeps, or one its last apply
// marked with a conflict: those the apply has something to do in whatever the
// file now names, since a file that stopped naming one still has to let it go
// (ADR 26-12-21-261 §4), and a conflict it recorded still has to be cleared.
func (s *Store) ListProjectsWithConfiguredProviders(ctx context.Context) ([]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	err = read.Model(&model.SandboxProviderInstance{}).
		Where("managed_by = ? OR config_conflict <> ''", model.ProviderManagedByConfig).
		Distinct().Order("project_id").Pluck("project_id", &out).Error
	return out, err
}
