package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Configured is the server configuration file's providers (ADR 26-12-21-261):
// those it keeps on the default user's default project, and those it keeps on
// the projects it names by ID, their secrets read.
type Configured struct {
	Default   []config.ConfiguredProvider
	ByProject map[string][]config.ConfiguredProvider
}

// configuredEntry is one of the file's providers as PrepareConfiguredProviders
// checked it.
type configuredEntry struct {
	config.ConfiguredProvider
	// path is where the entry is in the file, which every message about it
	// names: projects.<handle>.providers.<name>.
	path string
	// fromDefault is whether it is under the default handle, whose conflicts
	// refuse a change of the default project (§7).
	fromDefault bool
	// endpoints is the endpoint policy's refusal of each Privileged field the
	// entry sets, by key, or nil where the policy allows it. It is checked
	// once, before any transaction, since a check resolves the name (§5).
	endpoints map[string]error
}

// endpointCheckTimeout bounds one endpoint's check at startup: a name that
// does not resolve in it is treated as one that does not resolve (§5).
const endpointCheckTimeout = 10 * time.Second

// PrepareConfiguredProviders checks each of the file's providers against what
// this server builds (ADR 26-12-21-261 §1): a type it cannot build, a secret
// field written in the config, a secret that is not a secret field of the
// type, a config the provider refuses or that has a field the provider does
// not read, or a Privileged field that is not text. Any of them is an error,
// naming the entry, and the server does not start. It also checks each
// endpoint an entry sets against the server's endpoint policy, which the
// apply reads where the entry sets or changes it (§5): a name that does not
// resolve now is not a refusal.
//
// It runs at startup, before ApplyConfiguredProviders, and nothing else
// writes what it sets.
func (s *Service) PrepareConfiguredProviders(ctx context.Context) error {
	manager := s.sandboxes.SandboxProviderManager()
	prepare := func(handle string, providers []config.ConfiguredProvider) ([]configuredEntry, error) {
		var out []configuredEntry
		for _, provider := range providers {
			entry := configuredEntry{
				ConfiguredProvider: provider,
				path:               fmt.Sprintf("projects.%s.providers.%s", handle, provider.Name),
				fromDefault:        handle == config.DefaultProjectHandle,
			}
			if err := s.checkConfiguredEntry(ctx, manager, &entry); err != nil {
				return nil, fmt.Errorf("%s: %w", entry.path, err)
			}
			out = append(out, entry)
		}
		return out, nil
	}
	defaults, err := prepare(config.DefaultProjectHandle, s.configured.Default)
	if err != nil {
		return err
	}
	byProject := map[string][]configuredEntry{}
	for _, projectID := range slices.Sorted(maps.Keys(s.configured.ByProject)) {
		entries, err := prepare(projectID, s.configured.ByProject[projectID])
		if err != nil {
			return err
		}
		byProject[projectID] = entries
	}
	s.configuredDefault, s.configuredByProject, s.configuredPrepared = defaults, byProject, true
	return nil
}

func (s *Service) checkConfiguredEntry(ctx context.Context, manager *sandbox.ProviderManager, entry *configuredEntry) error {
	if !manager.Buildable(entry.Type) {
		return fmt.Errorf("this server has no %q provider", entry.Type)
	}
	definition, _ := manager.GetProviderDefinition(entry.Type)
	secretKeys := definition.SecretFields()
	var fields map[string]json.RawMessage
	if len(entry.Config) > 0 {
		if err := json.Unmarshal(entry.Config, &fields); err != nil {
			return fmt.Errorf("config is an object: %w", err)
		}
	}
	for _, key := range secretKeys {
		if _, ok := sandbox.ConfigValue(fields, key); ok {
			return fmt.Errorf("config.%s is a secret field: a secret is not written in this file; read it from a file or a variable under secrets", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(entry.Secrets)) {
		if !slices.Contains(secretKeys, key) {
			if len(secretKeys) == 0 {
				return fmt.Errorf("secrets.%s: the %s provider has no secret field", key, entry.Type)
			}
			return fmt.Errorf("secrets.%s is not a secret field of the %s provider, whose secret fields are %s", key, entry.Type, strings.Join(secretKeys, ", "))
		}
	}
	joined, err := sandbox.JoinProviderConfig(entry.Config, entry.Secrets)
	if err != nil {
		return err
	}
	if err := manager.ValidateProviderConfig(entry.Type, joined, true); err != nil {
		return err
	}
	entry.endpoints = map[string]error{}
	for _, field := range definition.ConfigFields {
		if !field.Privileged {
			continue
		}
		raw, ok := sandbox.ConfigValue(fields, field.Key)
		if !ok {
			continue
		}
		var endpoint string
		if err := json.Unmarshal(raw, &endpoint); err != nil {
			return fmt.Errorf("config.%s is text", field.Key)
		}
		checkCtx, cancel := context.WithTimeout(ctx, endpointCheckTimeout)
		err := manager.EndpointPolicy().CheckEndpoint(checkCtx, endpoint, false)
		cancel()
		// A name that does not resolve now is a backend that is down, not a
		// refusal: the policy is held again at every dial (§5).
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			err = nil
		}
		entry.endpoints[field.Key] = err
	}
	return nil
}

// configConflict is one entry the apply did not apply, and why (§5).
type configConflict struct {
	path        string
	fromDefault bool
	message     string
}

func (c configConflict) String() string {
	return fmt.Sprintf("%s: %s; the provider is left as it was", c.path, c.message)
}

// ApplyConfiguredProviders makes every project's providers match the server
// configuration file, at startup, in one transaction
// (ApplyConfiguredProvidersTx). A conflict does not stop the server: it is
// logged, and returned for the startup warnings (§5).
func (s *Service) ApplyConfiguredProviders(ctx context.Context) ([]string, error) {
	var conflicts []configConflict
	err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		var err error
		conflicts, err = s.applyConfiguredProviders(ctx, txStore, txDB)
		return err
	})
	if err != nil {
		return nil, err
	}
	warnings := make([]string, 0, len(conflicts))
	for _, conflict := range conflicts {
		slog.WarnContext(ctx, "the server configuration file's provider was not applied", "entry", conflict.path, "conflict", conflict.message)
		warnings = append(warnings, conflict.String())
	}
	return warnings, nil
}

// ApplyConfiguredProvidersTx makes every project's providers match the
// server configuration file in the caller's transaction, as
// ApplyConfiguredProviders does, but refuses with a 409, naming each, a
// conflict of an entry under default: the caller is moving the default
// project, and the move does not happen (ADR 26-12-21-261 §7). A conflict of
// an entry named by ID is logged and left, as at startup.
func (s *Service) ApplyConfiguredProvidersTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB) error {
	conflicts, err := s.applyConfiguredProviders(ctx, txStore, txDB)
	if err != nil {
		return err
	}
	var refused []string
	for _, conflict := range conflicts {
		if conflict.fromDefault {
			refused = append(refused, conflict.path+": "+conflict.message)
			continue
		}
		slog.WarnContext(ctx, "the server configuration file's provider was not applied", "entry", conflict.path, "conflict", conflict.message)
	}
	if len(refused) > 0 {
		return apperrors.NewStatusError(http.StatusConflict, "the server configuration file's providers conflict with what the project holds, so the default project does not change: "+strings.Join(refused, "; "))
	}
	return nil
}

// ConfiguredProjectsTx lists the projects ApplyConfiguredProvidersTx locks,
// other than the default project: those the file names by ID, and those
// still holding a provider it kept or a conflict it recorded. A transaction
// that locks other projects first takes these with them, in ID order
// (store.SetDefaultProjectForUser).
func (s *Service) ConfiguredProjectsTx(ctx context.Context, txStore *store.Store) ([]string, error) {
	byProject, kept, err := s.configuredProjects(ctx, txStore)
	if err != nil {
		return nil, err
	}
	return append(slices.Collect(maps.Keys(byProject)), kept...), nil
}

// configuredProjects is what the apply resolves its projects from: the
// entries the file names by project ID, and the projects still holding a
// provider it kept or a conflict it recorded. The apply and
// ConfiguredProjectsTx both read it here, so the projects a default-project
// move locks first are the ones the apply then locks (store/REVIEW.md).
func (s *Service) configuredProjects(ctx context.Context, txStore *store.Store) (map[string][]configuredEntry, []string, error) {
	kept, err := txStore.ListProjectsWithConfiguredProviders(ctx)
	return s.configuredByProject, kept, err
}

// applyConfiguredProviders is the apply (ADR 26-12-21-261 §§3, 4): the
// projects the file names get its providers, and every project holding one
// the file kept lets go of those it no longer names. A project ID that names
// no project is skipped with a warning, as is the default entry when the
// default project is also named by its ID, whose entry applies (ADR
// 26-10-17-271 §2). It contacts no backend.
func (s *Service) applyConfiguredProviders(ctx context.Context, txStore *store.Store, txDB *gorm.DB) ([]configConflict, error) {
	// Unchecked, the file's entries would read as none, and the apply would
	// let go of every provider it keeps.
	if !s.configuredPrepared && (len(s.configured.Default) > 0 || len(s.configured.ByProject) > 0) {
		return nil, errors.New("the server configuration file's providers were not checked before they were applied")
	}
	byProject, kept, err := s.configuredProjects(ctx, txStore)
	if err != nil {
		return nil, err
	}
	targets, err := store.ResolveConfiguredProjects(ctx, txStore, "providers", s.defaultUserID, byProject, s.configuredDefault, kept)
	if err != nil {
		return nil, err
	}
	projectIDs := slices.Sorted(maps.Keys(targets))
	if err := txStore.LockProjectProviders(ctx, projectIDs...); err != nil {
		return nil, err
	}
	var conflicts []configConflict
	for _, projectID := range projectIDs {
		projectConflicts, err := s.applyProjectProviders(ctx, txStore, txDB, projectID, targets[projectID])
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", projectID, err)
		}
		conflicts = append(conflicts, projectConflicts...)
	}
	return conflicts, nil
}

// applyProjectProviders makes one project's providers match entries. The
// caller has locked the project and its providers
// (store.LockProjectProviders).
func (s *Service) applyProjectProviders(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID string, entries []configuredEntry) ([]configConflict, error) {
	rows, err := txStore.ListSandboxProviderInstances(ctx, projectID)
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	var conflicts []configConflict
	for _, entry := range entries {
		named[entry.Name] = true
		var kept *model.SandboxProviderInstance
		var fromAPI []*model.SandboxProviderInstance
		for i := range rows {
			if rows[i].Name != entry.Name {
				continue
			}
			if rows[i].ManagedBy == model.ProviderManagedByConfig {
				kept = &rows[i]
			} else {
				fromAPI = append(fromAPI, &rows[i])
			}
		}
		var message string
		switch {
		case kept != nil:
			message, err = s.applyEntry(ctx, txStore, txDB, entry, kept, false)
		case len(fromAPI) == 1:
			message, err = s.applyEntry(ctx, txStore, txDB, entry, fromAPI[0], true)
		case len(fromAPI) > 1:
			// The wrong choice would send the key to another provider's
			// pools, so none is chosen (§3).
			message = fmt.Sprintf("%d providers the API made are named %s; rename or delete all but one", len(fromAPI), entry.Name)
		default:
			message, err = s.createEntry(ctx, txStore, projectID, entry)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.path, err)
		}
		if message != "" {
			conflicts = append(conflicts, configConflict{path: entry.path, fromDefault: entry.fromDefault, message: message})
		}
	}
	for i := range rows {
		row := &rows[i]
		if named[row.Name] {
			continue
		}
		if row.ManagedBy == model.ProviderManagedByConfig {
			if err := s.releaseProvider(ctx, txStore, row); err != nil {
				return nil, err
			}
			continue
		}
		// A conflict recorded when the file named it, which it no longer
		// does: nothing is waiting to be applied to it.
		if row.ConfigConflict != "" {
			if err := txStore.SetSandboxProviderConfigConflict(ctx, projectID, row.ID, ""); err != nil {
				return nil, err
			}
		}
	}
	return conflicts, nil
}

// createEntry makes the provider an entry names, where the project has none
// of its name (§3, step 4). It returns a conflict, writing nothing, when the
// policy refuses an endpoint the entry sets.
func (s *Service) createEntry(ctx context.Context, txStore *store.Store, projectID string, entry configuredEntry) (string, error) {
	if refused := refusedEndpoints(entry, nil); refused != "" {
		return refused, nil
	}
	provider := &model.SandboxProviderInstance{
		ProjectID:             projectID,
		Type:                  entry.Type,
		Name:                  entry.Name,
		Config:                model.RawJSON(entry.Config),
		Disabled:              entry.Disabled,
		DefaultForNewProjects: entry.DefaultForNewProjects,
		ManagedBy:             model.ProviderManagedByConfig,
	}
	if err := store.SetSandboxProviderSecrets(provider, entry.Secrets); err != nil {
		return "", err
	}
	if err := txStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		return "", err
	}
	slog.InfoContext(ctx, "created the server configuration file's provider", "entry", entry.path, "provider", provider.ID)
	return "", nil
}

// applyEntry makes row, the provider the entry found by name, match it: one
// the file keeps already, or, with takeover, the one the API made (§3). It
// writes nothing when nothing differs, and returns a conflict, writing only
// that, when the entry cannot be applied whole (§5).
func (s *Service) applyEntry(ctx context.Context, txStore *store.Store, txDB *gorm.DB, entry configuredEntry, row *model.SandboxProviderInstance, takeover bool) (string, error) {
	pools, err := txStore.ListPoolsForProviderInstance(ctx, row.ProjectID, row.ID)
	if err != nil {
		return "", err
	}
	// Compared as plaintexts (store/REVIEW.md): sealing the same key again
	// gives other bytes. One whose sealed fields do not open has nothing to
	// compare, and the entry's replace it.
	stored, openErr := txStore.OpenSandboxProviderSecrets(ctx, row)
	sameType := row.Type == entry.Type
	sameConfig := sameType && sameJSON(json.RawMessage(row.Config), entry.Config)
	sameSecrets := openErr == nil && sameSecretValues(stored, entry.Secrets)
	if message := s.entryConflict(entry, row, stored, len(pools) > 0, takeover, sameConfig); message != "" {
		if row.ConfigConflict != message {
			if err := txStore.SetSandboxProviderConfigConflict(ctx, row.ProjectID, row.ID, message); err != nil {
				return "", err
			}
		}
		return message, nil
	}
	if !sameType {
		// The type of a provider cannot change in place, and this one has
		// no pools: it is replaced (§5).
		if err := txStore.DeleteSandboxProviderInstance(ctx, row.ProjectID, row.ID, row.ManagedBy); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "replacing a provider whose type the server configuration file changed", "entry", entry.path, "provider", row.ID, "type", row.Type, "newType", entry.Type)
		return s.createEntry(ctx, txStore, row.ProjectID, entry)
	}
	if sameConfig && sameSecrets && row.Disabled == entry.Disabled && row.DefaultForNewProjects == entry.DefaultForNewProjects && !takeover {
		if row.ConfigConflict != "" {
			return "", txStore.SetSandboxProviderConfigConflict(ctx, row.ProjectID, row.ID, "")
		}
		return "", nil
	}
	if takeover {
		slog.InfoContext(ctx, "the server configuration file takes over a provider the API made", "entry", entry.path, "provider", row.ID)
	}
	// The stored bytes are kept when the value is the same: the provider's
	// build key hashes them, and other bytes would rebuild it on every
	// server, powering off its pools' local machines (§3: a takeover
	// rebuilds nothing).
	if !sameConfig {
		// A value carried from the server's environment is the operator's
		// until a write changes its field, as on an API update.
		changed := changedPrivileged(s.definition(entry.Type), json.RawMessage(row.Config), entry.Config)
		row.CarriedEndpoints = slices.DeleteFunc(slices.Clone(row.CarriedEndpoints), func(key string) bool { return slices.Contains(changed, key) })
		row.Config = model.RawJSON(entry.Config)
	}
	if !sameSecrets {
		if err := store.SetSandboxProviderSecrets(row, entry.Secrets); err != nil {
			return "", err
		}
	}
	row.Disabled = entry.Disabled
	row.DefaultForNewProjects = entry.DefaultForNewProjects
	row.ManagedBy = model.ProviderManagedByConfig
	row.ConfigConflict = ""
	if err := txStore.UpdateSandboxProviderInstance(ctx, row); err != nil {
		return "", err
	}
	if (sameConfig && sameSecrets) || s.pools == nil {
		return "", nil
	}
	// A changed credential or endpoint is new intent for the pools it
	// serves, as an API update's is.
	for i := range pools {
		if err := s.pools.MarkPoolTx(ctx, txDB, row.ProjectID, pools[i].ID); err != nil {
			return "", err
		}
	}
	return "", nil
}

// entryConflict is why the entry cannot be applied to row, or empty (§§3, 5).
func (s *Service) entryConflict(entry configuredEntry, row *model.SandboxProviderInstance, stored map[string]json.RawMessage, hasPools, takeover, sameConfig bool) string {
	if hasPools && row.Type != entry.Type {
		return fmt.Sprintf("its type cannot change from %s to %s while it has pools", row.Type, entry.Type)
	}
	definition := s.definition(entry.Type)
	if hasPools && takeover {
		// Taking over never changes the config of a provider with pools: a
		// field left out would be unset, and a stateDir unset would start
		// its pools on new, empty disks.
		var differ []string
		if !sameConfig {
			differ = differingFields(json.RawMessage(row.Config), entry.Config)
		}
		for _, key := range slices.Sorted(maps.Keys(stored)) {
			if _, ok := entry.Secrets[key]; !ok {
				differ = append(differ, "secrets."+key)
			}
		}
		if len(differ) > 0 {
			return fmt.Sprintf("it would take over a provider the API made, which has pools, and change %s; state them as the provider has them, or change the provider through the API first", strings.Join(differ, ", "))
		}
	}
	if hasPools {
		var immutable []string
		for _, field := range definition.ConfigFields {
			if field.Immutable && fieldValue(json.RawMessage(row.Config), field.Key) != fieldValue(entry.Config, field.Key) {
				immutable = append(immutable, field.Key)
			}
		}
		if len(immutable) > 0 {
			return fmt.Sprintf("the provider has pools, so %s cannot change", strings.Join(immutable, ", "))
		}
	}
	before := json.RawMessage(row.Config)
	if row.Type != entry.Type {
		before = nil
	}
	return refusedEndpoints(entry, changedPrivileged(definition, before, entry.Config))
}

// refusedEndpoints names each endpoint field the entry sets among changed
// (every one it sets when changed is nil: a new provider) that the policy
// refuses, or is empty when it refuses none. It names the fields and never
// their values, nor the policy's error, which quotes them: the conflict is
// logged, and the log can leave the host (server/REVIEW.md).
func refusedEndpoints(entry configuredEntry, changed []string) string {
	var refused []string
	for _, key := range slices.Sorted(maps.Keys(entry.endpoints)) {
		if changed != nil && !slices.Contains(changed, key) {
			continue
		}
		if entry.endpoints[key] != nil {
			refused = append(refused, "config."+key)
		}
	}
	if len(refused) == 0 {
		return ""
	}
	return fmt.Sprintf("the server's endpoint policy blocks %s: an endpoint must be reached over TLS at a public address, or be one the server's providerEndpoints setting allows", strings.Join(refused, ", "))
}

// changedPrivileged lists the Privileged fields whose value differs between
// before and after: those a write sets or changes. It is never nil, so that
// refusedEndpoints reads it as a list.
func changedPrivileged(definition sandbox.ProviderDefinition, before, after json.RawMessage) []string {
	changed := []string{}
	for _, field := range definition.ConfigFields {
		if field.Privileged && fieldValue(before, field.Key) != fieldValue(after, field.Key) {
			changed = append(changed, field.Key)
		}
	}
	return changed
}

// releaseProvider lets go of a provider the file kept and no longer names
// (§4): deleted when it has no pools, otherwise returned to the API, with its
// pools, its key and everything else as they are, but no longer copied into
// projects created later.
func (s *Service) releaseProvider(ctx context.Context, txStore *store.Store, row *model.SandboxProviderInstance) error {
	pools, err := txStore.ListPoolsForProviderInstance(ctx, row.ProjectID, row.ID)
	if err != nil {
		return err
	}
	if len(pools) == 0 {
		if err := txStore.DeleteSandboxProviderInstance(ctx, row.ProjectID, row.ID, model.ProviderManagedByConfig); err != nil {
			return err
		}
		slog.InfoContext(ctx, "deleted a provider the server configuration file no longer names", "project", row.ProjectID, "provider", row.ID, "name", row.Name)
		return nil
	}
	row.ManagedBy = model.ProviderManagedByAPI
	row.DefaultForNewProjects = false
	row.ConfigConflict = ""
	if err := txStore.UpdateSandboxProviderInstance(ctx, row); err != nil {
		return err
	}
	poolIDs := make([]string, 0, len(pools))
	for _, pool := range pools {
		poolIDs = append(poolIDs, pool.ID)
	}
	slog.WarnContext(ctx, "the server configuration file no longer names a provider that has pools; it is kept, with its key, and is now changed through the API", "project", row.ProjectID, "provider", row.ID, "name", row.Name, "pools", poolIDs)
	return nil
}

func (s *Service) definition(providerType string) sandbox.ProviderDefinition {
	definition, _ := s.sandboxes.SandboxProviderManager().GetProviderDefinition(providerType)
	return definition
}

// sameJSON reports whether two configs hold the same value, whatever their
// spelling: key order and white space aside, and an empty object the same as
// none.
func sameJSON(a, b json.RawMessage) bool {
	decode := func(raw json.RawMessage) (any, bool) {
		if len(bytes.TrimSpace(raw)) == 0 {
			return map[string]any{}, true
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, false
		}
		if value == nil {
			return map[string]any{}, true
		}
		return value, true
	}
	left, ok := decode(a)
	if !ok {
		return false
	}
	right, ok := decode(b)
	return ok && reflect.DeepEqual(left, right)
}

// sameSecretValues reports whether the sealed fields stored hold exactly the
// entry's values, by key.
func sameSecretValues(stored, entry map[string]json.RawMessage) bool {
	if len(stored) != len(entry) {
		return false
	}
	for key, value := range entry {
		was, ok := stored[key]
		if !ok || !sameJSON(was, value) {
			return false
		}
	}
	return true
}

// fieldValue is a config's field at key's path, compacted, or empty when it
// is absent or the config does not decode: what configValue reads, for a
// config the server checked already.
func fieldValue(config json.RawMessage, key string) string {
	value, err := configValue(config, key)
	if err != nil {
		return ""
	}
	return value
}

// differingFields lists the paths at which two configs differ, as dotted
// keys, descending into the objects both have: the fields an entry would
// change.
func differingFields(before, after json.RawMessage) []string {
	var left, right map[string]any
	_ = json.Unmarshal(before, &left)
	_ = json.Unmarshal(after, &right)
	var out []string
	var walk func(prefix string, a, b map[string]any)
	walk = func(prefix string, a, b map[string]any) {
		keys := map[string]bool{}
		for key := range a {
			keys[key] = true
		}
		for key := range b {
			keys[key] = true
		}
		names := slices.Collect(maps.Keys(keys))
		sort.Strings(names)
		for _, key := range names {
			av, aok := a[key]
			bv, bok := b[key]
			if aok && bok {
				am, aIsMap := av.(map[string]any)
				bm, bIsMap := bv.(map[string]any)
				if aIsMap && bIsMap {
					walk(prefix+key+".", am, bm)
					continue
				}
				if reflect.DeepEqual(av, bv) {
					continue
				}
			}
			out = append(out, prefix+key)
		}
	}
	walk("config.", left, right)
	return out
}
