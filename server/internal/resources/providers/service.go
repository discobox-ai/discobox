package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	serverapi "github.com/discobox-ai/discobox/api/gen"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
	sandboxesvc "github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

type Service struct {
	store     *store.Store
	sandboxes SandboxCatalogService
	pools     *pools.ControlPlane

	// tried is what EnsureExistingSandboxProviderInstances made of each
	// instance in this run: a version resolved is not resolved again, and
	// one that failed is tried again after a backoff, as its pools'
	// reconciles, which retry it too, may run on another server.
	triedMu sync.Mutex
	tried   map[string]triedInstance

	// configured is the server configuration file's providers, and
	// defaultUserID the user whose default project its default entry names
	// (ADR 26-12-21-261). PrepareConfiguredProviders checks them into
	// configuredDefault and configuredByProject once, at startup, before
	// anything applies them.
	configured          Configured
	defaultUserID       string
	configuredDefault   []configuredEntry
	configuredByProject map[string][]configuredEntry
	configuredPrepared  bool
}

type SandboxCatalogService interface {
	ListSandboxProviderCatalog() []SandboxProviderCatalogItem
	SandboxProviderManager() *sandbox.ProviderManager
}

type SandboxProviderCatalogItem = sandboxesvc.SandboxProviderCatalogItem

// triedInstance is one instance's last resolve: of which version (its
// Revision), and, if it failed, when it may be tried again and how long the
// wait after that one is.
type triedInstance struct {
	revision int64
	failed   bool
	retryAt  time.Time
	backoff  time.Duration
}

// resolveRetry is the first wait before an instance that did not resolve is
// tried again, doubling up to resolveRetryMax. A variable for tests.
var resolveRetry = 30 * time.Second

const resolveRetryMax = 10 * time.Minute

// NewService makes the providers service. configured is the server
// configuration file's providers, whose default entry names defaultUserID's
// default project.
func NewService(store *store.Store, sandboxes SandboxCatalogService, poolManager *pools.ControlPlane, configured Configured, defaultUserID string) *Service {
	return &Service{store: store, sandboxes: sandboxes, pools: poolManager, configured: configured, defaultUserID: defaultUserID}
}

func (s *Service) ListSandboxProviderCatalogItems(context.Context) ([]services.SandboxProviderCatalogItem, error) {
	items := s.sandboxes.ListSandboxProviderCatalog()
	out := make([]services.SandboxProviderCatalogItem, 0, len(items))
	for _, item := range items {
		out = append(out, providerCatalogItemToService(item))
	}
	return out, nil
}

func providerCatalogItemToService(item SandboxProviderCatalogItem) services.SandboxProviderCatalogItem {
	out := services.SandboxProviderCatalogItem{
		ID:           item.ID,
		Name:         item.Name,
		Capabilities: providerStatusToService(item.Capabilities),
	}
	if item.Icon != "" {
		out.Icon = services.OptString{Value: item.Icon, Set: true}
	}
	if item.Description != "" {
		out.Description = services.OptString{Value: item.Description, Set: true}
	}
	if item.ConfigFields != nil {
		fields := make([]services.ProviderConfigField, 0, len(item.ConfigFields))
		for _, field := range item.ConfigFields {
			fields = append(fields, providerConfigFieldToService(field))
		}
		out.ConfigFields = services.OptNilProviderConfigFieldArray{Value: fields, Set: true}
	}
	return out
}

func providerConfigFieldToService(field sandboxesvc.ProviderConfigField) services.ProviderConfigField {
	out := services.ProviderConfigField{
		Key:   field.Key,
		Label: field.Label,
		Type:  field.Type,
	}
	description := field.Description
	if field.Privileged {
		// A write of it is held to the endpoint policy (checkPrivilegedWrite),
		// whatever the provider's own description says it takes.
		description = strings.TrimSpace(description + " " + sandbox.EndpointRule)
	}
	if description != "" {
		out.Description = services.OptString{Value: description, Set: true}
	}
	if field.Placeholder != "" {
		out.Placeholder = services.OptString{Value: field.Placeholder, Set: true}
	}
	if field.Required {
		out.Required = services.OptBool{Value: field.Required, Set: true}
	}
	if field.Advanced {
		out.Advanced = services.OptBool{Value: field.Advanced, Set: true}
	}
	if field.Immutable {
		out.Immutable = services.OptBool{Value: field.Immutable, Set: true}
	}
	if field.Default != "" {
		out.Default = services.OptString{Value: field.Default, Set: true}
	}
	if field.Privileged {
		out.Privileged = services.OptBool{Value: field.Privileged, Set: true}
	}
	return out
}

func providerStatusToService(status sandboxesvc.ProviderStatus) services.ProviderStatus {
	out := services.ProviderStatus{
		Available: status.Available,
		State:     status.State,
	}
	if status.Message != "" {
		out.Message = services.OptString{Value: status.Message, Set: true}
	}
	if status.Details != nil {
		if data, err := json.Marshal(status.Details); err == nil {
			out.Details = data
		}
	}
	return out
}

// HasSandboxProviderType reports whether this server can build an instance of
// the provider type (sandbox.ProviderManager.Buildable).
func (s *Service) HasSandboxProviderType(providerType string) bool {
	return s.sandboxes.SandboxProviderManager().Buildable(providerType)
}

func (s *Service) ListSandboxProviderInstances(ctx context.Context, projectID string) ([]model.SandboxProviderInstance, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	providers, err := s.store.ListSandboxProviderInstances(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range providers {
		s.readSecretFields(ctx, &providers[i])
	}
	return providers, nil
}

func (s *Service) CreateSandboxProviderInstance(ctx context.Context, projectID string, input services.CreateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	if strings.TrimSpace(input.Type) == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "type is required")
	}
	if err := services.CheckName("provider", input.Name); err != nil {
		return nil, err
	}
	manager := s.sandboxes.SandboxProviderManager()
	config := services.RawMessage(input.Config)
	if err := manager.ValidateProviderConfig(input.Type, config, false); err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if _, err := s.checkPrivilegedWrite(ctx, input.Type, nil, config, nil); err != nil {
		return nil, err
	}
	plain, sealed, err := s.splitConfig(input.Type, config, nil)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	provider := &model.SandboxProviderInstance{ProjectID: projectID, Type: input.Type, Name: input.Name, Config: model.RawJSON(plain)}
	var warnings []string
	if marked, ok := input.DefaultForNewProjects.Get(); ok && marked {
		if warnings, err = s.markDefault(ctx, provider, marked); err != nil {
			return nil, err
		}
	}
	created, err := s.create(ctx, provider, sealed)
	if err != nil {
		return nil, err
	}
	created.Warnings = warnings
	return created, nil
}

// CopyDefaultProviderInstance gives a project a copy of an instance the
// operator marked default (ADR 26-12-14-049 §6). The config is the operator's,
// already held to the endpoint policy, so it is carried as it is stored.
func (s *Service) CopyDefaultProviderInstance(ctx context.Context, source model.SandboxProviderInstance, projectID string) (*model.SandboxProviderInstance, error) {
	if !s.HasSandboxProviderType(source.Type) {
		return nil, fmt.Errorf("this server has no %q provider", source.Type)
	}
	sealed, err := s.store.OpenSandboxProviderSecrets(ctx, &source)
	if err != nil {
		return nil, err
	}
	provider := &model.SandboxProviderInstance{
		ProjectID:        projectID,
		Type:             source.Type,
		Name:             services.PrintableName(source.Name),
		Config:           source.Config,
		CarriedEndpoints: slices.Clone(source.CarriedEndpoints),
		CopiedDefault:    true,
		// A copy is the API's, whoever keeps its source: a later change in
		// the server configuration file does not reach it (ADR 26-12-21-261
		// §6).
		ManagedBy: model.ProviderManagedByAPI,
	}
	return s.create(ctx, provider, sealed)
}

// markDefault sets whether each project a person creates gets a copy of
// provider, which is the operator's to say, and returns what marking it
// trusts people with.
func (s *Service) markDefault(ctx context.Context, provider *model.SandboxProviderInstance, marked bool) ([]string, error) {
	if principal, ok := auth.PrincipalFromContext(ctx); !ok || principal.Type != auth.PrincipalTypeUser || principal.Asserted() {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "only the operator marks a provider as a default for new projects")
	}
	provider.DefaultForNewProjects = marked
	if !marked {
		return nil, nil
	}
	if s.sandboxes.SandboxProviderManager().RunsOnServerHost(provider.Type) {
		return []string{"every person who can sign in gets this provider, and someone who breaks out of one of its sandboxes reaches the machine this server runs on"}, nil
	}
	if definition, _ := s.sandboxes.SandboxProviderManager().GetProviderDefinition(provider.Type); definition.SharedAccount {
		return []string{"every copy of this provider uses one account, whose machines can control each other: someone who breaks out of a sandbox onto one could reach other people's projects"}, nil
	}
	return nil, nil
}

// create writes provider and resolves it.
func (s *Service) create(ctx context.Context, provider *model.SandboxProviderInstance, sealed map[string]json.RawMessage) (*model.SandboxProviderInstance, error) {
	projectID := provider.ProjectID
	manager := s.sandboxes.SandboxProviderManager()
	if err := store.SetSandboxProviderSecrets(provider, sealed); err != nil {
		return nil, err
	}
	// The project first, as the configuration file's apply takes it, then
	// the name: a provider the file keeps holds its name (ADR 26-12-21-261
	// §6). The check is the API's; the store writes what it is given.
	err := s.store.Transaction(ctx, func(tx *store.Store, _ *gorm.DB) error {
		if err := tx.LockProject(ctx, projectID); err != nil {
			return err
		}
		if err := refuseManagedName(ctx, tx, provider); err != nil {
			return err
		}
		return tx.CreateSandboxProviderInstance(ctx, provider)
	})
	if err != nil {
		return nil, err
	}
	// The row is written first because resolving keys the provider cache on its
	// ID and runs provider I/O that must not hold the write transaction. A
	// create that fails leaves nothing behind, so the row goes again, even when
	// the resolve failed because the request's context ended. The config has
	// passed validation, so a resolve that fails is the backend not coming up:
	// a 502, not the caller's input.
	if _, err := manager.ResolveInstance(ctx, provider); err != nil {
		resolveErr := apperrors.NewStatusError(http.StatusBadGateway, err.Error())
		if deleteErr := s.store.DeleteSandboxProviderInstance(context.WithoutCancel(ctx), projectID, provider.ID, provider.ManagedBy); deleteErr != nil {
			return nil, errors.Join(resolveErr, fmt.Errorf("remove provider instance %s that did not resolve: %w", provider.ID, deleteErr))
		}
		return nil, resolveErr
	}
	return s.getWithSecretFields(ctx, projectID, provider.ID)
}

func (s *Service) GetSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error) {
	provider, err := s.getWithSecretFields(ctx, projectID, providerID)
	if err != nil {
		return nil, apperrors.NotFound(err, "provider instance not found")
	}
	return provider, nil
}

// getWithSecretFields reads a provider instance as the API answers with it:
// its config, which holds no secret field, and the names of the secret fields
// that have a value.
func (s *Service) getWithSecretFields(ctx context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error) {
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, providerID)
	if err != nil {
		return nil, err
	}
	s.readSecretFields(ctx, provider)
	return provider, nil
}

// readSecretFields makes provider what a read answers with (ADR 26-10-31-694
// §2): its config without any secret field, and SecretFields, the secret
// fields its row seals a value for. A secret field still in the stored config
// — a row the startup migration could not move, or one an older server wrote
// — is taken out of the answer as well; it fails the instance's resolve.
//
// A row whose sealed fields do not open is that instance's problem, as one
// that does not resolve is: it is logged and answered with no secretFields,
// so that the listing, and the update or delete that would mend it, still
// work.
func (s *Service) readSecretFields(ctx context.Context, provider *model.SandboxProviderInstance) {
	definition, _ := s.sandboxes.SandboxProviderManager().GetProviderDefinition(provider.Type)
	provider.Config = model.RawJSON(withoutSecretFields(json.RawMessage(provider.Config), definition.SecretFields()))
	sealed, err := s.store.OpenSandboxProviderSecrets(ctx, provider)
	if err != nil {
		slog.ErrorContext(ctx, "provider instance's secret fields did not open", "project", provider.ProjectID, "provider", provider.ID, "error", err)
		return
	}
	provider.SecretFields = slices.Sorted(maps.Keys(sealed))
}

// withoutSecretFields is config with the secret keys taken out. A config that
// is not an object, or holds none of them, is returned as it is.
func withoutSecretFields(config json.RawMessage, secretKeys []string) json.RawMessage {
	var fields map[string]json.RawMessage
	if len(secretKeys) == 0 || len(config) == 0 || json.Unmarshal(config, &fields) != nil {
		return config
	}
	removed := false
	for _, key := range secretKeys {
		if _, ok := sandbox.DeleteConfigValue(fields, key); ok {
			removed = true
		}
	}
	if !removed {
		return config
	}
	if len(fields) == 0 {
		return nil
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return data
}

// splitConfig splits a config a caller wrote into the config stored in the
// clear and the secret fields sealed apart from it, by the secret fields the
// provider's definition declares (ADR 26-10-31-694 §§1, 2). kept is what is
// sealed already: a secret field the config leaves out keeps its value there,
// a value replaces it, and null clears it. Only an object
// can be split; an empty config is an empty object.
func (s *Service) splitConfig(providerType string, config json.RawMessage, kept map[string]json.RawMessage) (json.RawMessage, map[string]json.RawMessage, error) {
	sealed := maps.Clone(kept)
	if sealed == nil {
		sealed = map[string]json.RawMessage{}
	}
	if len(bytes.TrimSpace(config)) == 0 {
		return nil, sealed, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(config, &fields); err != nil {
		return nil, nil, fmt.Errorf("provider config must be a JSON object: %w", err)
	}
	definition, _ := s.sandboxes.SandboxProviderManager().GetProviderDefinition(providerType)
	secretKeys := definition.SecretFields()
	if !slices.ContainsFunc(secretKeys, func(key string) bool { _, ok := sandbox.ConfigValue(fields, key); return ok }) {
		return config, sealed, nil
	}
	for _, key := range secretKeys {
		value, ok := sandbox.DeleteConfigValue(fields, key)
		if !ok {
			continue
		}
		if clearsSecretField(value) {
			delete(sealed, key)
			continue
		}
		sealed[key] = value
	}
	if len(fields) == 0 {
		return nil, sealed, nil
	}
	plain, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, err
	}
	return plain, sealed, nil
}

// clearsSecretField reports whether a secret field's value in a write clears
// it: null. Any other value replaces it.
func clearsSecretField(value json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}

func (s *Service) UpdateSandboxProviderInstance(ctx context.Context, projectID, providerID string, input services.UpdateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error) {
	var warnings []string
	// The row is read locked and written back whole in one transaction: the
	// sealed fields an update keeps are read from it, and a read on the root
	// store, which may be a lagging replica, or an unlocked read beside a
	// concurrent rotation, would write back a key it had just replaced
	// (store/REVIEW.md).
	err := s.store.Transaction(ctx, func(tx *store.Store, txDB *gorm.DB) error {
		// The project first, as the configuration file's apply takes it,
		// so the two never wait on each other's rows.
		if err := tx.LockProject(ctx, projectID); err != nil {
			return apperrors.NotFound(err, "provider instance not found")
		}
		provider, err := tx.LockSandboxProviderInstance(ctx, projectID, providerID)
		if err != nil {
			return apperrors.NotFound(err, "provider instance not found")
		}
		if provider.ManagedBy == model.ProviderManagedByConfig {
			return managedRefusal(provider)
		}
		if name, ok := input.Name.Get(); ok {
			if err := services.CheckName("provider", name); err != nil {
				return err
			}
			provider.Name = name
		}
		if len(input.Config) > 0 {
			if err := s.updateConfig(ctx, tx, provider, services.RawMessage(input.Config)); err != nil {
				return err
			}
		}
		if disabled, ok := input.Disabled.Get(); ok {
			provider.Disabled = disabled
		}
		if marked, ok := input.DefaultForNewProjects.Get(); ok {
			if warnings, err = s.markDefault(ctx, provider, marked); err != nil {
				return err
			}
		}
		if err := refuseManagedName(ctx, tx, provider); err != nil {
			return err
		}
		if err := tx.UpdateSandboxProviderInstance(ctx, provider); err != nil {
			return err
		}
		if len(input.Config) == 0 || s.pools == nil {
			return nil
		}
		// A changed credential or endpoint is new intent for the pools it
		// serves: a pool failing on the old one is retried now.
		poolRows, err := tx.ListPoolsForProviderInstance(ctx, projectID, providerID)
		if err != nil {
			return err
		}
		for i := range poolRows {
			if err := s.pools.MarkPoolTx(ctx, txDB, projectID, poolRows[i].ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	updated, err := s.getWithSecretFields(ctx, projectID, providerID)
	if err != nil {
		return nil, err
	}
	updated.Warnings = warnings
	return updated, nil
}

// updateConfig replaces provider's config with config, keeping each secret
// field config leaves out (ADR 26-10-31-694 §2).
func (s *Service) updateConfig(ctx context.Context, tx *store.Store, provider *model.SandboxProviderInstance, config json.RawMessage) error {
	kept, err := tx.OpenSandboxProviderSecrets(ctx, provider)
	if err != nil {
		return err
	}
	plain, sealed, err := s.splitConfig(provider.Type, config, kept)
	if err != nil {
		return apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	// Validated whole, with the secret fields it keeps, as a create is.
	joined, err := sandbox.JoinProviderConfig(plain, sealed)
	if err != nil {
		return apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if err := s.sandboxes.SandboxProviderManager().ValidateProviderConfig(provider.Type, joined, false); err != nil {
		return apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	// No secret field is immutable: a key changes while pools stand, which
	// is what rotating it is.
	if err := s.refuseImmutableChange(ctx, tx, provider, plain); err != nil {
		return err
	}
	carried, err := s.checkPrivilegedWrite(ctx, provider.Type, provider.Config, config, provider.CarriedEndpoints)
	if err != nil {
		return err
	}
	provider.CarriedEndpoints = carried
	provider.Config = model.RawJSON(plain)
	return store.SetSandboxProviderSecrets(provider, sealed)
}

// refuseImmutableChange refuses a config that changes a field the provider
// declares immutable while the instance has pools. The field decides what made
// the pools' hosts or where their disks are, and the provider could not find
// those hosts or disks under a new value. Once the pools are gone, any change
// is allowed, as a delete is (DeleteSandboxProviderInstance).
func (s *Service) refuseImmutableChange(ctx context.Context, tx *store.Store, provider *model.SandboxProviderInstance, config json.RawMessage) error {
	definition, ok := s.sandboxes.SandboxProviderManager().GetProviderDefinition(provider.Type)
	if !ok {
		return nil
	}
	var changed []string
	for _, field := range definition.ConfigFields {
		if !field.Immutable {
			continue
		}
		before, err := configValue(provider.Config, field.Key)
		if err != nil {
			return err
		}
		after, err := configValue(config, field.Key)
		if err != nil {
			return err
		}
		if before != after {
			changed = append(changed, field.Key)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	pools, err := tx.ListPoolsForProviderInstance(ctx, provider.ProjectID, provider.ID)
	if err != nil {
		return err
	}
	if len(pools) > 0 {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("%s cannot change while the provider instance has pools; deleting a pool deletes its disks", strings.Join(changed, ", ")))
	}
	return nil
}

// configValue is one field of a provider config, at its key's path,
// compacted, so that formatting does not read as a change. An absent field is
// empty.
func configValue(config []byte, key string) (string, error) {
	if len(config) == 0 {
		return "", nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(config, &fields); err != nil {
		return "", fmt.Errorf("decode provider config: %w", err)
	}
	value, ok := sandbox.ConfigValue(fields, key)
	if !ok {
		return "", nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, value); err != nil {
		return "", fmt.Errorf("decode provider config %s: %w", key, err)
	}
	return compact.String(), nil
}

func (s *Service) DeleteSandboxProviderInstance(ctx context.Context, projectID, providerID string) error {
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, providerID)
	if err != nil {
		return apperrors.NotFound(err, "provider instance not found")
	}
	if provider.ManagedBy == model.ProviderManagedByConfig {
		return managedRefusal(provider)
	}
	// Pools bind to a provider instance immutably, so a provider instance with
	// pools cannot be deleted; sandboxes hang off the pools.
	pools, err := s.store.ListPoolsForProviderInstance(ctx, projectID, providerID)
	if err != nil {
		return err
	}
	if len(pools) > 0 {
		return apperrors.NewStatusError(http.StatusConflict, "provider instance has pools")
	}
	// The API's alone: one the file took over since the read above is left.
	err = s.store.DeleteSandboxProviderInstance(ctx, projectID, providerID, model.ProviderManagedByAPI)
	if errors.Is(err, store.ErrProviderManaged) {
		return apperrors.NewStatusError(http.StatusConflict, err.Error())
	}
	return apperrors.NotFound(err, "provider instance not found")
}

// managedRefusal is the API's answer to a change of a provider the server
// configuration file keeps (ADR 26-12-21-261 §6).
func managedRefusal(provider *model.SandboxProviderInstance) error {
	return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("provider %s is kept by the server configuration file (server.yaml): change its entry there and restart the server", provider.Name))
}

// refuseManagedName refuses an API provider that would take the name of one
// the server configuration file keeps in its project (ADR 26-12-21-261 §6).
// Call it on a transaction holding the project's row.
func refuseManagedName(ctx context.Context, tx *store.Store, provider *model.SandboxProviderInstance) error {
	taken, err := tx.ConfigManagedProviderNamed(ctx, provider.ProjectID, provider.Name, provider.ID)
	if err != nil {
		return err
	}
	if taken {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("another provider of the project is named %s, and the server configuration file (server.yaml) keeps it: choose another name", provider.Name))
	}
	return nil
}

// providerCheckTimeout bounds one check (ADR 26-11-15-089 §1). A check
// still running then is unreachable: nothing answered in time.
var providerCheckTimeout = 60 * time.Second

// CheckSandboxProviderInstance asks the instance's provider whether it
// reaches what its pools need, and makes nothing (ADR 26-11-15-089). A failed
// check is the answer, not an error: an error is the check not being run (no
// such instance). Nothing is stored (§2).
func (s *Service) CheckSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*services.ProviderCheck, error) {
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, providerID)
	if err != nil {
		return nil, apperrors.NotFound(err, "provider instance not found")
	}
	checkCtx, cancel := context.WithTimeout(ctx, providerCheckTimeout)
	defer cancel()
	err = s.sandboxes.SandboxProviderManager().CheckInstance(checkCtx, provider)
	// The caller hanging up is not the provider's answer.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	check := &services.ProviderCheck{CheckedAt: time.Now().UTC(), Outcome: checkOutcome(checkCtx, err)}
	if err != nil {
		check.Message = services.OptString{Value: err.Error(), Set: true}
	}
	return check, nil
}

// checkOutcome reads a check's error (ADR 26-11-15-089 §3): nothing
// answering, marked sandbox.ErrPoolNotReachable or ErrProviderNotReachable or
// cut off by the check's bound, is unreachable, and anything else is a
// refusal.
func checkOutcome(ctx context.Context, err error) services.ProviderCheckOutcome {
	switch {
	case err == nil:
		return serverapi.ProviderCheckOutcomeOk
	case errors.Is(err, sandbox.ErrPoolNotReachable), errors.Is(err, sandbox.ErrProviderNotReachable), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return serverapi.ProviderCheckOutcomeUnreachable
	default:
		return serverapi.ProviderCheckOutcomeRefused
	}
}

// EnsureExistingSandboxProviderInstances resolves each persisted provider
// instance this run has not tried yet, as it now is: at startup, every one.
// The server runs it again every poll while it runs, since an instance
// created or changed through another server sharing the database is not
// resolved here otherwise: resolving one is what has this server watch its
// pools' control-plane channels, to take one over when the server dialing it
// goes, and what rebuilds a provider this server built from an older config.
//
// An instance that does not resolve is logged and does not fail the start: it
// belongs to one project, and a server that will not start cannot serve the
// API that would disable or delete it. Its pools are marked instead, so their
// reconciles retry the resolve with backoff and carry the error.
func (s *Service) EnsureExistingSandboxProviderInstances(ctx context.Context) error {
	// Versions only, in one query: a poll that finds nothing new reads no
	// config and makes no query per project.
	versions, err := s.store.ListSandboxProviderInstanceVersions(ctx)
	if err != nil {
		return err
	}
	s.triedMu.Lock()
	defer s.triedMu.Unlock()
	if s.tried == nil {
		s.tried = map[string]triedInstance{}
	}
	listed := map[string]struct{}{}
	for _, version := range versions {
		listed[version.ID] = struct{}{}
		tried, ok := s.tried[version.ID]
		sameVersion := ok && tried.revision == version.Revision
		if sameVersion && (!tried.failed || time.Now().Before(tried.retryAt)) {
			continue
		}
		// A disabled instance is resolved like an enabled one: its pools
		// keep working (ADR 26-11-22-507 §1). One whose type this server
		// cannot build has nothing to resolve, and its pools are not
		// converged (§2).
		if !s.sandboxes.SandboxProviderManager().Buildable(version.Type) {
			continue
		}
		provider, err := s.store.GetSandboxProviderInstance(ctx, version.ProjectID, version.ID)
		if errors.Is(err, apperrors.ErrNotFound) {
			// Deleted since it was listed.
			continue
		}
		if err != nil {
			return err
		}
		if _, err := s.sandboxes.SandboxProviderManager().ResolveInstance(ctx, provider); err != nil {
			backoff := resolveRetry
			if sameVersion {
				backoff = min(tried.backoff*2, resolveRetryMax)
			}
			s.tried[provider.ID] = triedInstance{revision: provider.Revision, failed: true, retryAt: time.Now().Add(backoff), backoff: backoff}
			if sameVersion {
				// Its pools were marked when this version first failed,
				// and their reconciles retry it with their own backoff.
				continue
			}
			slog.Error("sandbox provider instance did not resolve", "project", provider.ProjectID, "provider", provider.ID, "type", provider.Type, "error", err)
			if err := s.EnqueueProviderPools(ctx, provider.ProjectID, provider.ID); err != nil {
				// Tried again on the next run: nothing retries it now.
				delete(s.tried, provider.ID)
				return err
			}
			continue
		}
		s.tried[provider.ID] = triedInstance{revision: provider.Revision}
	}
	for id := range s.tried {
		if _, ok := listed[id]; !ok {
			delete(s.tried, id)
		}
	}
	return nil
}

func (s *Service) EnqueueProviderPools(ctx context.Context, projectID, providerID string) error {
	poolRows, err := s.store.ListPoolsForProviderInstance(ctx, projectID, providerID)
	if err != nil {
		return err
	}
	for i := range poolRows {
		if err := s.pools.SchedulePoolReconciliation(ctx, projectID, poolRows[i].ID); err != nil {
			return err
		}
	}
	return nil
}

// checkPrivilegedWrite holds a write of written over before (the stored
// config; nil on a create) to ADR 26-11-11-080 §§3–4, for each Privileged
// field it sets or changes: the write carries every secret field of the
// provider, so a sealed secret is only ever sent where someone who supplied
// it pointed it, and the new endpoint is one the server's endpoint policy
// allows. A field left as it is (a key rotated, a policy changed) is not
// checked again. It returns carried without the keys of the fields the write
// changed: a value written over a carried one is checked as any other.
func (s *Service) checkPrivilegedWrite(ctx context.Context, providerType string, before []byte, written json.RawMessage, carried []string) ([]string, error) {
	manager := s.sandboxes.SandboxProviderManager()
	definition, ok := manager.GetProviderDefinition(providerType)
	if !ok {
		return carried, nil
	}
	var fields map[string]json.RawMessage
	if len(bytes.TrimSpace(written)) > 0 {
		if err := json.Unmarshal(written, &fields); err != nil {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("provider config must be a JSON object: %v", err))
		}
	}
	var changed []string
	for _, field := range definition.ConfigFields {
		if !field.Privileged {
			continue
		}
		was, err := configValue(before, field.Key)
		if err != nil {
			return nil, err
		}
		now, err := configValue(written, field.Key)
		if err != nil {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
		}
		if was == now {
			continue
		}
		changed = append(changed, field.Key)
		if now == "" {
			continue
		}
		var endpoint string
		if err := json.Unmarshal([]byte(now), &endpoint); err != nil {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("%s must be text", field.Key))
		}
		if err := manager.EndpointPolicy().CheckEndpoint(ctx, endpoint, false); err != nil {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("%s: %v", field.Key, err))
		}
	}
	if len(changed) == 0 {
		return carried, nil
	}
	var missing []string
	for _, key := range definition.SecretFields() {
		if value, ok := sandbox.ConfigValue(fields, key); !ok || clearsSecretField(value) {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("%s changes where this provider's secrets are sent, so the same write must carry %s", strings.Join(changed, ", "), strings.Join(missing, ", ")))
	}
	return slices.DeleteFunc(slices.Clone(carried), func(key string) bool { return slices.Contains(changed, key) }), nil
}
