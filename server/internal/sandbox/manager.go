package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// PlatformDefaultProvider returns the default provider type for the OS.
func PlatformDefaultProvider() string {
	if runtime.GOOS == "darwin" {
		return "vz"
	}
	if runtime.GOOS == "windows" {
		return "wslc"
	}
	return "docker"
}

// ProviderFactory builds a provider from a saved provider instance.
type ProviderFactory func(ctx context.Context, instance *model.SandboxProviderInstance) (Provider, error)

// ProviderConfigValidator validates provider-instance configuration. strict
// also refuses a field the provider does not read: the server configuration
// file asks for it, where a misspelled field must be an error (ADR
// 26-12-21-261 §1). The API does not, and ignores one.
type ProviderConfigValidator func(config json.RawMessage, strict bool) error

// PoolOSValidator reports whether a pool on a provider instance of its type,
// configured with config, may name os for its sandboxes (ADR 26-11-11-963
// §1). os is never empty: the caller has read the pool's default.
type PoolOSValidator func(config json.RawMessage, os string) error

// ProviderSecrets opens the sealed half of a provider instance's config: the
// fields its definition types secret, by key (ADR 26-10-31-694 §1). The store
// is the one implementation, since only it holds the sealer.
type ProviderSecrets interface {
	OpenSandboxProviderSecrets(ctx context.Context, instance *model.SandboxProviderInstance) (map[string]json.RawMessage, error)
}

// ProviderManager manages registered providers, definitions, and factories.
type ProviderManager struct {
	mu         sync.RWMutex
	providers  map[string]Provider
	defs       map[string]ProviderDefinition
	factories  map[string]ProviderFactory
	validators map[string]ProviderConfigValidator
	poolOSes   map[string]PoolOSValidator
	cache      map[string]cachedProvider
	// building holds one lock per provider instance, taken across building
	// it, so concurrent first resolves of an instance build it once.
	building  map[string]*sync.Mutex
	defaultID string
	secrets   ProviderSecrets
	// endpoints is where providers' Privileged endpoints may point.
	endpoints EndpointPolicy
}

type cachedProvider struct {
	provider Provider
	built    string // buildKey of the row it was built from
}

// buildKey is what of an instance's row its provider is built from: its type,
// config, sealed fields and carried endpoints. A write that changes none of
// them, such as a rename or turning Disabled on or off, keeps the cached
// provider: rebuilding closes the old one, and a VM-backed provider's Close
// powers its pools' VMs off (ADR 26-11-22-507 §1: disabling changes nothing
// for existing pools).
func buildKey(instance *model.SandboxProviderInstance) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(instance.Type), instance.Config, instance.EncryptedConfig, []byte(strings.Join(instance.CarriedEndpoints, "\x00"))} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(part)))
		h.Write(size[:])
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NewProviderManager creates an empty provider manager. secrets opens what an
// instance's row seals before its provider is built from it.
func NewProviderManager(secrets ProviderSecrets) *ProviderManager {
	return &ProviderManager{
		secrets:    secrets,
		providers:  make(map[string]Provider),
		defs:       make(map[string]ProviderDefinition),
		factories:  make(map[string]ProviderFactory),
		validators: make(map[string]ProviderConfigValidator),
		poolOSes:   make(map[string]PoolOSValidator),
		cache:      make(map[string]cachedProvider),
		building:   make(map[string]*sync.Mutex),
		defaultID:  PlatformDefaultProvider(),
	}
}

// RegisterProvider registers a process-wide provider.
func (m *ProviderManager) RegisterProvider(id string, provider Provider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if provider == nil {
		delete(m.providers, id)
		return
	}
	m.providers[id] = provider
	m.defs[id] = provider.Definition()
}

// RegisterFactory registers a provider-instance factory for a provider type.
func (m *ProviderManager) RegisterFactory(providerType string, factory ProviderFactory) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if factory == nil {
		delete(m.factories, providerType)
		return
	}
	m.factories[providerType] = factory
}

// RegisterProviderConfigValidator registers config validation for a provider type.
func (m *ProviderManager) RegisterProviderConfigValidator(providerType string, validator ProviderConfigValidator) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if validator == nil {
		delete(m.validators, providerType)
		return
	}
	m.validators[providerType] = validator
}

// RegisterPoolOSValidator registers what decides the OS a pool on a provider
// type may name for its sandboxes. A type that registers none hosts only
// linux, as every pool agent's own sandboxes are.
func (m *ProviderManager) RegisterPoolOSValidator(providerType string, validator PoolOSValidator) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if validator == nil {
		delete(m.poolOSes, providerType)
		return
	}
	m.poolOSes[providerType] = validator
}

// SetEndpointPolicy sets where providers' Privileged endpoints may point
// (ADR 26-11-11-080 §3): the server's operator's setting.
func (m *ProviderManager) SetEndpointPolicy(policy EndpointPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endpoints = policy
}

// RunsOnServerHost reports whether pools on a provider of providerType run on
// the machine the server runs on, so that their network is the server's. A
// type nothing defines is taken to, which is the restricted side.
func (m *ProviderManager) RunsOnServerHost(providerType string) bool {
	definition, ok := m.GetProviderDefinition(providerType)
	return !ok || definition.RunsOnServerHost
}

// EndpointPolicy is where providers' Privileged endpoints may point.
func (m *ProviderManager) EndpointPolicy() EndpointPolicy {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.endpoints
}

// RegisterProviderDefinition registers provider metadata without an implementation.
func (m *ProviderManager) RegisterProviderDefinition(id string, definition ProviderDefinition) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defs[id] = definition
}

// SetDefault sets the default provider ID.
func (m *ProviderManager) SetDefault(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultID = id
}

// DefaultProviderName returns the configured default provider ID.
func (m *ProviderManager) DefaultProviderName() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.defaultID
}

// EnsureDefaultAvailable falls back to the first registered provider when the
// configured default is unavailable.
func (m *ProviderManager) EnsureDefaultAvailable() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.providers[m.defaultID]; ok {
		return true
	}
	for id := range m.providers {
		m.defaultID = id
		return true
	}
	return false
}

// GetProvider returns a registered process-wide provider.
func (m *ProviderManager) GetProvider(id string) (Provider, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if id == "" {
		id = m.defaultID
	}
	provider, ok := m.providers[id]
	if !ok {
		return nil, fmt.Errorf("sandbox provider %q not found", id)
	}
	return provider, nil
}

// GetDefault returns the default provider or nil.
func (m *ProviderManager) GetDefault() Provider {
	provider, _ := m.GetProvider("")
	return provider
}

// ListProviders returns registered provider IDs in stable order.
func (m *ProviderManager) ListProviders() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.providers))
	for id := range m.providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// GetProviderDefinition returns provider metadata.
func (m *ProviderManager) GetProviderDefinition(id string) (ProviderDefinition, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if def, ok := m.defs[id]; ok {
		return def, true
	}
	if provider, ok := m.providers[id]; ok {
		return provider.Definition(), true
	}
	return ProviderDefinition{}, false
}

// ListProviderDefinitions returns all known provider definitions.
func (m *ProviderManager) ListProviderDefinitions() map[string]ProviderDefinition {
	m.mu.RLock()
	defer m.mu.RUnlock()
	defs := make(map[string]ProviderDefinition, len(m.defs)+len(m.providers))
	maps.Copy(defs, m.defs)
	for id, provider := range m.providers {
		if _, ok := defs[id]; ok {
			continue
		}
		defs[id] = provider.Definition()
	}
	return defs
}

// GetProviderStatus returns a provider's availability status.
func (m *ProviderManager) GetProviderStatus(id string) (ProviderStatus, bool) {
	m.mu.RLock()
	provider, ok := m.providers[id]
	m.mu.RUnlock()
	if !ok {
		return ProviderStatus{}, false
	}
	return statusFor(provider), true
}

// ListProviderStatuses returns statuses for all registered providers.
func (m *ProviderManager) ListProviderStatuses() map[string]ProviderStatus {
	providers := m.snapshotProviders()
	statuses := make(map[string]ProviderStatus, len(providers))
	for id, provider := range providers {
		statuses[id] = statusFor(provider)
	}
	return statuses
}

// ValidateProviderConfig validates config for a provider type this manager
// can resolve: one with a factory or a registered provider. Any other type is
// refused, because an instance of it could never resolve; a provider
// definition alone does not make a type resolvable. strict also refuses a
// field the provider does not read (ProviderConfigValidator).
func (m *ProviderManager) ValidateProviderConfig(providerType string, config json.RawMessage, strict bool) error {
	m.mu.RLock()
	buildable := m.buildableLocked(providerType)
	validator := m.validators[providerType]
	m.mu.RUnlock()
	if !buildable {
		return fmt.Errorf("unknown sandbox provider type %q", providerType)
	}
	if validator == nil {
		return nil
	}
	return validator(config, strict)
}

// ValidatePoolOS reports whether a pool on a provider instance of the type,
// configured with config, may name os for its sandboxes: the type's validator
// decides, and a type with none takes only linux.
func (m *ProviderManager) ValidatePoolOS(providerType string, config json.RawMessage, os string) error {
	m.mu.RLock()
	validator := m.poolOSes[providerType]
	m.mu.RUnlock()
	if validator != nil {
		return validator(config, os)
	}
	if os != platform.Linux {
		return fmt.Errorf("the %s provider runs only %s sandboxes", providerType, platform.Linux)
	}
	return nil
}

// ResolveForSandbox returns the provider for a sandbox record. Provider
// resolution is sandbox → pool → provider instance, so the caller must attach
// the sandbox's pool with its provider instance loaded.
func (m *ProviderManager) ResolveForSandbox(ctx context.Context, sandbox *model.Sandbox) (Provider, error) {
	if sandbox == nil {
		return nil, fmt.Errorf("sandbox is nil")
	}
	if sandbox.Pool == nil {
		return nil, fmt.Errorf("sandbox %s has no pool attached; load the pool before resolving a provider", sandbox.ID)
	}
	if sandbox.Pool.ProviderInstance == nil {
		return nil, fmt.Errorf("pool %s has no provider instance attached; load it before resolving a provider", sandbox.Pool.ID)
	}
	return m.ResolveInstance(ctx, sandbox.Pool.ProviderInstance)
}

// ResolveInstance returns the provider for a configured provider instance,
// disabled or not: disabled only closes it to new pools, which the pool
// service refuses (ADR 26-11-22-507 §1).
func (m *ProviderManager) ResolveInstance(ctx context.Context, instance *model.SandboxProviderInstance) (Provider, error) {
	if instance == nil {
		return m.GetProvider("")
	}
	if factory := m.factory(instance.Type); factory != nil {
		return m.cachedProvider(ctx, instance, factory)
	}
	return m.GetProvider(instance.Type)
}

// CheckInstance asks the instance's provider whether it reaches what its
// pools need (ADR 26-11-15-089 §3), on the cached provider its pools resolve,
// so a check that passes went the way a pool's create would. A disabled
// instance is resolved and checked like any other (ADR 26-11-22-507 §1). An
// instance that does not build fails its check with that error.
func (m *ProviderManager) CheckInstance(ctx context.Context, instance *model.SandboxProviderInstance) error {
	provider, err := m.ResolveInstance(ctx, instance)
	if err != nil {
		return err
	}
	return provider.Check(ctx)
}

// Buildable reports whether this server can build an instance of the
// provider type at all: a factory or a registered provider serves it. An
// instance of a type that is not buildable here (`unsupported`, a migrated
// `vm` row, a `vz` or `wslc` row on another OS) cannot have anything this
// server could reach, so its pools are not converged and their delete drops
// the row alone (ADR 26-11-22-507 §2). A buildable type whose build fails is
// not this: that is a failure to retry.
func (m *ProviderManager) Buildable(providerType string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.buildableLocked(providerType)
}

// buildableLocked is Buildable for a caller holding m.mu.
func (m *ProviderManager) buildableLocked(providerType string) bool {
	if _, ok := m.factories[providerType]; ok {
		return true
	}
	if providerType == "" {
		providerType = m.defaultID
	}
	_, ok := m.providers[providerType]
	return ok
}

// ListRuntimeSandboxes returns runtime sandboxes from all process-wide providers.
//
// Providers that fail are skipped from the result and included in the returned
// joined error. Callers that can tolerate partial results may use the returned
// sandboxes even when err is non-nil.
func (m *ProviderManager) ListRuntimeSandboxes(ctx context.Context) ([]*Sandbox, error) {
	var sandboxes []*Sandbox
	var errs []error
	for id, provider := range m.snapshotProviders() {
		providerSandboxes, err := provider.List(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("list sandbox provider %q: %w", id, err))
			continue
		}
		sandboxes = append(sandboxes, providerSandboxes...)
	}
	return sandboxes, errors.Join(errs...)
}

// ReconcileProviders runs startup reconciliation on all process-wide providers.
func (m *ProviderManager) ReconcileProviders(ctx context.Context) error {
	var errs []error
	for id, provider := range m.snapshotProviders() {
		if err := provider.Reconcile(ctx); err != nil {
			errs = append(errs, fmt.Errorf("reconcile sandbox provider %q: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// RemoveProjectResources removes provider-managed resources for a project
// across all process-wide providers.
func (m *ProviderManager) RemoveProjectResources(ctx context.Context, projectID string) error {
	var errs []error
	for id, provider := range m.snapshotProviders() {
		if err := provider.RemoveProject(ctx, projectID); err != nil {
			errs = append(errs, fmt.Errorf("remove project resources from sandbox provider %q: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// Shutdown closes every provider, all at once: a VM-backed provider's Close
// powers its VMs off in order, and one instance's wait is no reason for
// another's to start later.
func (m *ProviderManager) Shutdown() {
	var wg sync.WaitGroup
	for _, provider := range m.snapshotAllProviders() {
		wg.Go(func() { closeProvider(provider) })
	}
	wg.Wait()
}

func (m *ProviderManager) factory(providerType string) ProviderFactory {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.factories[providerType]
}

// cachedProvider is the instance's provider, built on first use and again
// whenever the instance's row has changed since.
//
// A build is one at a time per instance, and checks the cache again once it
// holds the instance's lock. Every start resolves each instance from two
// places at once — the reconcile engine, already running, and the startup
// pass over every instance — and a provider built twice had the second close
// the first, which by then was running and might be held: a Docker provider's
// pool watcher had its first scan cut off mid-query. Other instances build
// alongside, since one may wait on a host another does not need.
func (m *ProviderManager) cachedProvider(ctx context.Context, instance *model.SandboxProviderInstance, factory ProviderFactory) (Provider, error) {
	if provider, ok := m.cachedFor(instance); ok {
		return provider, nil
	}
	build := m.buildLock(instance.ID)
	build.Lock()
	defer build.Unlock()
	if provider, ok := m.cachedFor(instance); ok {
		return provider, nil
	}

	resolved, err := m.withSecrets(ctx, instance)
	if err != nil {
		return nil, err
	}
	provider, err := factory(ctx, resolved)
	if err != nil {
		return nil, err
	}
	if err := provider.Initialize(ctx, resolved); err != nil {
		closeProvider(provider)
		return nil, err
	}
	// The previous provider is closed before this one is published, not after:
	// a VM-backed provider's Close powers its VMs off in order, which takes
	// seconds, and the new one starts VMs on the same pool disks. Until it is
	// published every caller misses the cache (the row has moved on) and
	// waits on this build's lock, so no second guest boots on a disk the
	// first still has mounted.
	m.mu.RLock()
	previous := m.cache[instance.ID].provider
	m.mu.RUnlock()
	if previous != nil && previous != provider {
		closeProvider(previous)
	}
	m.mu.Lock()
	m.cache[instance.ID] = cachedProvider{provider: provider, built: buildKey(instance)}
	m.mu.Unlock()
	return provider, nil
}

// cachedFor is the cached provider of instance, if it was built from what the
// row now holds (buildKey).
func (m *ProviderManager) cachedFor(instance *model.SandboxProviderInstance) (Provider, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cached, ok := m.cache[instance.ID]
	if !ok || cached.built != buildKey(instance) {
		return nil, false
	}
	return cached.provider, true
}

// buildLock is the lock a build of the instance holds. It is kept for the
// manager's lifetime: there is one per configured instance.
func (m *ProviderManager) buildLock(instanceID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock, ok := m.building[instanceID]
	if !ok {
		lock = &sync.Mutex{}
		m.building[instanceID] = lock
	}
	return lock
}

// withSecrets is instance with its sealed fields joined into its config, the
// config its provider decodes (ADR 26-10-31-694 §1). A secret field still in
// the clear in the stored config fails the resolve and is never handed to the
// provider: only a server older than this one writes it there, and a restart
// of this one seals it (§4).
func (m *ProviderManager) withSecrets(ctx context.Context, instance *model.SandboxProviderInstance) (*model.SandboxProviderInstance, error) {
	definition, _ := m.GetProviderDefinition(instance.Type)
	if key, ok := secretFieldIn(instance.Config, definition); ok {
		return nil, fmt.Errorf("provider instance %s holds %s unsealed in its config: restart the server to seal it", instance.ID, key)
	}
	sealed, err := m.secrets.OpenSandboxProviderSecrets(ctx, instance)
	if err != nil {
		return nil, err
	}
	if len(sealed) == 0 {
		return instance, nil
	}
	joined, err := JoinProviderConfig(json.RawMessage(instance.Config), sealed)
	if err != nil {
		return nil, fmt.Errorf("provider instance %s: %w", instance.ID, err)
	}
	resolved := *instance
	resolved.Config = model.RawJSON(joined)
	return &resolved, nil
}

// secretFieldIn reports a field of config the definition types secret, which
// a stored config must not hold. A config that is not an object holds none.
func secretFieldIn(config []byte, definition ProviderDefinition) (string, bool) {
	var fields map[string]json.RawMessage
	if len(config) == 0 || json.Unmarshal(config, &fields) != nil {
		return "", false
	}
	for _, key := range definition.SecretFields() {
		if _, ok := ConfigValue(fields, key); ok {
			return key, true
		}
	}
	return "", false
}

func (m *ProviderManager) snapshotProviders() map[string]Provider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	providers := make(map[string]Provider, len(m.providers))
	maps.Copy(providers, m.providers)
	return providers
}

func (m *ProviderManager) snapshotAllProviders() map[string]Provider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	providers := make(map[string]Provider, len(m.providers)+len(m.cache))
	maps.Copy(providers, m.providers)
	for id, cached := range m.cache {
		providers["instance:"+id] = cached.provider
	}
	return providers
}

func closeProvider(provider Provider) {
	_ = provider.Close()
}

func statusFor(provider Provider) ProviderStatus {
	return provider.Status()
}
