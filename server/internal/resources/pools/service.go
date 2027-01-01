// Package pools owns the Pool resource: the user-visible sharing boundary
// sandboxes are scheduled into. A pool binds to one provider instance at
// create time, immutably; capacity and sizing policy live on the pool, while
// the provider instance is backend identity only.
package pools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// SandboxDelivery converges a pool's discoboxes onto what changed about the
// pool, in the transaction that changes it: its egress level (ADR
// 26-10-01-032 §5), whether its agent holds sentinels to grants, which
// changes what each discobox's sentinels are sent as (ADR 26-11-03-329 §3),
// and whether it can take the scheduled wakes that fell due while it could
// not (ADR 26-11-15-829 §2).
type SandboxDelivery interface {
	MarkProxyPolicyChangedTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, poolID, harnessConfigID string) error
	MarkPoolSentinelsTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, poolID string) error
	// MarkPoolProxyPolicyTx re-delivers the proxy policy of the pool's
	// sandboxes when what its agent takes of it changed (usage routes,
	// destination rules).
	MarkPoolProxyPolicyTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, poolID string) error
	// MarkPoolDueWakesTx marks the power reconcile of the pool's sandboxes
	// whose scheduled wake is due, when the pool's report turns it from one
	// that cannot take them (before) into one that can (after) (ADR
	// 26-11-15-829 §2).
	MarkPoolDueWakesTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, before, after *model.Pool) error
}

type Service struct {
	store *store.Store
	// endpoints is where a proxy a person names may point.
	endpoints       sandbox.EndpointPolicy
	providers       *sandbox.ProviderManager
	pools           *ControlPlane
	sandboxReporter SandboxStateReporter
	sandboxes       SandboxDelivery
}

func NewService(appStore *store.Store, providerManager *sandbox.ProviderManager, controlPlane *ControlPlane, sandboxes SandboxDelivery, endpoints sandbox.EndpointPolicy) *Service {
	return &Service{store: appStore, endpoints: endpoints, providers: providerManager, pools: controlPlane, sandboxes: sandboxes}
}

func (s *Service) ListPools(ctx context.Context, projectID string) ([]model.Pool, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	listed, err := s.store.ListPools(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if s.pools != nil {
		for i := range listed {
			if err := s.pools.ResolveOutbound(ctx, &listed[i]); err != nil {
				return nil, err
			}
		}
	}
	types := map[string]string{}
	for i := range listed {
		if err := s.readPoolMachine(ctx, &listed[i], types); err != nil {
			return nil, err
		}
	}
	return listed, nil
}

func (s *Service) CreatePool(ctx context.Context, projectID string, input services.CreatePoolBody) (*model.Pool, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "pool name is required")
	}
	if err := services.CheckName("pool", name); err != nil {
		return nil, err
	}
	providerInstanceID := strings.TrimSpace(input.ProviderInstanceId)
	if providerInstanceID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "pool provider instance is required")
	}
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, providerInstanceID)
	if err != nil {
		return nil, apperrors.NotFound(err, "provider instance not found")
	}
	// Disabled closes a provider to new pools and to nothing else: its
	// existing pools keep reconciling, serving and deleting (ADR 26-11-22-507
	// §1), so this is the one place it is checked.
	if provider.Disabled {
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("provider instance %q is disabled and takes no new pools", provider.Name))
	}
	// A type this server cannot build never converges a pool, enabled or
	// not: a removed provider's rows, or a local type on another OS (ADR
	// 26-12-03-800 §3).
	if s.providers != nil && !s.providers.Buildable(provider.Type) {
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("provider instance %q is of type %q, which this server does not run, and takes no new pools", provider.Name, provider.Type))
	}
	if err := s.checkPoolSize(provider, sizeOf(input)); err != nil {
		return nil, err
	}
	sandboxOS, err := s.checkSandboxOS(provider, input.SandboxOs)
	if err != nil {
		return nil, err
	}
	if input.Profiling.Or(false) {
		if err := refuseProfiling(ctx); err != nil {
			return nil, err
		}
	}
	pool := &model.Pool{
		ProjectID: projectID,
		PoolManifest: model.PoolManifest{
			Name:               name,
			ProviderInstanceID: provider.ID,
			CPUVCPUs:           input.CpuVcpus.Or(0),
			MemoryBytes:        input.MemoryBytes.Or(0),
			StorageBytes:       input.StorageBytes.Or(0),
			// The pool's own machine's size, apart from its boxes' (ADR
			// 26-11-23-445 §8).
			PoolMachineCPUVCPUs:    input.PoolMachineCpuVcpus.Or(0),
			PoolMachineMemoryBytes: input.PoolMachineMemoryBytes.Or(0),
			// TLS to its sandboxes' agents unless the pool opts out (ADR
			// 26-10-29-481 §3).
			DisableAgentEndpointTLS: input.DisableAgentEndpointTls.Or(false),
			// Off unless asked for (ADR 26-11-24-418 §2).
			Profiling: input.Profiling.Or(false),
			SandboxOS: sandboxOS,
		},
	}
	if err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if value, ok := input.Proxy.Get(); ok {
			if err := s.checkPersonProxy(ctx, value); err != nil {
				return err
			}
			intent, err := proxyWrite(value, nil, model.PersonWrite(ctx))
			if err != nil {
				return apperrors.NewStatusError(http.StatusBadRequest, err.Error())
			}
			if err := txStore.SetPoolProxy(ctx, pool, intent); err != nil {
				return err
			}
			pool.PersonSetProxy = model.PersonWrite(ctx)
		}
		if err := txStore.CreatePool(ctx, pool); err != nil {
			return poolNameTaken(err, pool.Name)
		}
		if s.pools != nil && s.pools.engine != nil {
			return s.pools.engine.MarkDirtyTx(ctx, txDB, PoolResourceType, PoolDirtyID(projectID, pool.ID))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.GetPool(ctx, projectID, pool.ID)
}

// poolNameTaken answers the store's refusal of a name another pool in the
// project holds as a conflict naming it, and leaves any other error as it is.
// The refusal comes from the unique index alone, so two creates that race for
// one name get the same answer as a create after the first.
func poolNameTaken(err error, name string) error {
	if errors.Is(err, store.ErrPoolNameTaken) {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("a pool named %q already exists in this project", name))
	}
	return err
}

// checkSandboxOS is the OS a new pool's sandboxes run: the one the body
// names, or linux, which the provider instance must boot (ADR 26-11-11-963
// §1). It is stored named, even when it is the default, so the pool's agent
// is held to it from its first report.
func (s *Service) checkSandboxOS(provider *model.SandboxProviderInstance, named services.OptCreatePoolBodySandboxOs) (string, error) {
	sandboxOS, err := platform.ParseSandboxOS(string(named.Or("")))
	if err != nil {
		return "", apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if s.providers == nil {
		// No provider declares anything here: linux only, as for a type that
		// registers no validator.
		if sandboxOS != platform.Linux {
			return "", apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("pool on provider instance %q: the %s provider runs only %s sandboxes", provider.Name, provider.Type, platform.Linux))
		}
		return sandboxOS, nil
	}
	if err := s.providers.ValidatePoolOS(provider.Type, json.RawMessage(provider.Config), sandboxOS); err != nil {
		return "", apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("pool on provider instance %q: %v", provider.Name, err))
	}
	return sandboxOS, nil
}

func (s *Service) GetPool(ctx context.Context, projectID, poolID string) (*model.Pool, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	if s.pools != nil {
		if err := s.pools.ResolveOutbound(ctx, pool); err != nil {
			return nil, err
		}
	}
	if err := s.readPoolMachine(ctx, pool, nil); err != nil {
		return nil, err
	}
	return pool, nil
}

// readPoolMachine sets the size the pool asks of its own machine on its read
// (Pool.PoolMachineAskedSize), where its provider declares the pool-machine
// size fields: only such a provider makes a machine of the pool's own, and
// the pool's cpuVcpus/memoryBytes are that machine's size only there (ADR
// 26-11-29-024 §2). types caches each provider instance's type across a
// listing; nil reads it afresh.
func (s *Service) readPoolMachine(ctx context.Context, pool *model.Pool, types map[string]string) error {
	pool.PoolMachineAskedSize = nil
	providerType, ok := types[pool.ProviderInstanceID]
	if !ok {
		provider, err := s.store.GetSandboxProviderInstance(ctx, pool.ProjectID, pool.ProviderInstanceID)
		if err != nil {
			return err
		}
		providerType = provider.Type
		if types != nil {
			types[pool.ProviderInstanceID] = providerType
		}
	}
	definition := s.providerDefinition(providerType)
	if !definition.ActsOnSize(sandbox.SizePoolMachineCPU) && !definition.ActsOnSize(sandbox.SizePoolMachineMemory) {
		return nil
	}
	asked := pool.AskedPoolMachineSize()
	pool.PoolMachineAskedSize = &asked
	return nil
}

func (s *Service) UpdatePool(ctx context.Context, projectID, poolID string, input services.UpdatePoolBody) (*model.Pool, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	if sizes := updatedSizeOf(input); len(sizes) > 0 {
		provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
		if err != nil {
			return nil, apperrors.NotFound(err, "provider instance not found")
		}
		if err := s.checkPoolSize(provider, sizes); err != nil {
			return nil, err
		}
	}
	if name, ok := input.Name.Get(); ok {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "pool name is required")
		}
		if err := services.CheckName("pool", strings.TrimSpace(name)); err != nil {
			return nil, err
		}
		pool.Name = name
	}
	if value, ok := input.CpuVcpus.Get(); ok {
		pool.CPUVCPUs = value
	}
	if value, ok := input.MemoryBytes.Get(); ok {
		pool.MemoryBytes = value
	}
	if value, ok := input.StorageBytes.Get(); ok {
		pool.StorageBytes = value
	}
	// A pool machine's new size waits for its next machine: a running one is
	// never replaced for it (ADR 26-11-23-445 §8), and the pool's
	// PoolMachineSize keeps saying what it runs at. So does a new
	// cpuVcpus/memoryBytes where it is the size the machine asks, with no
	// pool-machine size of its own (ADR 26-11-29-024 §3).
	if value, ok := input.PoolMachineCpuVcpus.Get(); ok {
		pool.PoolMachineCPUVCPUs = value
	}
	if value, ok := input.PoolMachineMemoryBytes.Get(); ok {
		pool.PoolMachineMemoryBytes = value
	}
	// The pool's host is placed again with it; each sandbox takes it when its
	// box is next made (ADR 26-10-29-481 §3).
	if value, ok := input.DisableAgentEndpointTls.Get(); ok {
		pool.DisableAgentEndpointTLS = value
	}
	// Placed again too: the agent is told it in its bootstrap, and it and the
	// proxy restart with it; the mediator takes it at its next start (ADR
	// 26-11-24-418 §2).
	if value, ok := input.Profiling.Get(); ok {
		if value != pool.Profiling {
			if err := refuseProfiling(ctx); err != nil {
				return nil, err
			}
		}
		pool.Profiling = value
	}
	egressChanged := false
	personProxy := pool.PersonSetProxy
	if level, ok := input.Egress.Get(); ok {
		if pool.Egress, err = services.EgressPolicyToModel(level); err != nil {
			return nil, err
		}
		egressChanged = true
	}
	if err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if input.Proxy.IsSet() {
			current, err := txStore.GetPool(ctx, projectID, poolID)
			if err != nil {
				return err
			}
			old, err := txStore.OpenPoolProxy(ctx, current)
			if err != nil {
				return err
			}
			var intent *pooloutbound.Intent
			if value, ok := input.Proxy.Get(); ok {
				if err := s.checkPersonProxy(ctx, value); err != nil {
					return err
				}
				intent, err = proxyWrite(value, old, model.PersonWrite(ctx))
				if err != nil {
					return apperrors.NewStatusError(http.StatusBadRequest, err.Error())
				}
			}
			if err := txStore.SetPoolProxy(ctx, pool, intent); err != nil {
				return err
			}
			pool.ProxyBootstrap = false
			pool.PersonSetProxy = intent != nil && model.PersonWrite(ctx)
			if !reflect.DeepEqual(old, intent) && s.pools != nil && s.pools.engine != nil {
				previous := current.Generation
				current.IncrementGeneration()
				if err := txStore.UpdatePoolIntentWithGeneration(ctx, current, previous); err != nil {
					return err
				}
			}
		} else {
			current, err := txStore.GetPool(ctx, projectID, poolID)
			if err != nil {
				return err
			}
			pool.ProxyIntent = current.ProxyIntent
			pool.ProxyBootstrap = current.ProxyBootstrap
			pool.PersonSetProxy = current.PersonSetProxy
		}
		if err := txStore.UpdatePool(ctx, pool); err != nil {
			return poolNameTaken(err, pool.Name)
		}
		// An edit is intent, so its mark preempts a failure backoff: a pool
		// failing on a setting this fixes is retried now, not when its backoff
		// runs out. The scan marks only as drift, so it no longer does this.
		if s.pools != nil && s.pools.engine != nil {
			if err := s.pools.MarkPoolTx(ctx, txDB, projectID, pool.ID); err != nil {
				return err
			}
		}
		// A proxy that became a person's, or stopped being one, changes what
		// the pool proxy checks (ADR 26-12-14-049 §6).
		if !egressChanged && personProxy == pool.PersonSetProxy {
			return nil
		}
		return s.sandboxes.MarkProxyPolicyChangedTx(ctx, txStore, txDB, projectID, pool.ID, "")
	}); err != nil {
		return nil, err
	}
	return s.GetPool(ctx, projectID, poolID)
}

// SetDefaultPool points the project's default pool at poolID, so new sandboxes
// created without an explicit pool are scheduled into it.
func (s *Service) SetDefaultPool(ctx context.Context, projectID, poolID string) (*model.Project, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	project.DefaultPoolID = pool.ID
	if err := s.store.UpsertProject(ctx, project); err != nil {
		return nil, err
	}
	return s.store.GetProject(ctx, projectID)
}

// UnsetDefaultPool clears the project's default pool when it currently points
// at poolID, leaving the project with no default. New sandboxes must then name
// a pool explicitly. Clearing a pool that is not the default is rejected so the
// intent is unambiguous.
func (s *Service) UnsetDefaultPool(ctx context.Context, projectID, poolID string) (*model.Project, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	if project.DefaultPoolID != pool.ID {
		return nil, apperrors.NewStatusError(http.StatusConflict, "pool is not the project default")
	}
	project.DefaultPoolID = ""
	if err := s.store.UpsertProject(ctx, project); err != nil {
		return nil, err
	}
	return s.store.GetProject(ctx, projectID)
}

// DeletePool submits delete intent for an empty pool that is not the project
// default. A pool with sandboxes cannot be deleted (pool assignment is
// immutable, so there is nothing to drain to), and the default pool must first
// be unset or replaced so new sandboxes retain a scheduling target. The
// reconciler removes the runtime host, then the row.
func (s *Service) DeletePool(ctx context.Context, projectID, poolID string) error {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return apperrors.NotFound(err, "project not found")
	}
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	if project.DefaultPoolID == pool.ID {
		return apperrors.NewStatusError(http.StatusConflict, "pool is the project default; set a different default or unset it before deleting")
	}
	sandboxCount, err := s.store.CountSandboxesForPool(ctx, projectID, pool.ID)
	if err != nil {
		return err
	}
	if sandboxCount > 0 {
		return apperrors.NewStatusError(http.StatusConflict, "pool has sandboxes")
	}
	if s.pools == nil {
		return fmt.Errorf("pool control plane is required")
	}
	if err := s.pools.SubmitPoolDelete(ctx, projectID, pool.ID); err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	return nil
}

// ClearPoolCache has the pool's agent stop every running sandbox on the pool and
// empty the pool's caches, and returns the sandboxes it stopped.
//
// The agent owns the operation: it knows which sandboxes use the caches and
// where they are, it keeps sandboxes from starting while it works, and it
// answers only once they are empty. Nothing here tracks or persists the
// clear, and nothing is started again afterwards — a stopped sandbox starts on
// its next use.
func (s *Service) ClearPoolCache(ctx context.Context, projectID, poolID string) ([]string, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool provider instance not found")
	}
	if s.providers == nil {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox provider manager is not configured")
	}
	instance, err := s.providers.ResolveInstance(ctx, provider)
	if err != nil {
		return nil, err
	}
	runtime, ok := instance.(sandbox.PoolRuntime)
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotImplemented, fmt.Sprintf("provider %q hosts no pool runtime with a cache to clear", provider.Type))
	}
	stopped, err := runtime.ClearCache(ctx, pool)
	if errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		// A pool whose agent predates the operation. The route-level 404 it
		// answers with reads as "not found" otherwise, about a pool that is
		// plainly there.
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
			"pool %s is running a pool agent older than this server, which cannot clear its caches; the pool moves onto the current agent when it is next reconciled, after which this will work", pool.ID))
	}
	return stopped, err
}

// auditPoolReadTimeout bounds one pool's part of an audit read. The whole read
// waits for its slowest pool, so without it one unreachable host holds every
// answer for as long as the network takes to give up on it. A variable so a
// test can shorten it.
var auditPoolReadTimeout = 20 * time.Second

// ListHTTPAudit reads the project's pool proxies' HTTP audit and merges it
// newest first, or oldest first from Since for a follower reading forward
// (ADR 0130 §§1, 4).
//
// Which pools are asked: the one PoolID names; otherwise, when the sandbox the
// filter names still exists, the pool it runs on; otherwise every pool in the
// project. The last case is not a fallback so much as the reason the read is
// project-scoped at all — a purged sandbox's exchanges stay on its pool for
// the retention window, and nothing left records which pool that was.
//
// Every pool is asked for the whole limit, because the newest N across pools
// — or, reading forward, the oldest N since a cursor — can all come from one of
// them, and each is given auditPoolReadTimeout to
// answer. A pool that cannot be read is reported by name with why; a trail that
// silently omits a pool reads as a complete one. A pool being deleted, or whose
// agent never registered, is reported without being asked: there is no agent to
// answer, and asking would only spend the deadline finding that out.
func (s *Service) ListHTTPAudit(ctx context.Context, projectID string, filter services.HTTPAuditFilter) (*services.HTTPAuditResult, error) {
	pools, err := s.auditPools(ctx, projectID, filter.PoolID, filter.SandboxID)
	if err != nil {
		return nil, err
	}
	query := sandbox.HTTPAuditQuery{
		SandboxID: filter.SandboxID,
		Host:      filter.Host,
		Since:     filter.Since,
		Until:     filter.Until,
		MinStatus: filter.MinStatus,
		MaxStatus: filter.MaxStatus,
		Blocked:   filter.Blocked,
		Ascending: filter.Ascending,
		Limit:     filter.Limit,
	}
	pages, unavailable := readAuditPools(ctx, pools, func(ctx context.Context, pool *model.Pool) ([]services.PoolHTTPAuditExchange, error) {
		poolQuery := query
		// Each pool reads from its own cursor; the shared time bound is for
		// the pools the caller has no cursor for.
		poolQuery.AfterID = filter.After[pool.ID]
		runtime, err := s.auditRuntime(ctx, pool)
		if err != nil {
			return nil, err
		}
		exchanges, err := runtime.ListHTTPAudit(ctx, pool, poolQuery)
		if err != nil {
			return nil, auditReadError(err)
		}
		if poolQuery.AfterID == 0 {
			if err := checkAuditUntil(exchanges, poolQuery.Until, func(e sandbox.HTTPAuditExchange) time.Time { return e.CreatedAt }); err != nil {
				return nil, err
			}
		}
		page := make([]services.PoolHTTPAuditExchange, 0, len(exchanges))
		for _, exchange := range exchanges {
			page = append(page, services.PoolHTTPAuditExchange{PoolID: pool.ID, HTTPAuditExchange: exchange})
		}
		return page, nil
	})
	return &services.HTTPAuditResult{
		Exchanges: mergeAuditPages(pages, filter.Limit, filter.Ascending, func(e services.PoolHTTPAuditExchange) auditOrder {
			return auditOrder{at: e.CreatedAt, id: uint64(e.ID), pool: e.PoolID}
		}),
		UnavailablePools: unavailable,
	}, nil
}

// ListDNSAudit reads the DNS queries the project's pools answered and merges
// them exactly as ListHTTPAudit merges exchanges: the same pools asked, each
// for the whole limit under its own deadline and cursor, and a pool that
// cannot be read named rather than dropped (ADR 0148).
func (s *Service) ListDNSAudit(ctx context.Context, projectID string, filter services.DNSAuditFilter) (*services.DNSAuditResult, error) {
	pools, err := s.auditPools(ctx, projectID, filter.PoolID, filter.SandboxID)
	if err != nil {
		return nil, err
	}
	query := sandbox.DNSAuditFilter{
		ID:        filter.ID,
		SandboxID: filter.SandboxID,
		Name:      filter.Name,
		Since:     filter.Since,
		Until:     filter.Until,
		Ascending: filter.Ascending,
		Limit:     filter.Limit,
	}
	pages, unavailable := readAuditPools(ctx, pools, func(ctx context.Context, pool *model.Pool) ([]services.PoolDNSAuditQuery, error) {
		poolQuery := query
		poolQuery.AfterID = filter.After[pool.ID]
		runtime, err := s.auditRuntime(ctx, pool)
		if err != nil {
			return nil, err
		}
		queries, err := runtime.ListDNSAudit(ctx, pool, poolQuery)
		if err != nil {
			return nil, auditReadError(err)
		}
		if poolQuery.AfterID == 0 {
			if err := checkAuditUntil(queries, poolQuery.Until, func(q sandbox.DNSAuditQuery) time.Time { return q.CreatedAt }); err != nil {
				return nil, err
			}
		}
		page := make([]services.PoolDNSAuditQuery, 0, len(queries))
		for _, q := range queries {
			page = append(page, services.PoolDNSAuditQuery{PoolID: pool.ID, DNSAuditQuery: q})
		}
		return page, nil
	})
	return &services.DNSAuditResult{
		Queries: mergeAuditPages(pages, filter.Limit, filter.Ascending, func(q services.PoolDNSAuditQuery) auditOrder {
			return auditOrder{at: q.CreatedAt, id: uint64(q.ID), pool: q.PoolID}
		}),
		UnavailablePools: unavailable,
	}, nil
}

// ListSOCKSAudit reads the SOCKS and SSH events the project's pool proxies
// audited and merges them exactly as ListHTTPAudit merges exchanges.
func (s *Service) ListSOCKSAudit(ctx context.Context, projectID string, filter services.SOCKSAuditFilter) (*services.SOCKSAuditResult, error) {
	pools, err := s.auditPools(ctx, projectID, filter.PoolID, filter.SandboxID)
	if err != nil {
		return nil, err
	}
	query := sandbox.SOCKSAuditFilter{
		ID:        filter.ID,
		SandboxID: filter.SandboxID,
		Host:      filter.Host,
		Since:     filter.Since,
		Until:     filter.Until,
		Blocked:   filter.Blocked,
		Ascending: filter.Ascending,
		Limit:     filter.Limit,
	}
	pages, unavailable := readAuditPools(ctx, pools, func(ctx context.Context, pool *model.Pool) ([]services.PoolSOCKSAuditEvent, error) {
		poolQuery := query
		poolQuery.AfterID = filter.After[pool.ID]
		runtime, err := s.auditRuntime(ctx, pool)
		if err != nil {
			return nil, err
		}
		events, err := runtime.ListSOCKSAudit(ctx, pool, poolQuery)
		if err != nil {
			return nil, auditReadError(err)
		}
		if poolQuery.AfterID == 0 {
			if err := checkAuditUntil(events, poolQuery.Until, func(e sandbox.SOCKSAuditEvent) time.Time { return e.CreatedAt }); err != nil {
				return nil, err
			}
		}
		page := make([]services.PoolSOCKSAuditEvent, 0, len(events))
		for _, event := range events {
			page = append(page, services.PoolSOCKSAuditEvent{PoolID: pool.ID, SOCKSAuditEvent: event})
		}
		return page, nil
	})
	return &services.SOCKSAuditResult{
		Events: mergeAuditPages(pages, filter.Limit, filter.Ascending, func(e services.PoolSOCKSAuditEvent) auditOrder {
			return auditOrder{at: e.CreatedAt, id: uint64(e.ID), pool: e.PoolID}
		}),
		UnavailablePools: unavailable,
	}, nil
}

// readAuditPools reads one page from each pool concurrently, each under
// auditPoolReadTimeout, and reports the pools that could not be read by name
// with why. A pool with no agent to ask is reported without being asked.
func readAuditPools[T any](ctx context.Context, pools []model.Pool, read func(context.Context, *model.Pool) ([]T, error)) ([][]T, []services.UnavailableAuditPool) {
	type poolRead struct {
		rows []T
		err  error
	}
	reads := make([]poolRead, len(pools))
	var wg sync.WaitGroup
	for i := range pools {
		if reason := unaskableAuditPool(&pools[i]); reason != "" {
			reads[i] = poolRead{err: errors.New(reason)}
			continue
		}
		wg.Go(func() {
			poolCtx, cancel := context.WithTimeout(ctx, auditPoolReadTimeout)
			defer cancel()
			rows, err := read(poolCtx, &pools[i])
			if err != nil && errors.Is(poolCtx.Err(), context.DeadlineExceeded) {
				err = fmt.Errorf("it did not answer within %s", auditPoolReadTimeout)
			}
			reads[i] = poolRead{rows: rows, err: err}
		})
	}
	wg.Wait()
	pages := make([][]T, 0, len(reads))
	unavailable := []services.UnavailableAuditPool{}
	for i, read := range reads {
		if read.err != nil {
			unavailable = append(unavailable, services.UnavailableAuditPool{PoolID: pools[i].ID, Reason: read.err.Error()})
			continue
		}
		pages = append(pages, read.rows)
	}
	return pages, unavailable
}

// auditOrder is what the merge orders a pool's record by: when it was
// recorded, then its row ID and pool, so two records recorded in the same
// instant have one stable order.
type auditOrder struct {
	at   time.Time
	id   uint64
	pool string
}

// mergeAuditPages interleaves the pools' pages into one answer, oldest or
// newest first, and cuts it to the limit.
//
// It merges by taking heads rather than sorting everything and slicing, because
// the cut has to fall in the same order the caller's cursor advances. A pool
// reading from a cursor answers in write order, which is deliberately not time
// order — that is what the cursor is for (ADR 0130 §5). Sorting every page by
// time and keeping the first N cuts inside a page and keeps whichever of its
// rows are oldest by time; the caller then moves that pool's cursor to the
// highest ID it was handed, and the rows below it that the cut dropped are
// never offered again. That is the answer that looks complete while being
// short, which §1 exists to prevent.
//
// Taking heads keeps what survives the cut a prefix of every page, whatever
// order the page came back in, so the last record of a pool is always one with
// nothing unread behind it.
func mergeAuditPages[T any](pages [][]T, limit int, ascending bool, order func(T) auditOrder) []T {
	total := 0
	for _, page := range pages {
		total += len(page)
	}
	if limit > 0 && total > limit {
		total = limit
	}
	merged := make([]T, 0, total)
	heads := make([]int, len(pages))
	for len(merged) < total {
		next := -1
		for i, page := range pages {
			if heads[i] >= len(page) {
				continue
			}
			if next < 0 || auditPageHeadIsFirst(order(page[heads[i]]), order(pages[next][heads[next]]), ascending) {
				next = i
			}
		}
		if next < 0 {
			break
		}
		merged = append(merged, pages[next][heads[next]])
		heads[next]++
	}
	return merged
}

// auditPageHeadIsFirst orders two pages' heads: by time, then by ID and pool.
func auditPageHeadIsFirst(a, b auditOrder, ascending bool) bool {
	c := a.at.Compare(b.at)
	if c == 0 {
		c = cmp.Compare(a.id, b.id)
	}
	if !ascending {
		c = -c
	}
	if c != 0 {
		return c < 0
	}
	return strings.Compare(a.pool, b.pool) < 0
}

// unaskableAuditPool says why a pool has no agent to ask, or "" when it does.
func unaskableAuditPool(pool *model.Pool) string {
	switch {
	case pool.DesiredState != model.DesiredStatePresent:
		return "it is being deleted"
	case pool.RegisteredAt == nil:
		return "its pool agent has not registered"
	default:
		return ""
	}
}

// auditPools resolves which pools an audit read asks. See ListHTTPAudit.
func (s *Service) auditPools(ctx context.Context, projectID, poolID, sandboxID string) ([]model.Pool, error) {
	if poolID != "" {
		pool, err := s.store.GetPool(ctx, projectID, poolID)
		if err != nil {
			return nil, apperrors.NotFound(err, "pool not found")
		}
		return []model.Pool{*pool}, nil
	}
	if sandboxID != "" {
		sb, err := s.store.GetSandbox(ctx, projectID, sandboxID)
		switch {
		case err == nil && sb.PoolID != "":
			pool, err := s.store.GetPool(ctx, projectID, sb.PoolID)
			if err == nil {
				return []model.Pool{*pool}, nil
			}
			if !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return nil, err
		}
	}
	return s.store.ListPools(ctx, projectID)
}

// auditReadError is how one pool's failed audit read is reported.
// checkAuditUntil refuses a pool's page that holds a record newer than the
// until it was asked for, which is how a pool agent that predates until
// answers: it ignores the bound and returns its newest page. That page cannot
// be trimmed into the right answer — what it is missing is older than
// everything in it — so the pool is named unavailable rather than merged as a
// page that silently skips its older records.
func checkAuditUntil[T any](rows []T, until time.Time, at func(T) time.Time) error {
	if until.IsZero() {
		return nil
	}
	for _, row := range rows {
		if at(row).After(until) {
			return errors.New("its pool agent predates reading back by time, so its older records cannot be paged to; the pool moves onto the current agent when it is next reconciled")
		}
	}
	return nil
}

func auditReadError(err error) error {
	if errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		return errors.New("its pool agent predates this audit read; the pool moves onto the current agent when it is next reconciled")
	}
	return err
}

// GetHTTPAudit reads one audited exchange in full. Record IDs are only unique
// within a pool, so the pool is required.
func (s *Service) GetHTTPAudit(ctx context.Context, projectID, poolID, sandboxID string, id auditid.ExchangeID) (*services.PoolHTTPAuditExchangeDetail, error) {
	runtime, pool, err := s.auditPoolRuntime(ctx, projectID, poolID)
	if err != nil {
		return nil, err
	}
	detail, err := runtime.GetHTTPAudit(ctx, pool, sandboxID, id)
	switch {
	case errors.Is(err, sandbox.ErrPoolAgentUnsupported):
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf(
			"pool %s cannot be read: its pool agent predates the audit read; the pool moves onto the current agent when it is next reconciled", poolID))
	case errors.Is(err, sandbox.ErrNotFound):
		return nil, apperrors.NewStatusError(http.StatusNotFound, fmt.Sprintf("pool %s recorded no exchange %s", poolID, id))
	case err != nil:
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s cannot be read: %s", poolID, err))
	}
	return &services.PoolHTTPAuditExchangeDetail{PoolID: pool.ID, HTTPAuditExchangeDetail: *detail}, nil
}

// OpenHTTPAuditArtifact streams one body or upgraded stream a pool's proxy
// recorded beside an audited exchange. Record IDs are only unique within a
// pool, so the pool is required; like the list it never reconciles the pool it
// reads.
func (s *Service) OpenHTTPAuditArtifact(ctx context.Context, projectID, poolID, sandboxID string, id auditid.ExchangeID, artifact string) (*sandbox.HTTPAuditArtifact, error) {
	runtime, pool, err := s.auditPoolRuntime(ctx, projectID, poolID)
	if err != nil {
		return nil, err
	}
	opened, err := runtime.OpenHTTPAuditArtifact(ctx, pool, sandboxID, id, artifact)
	switch {
	case errors.Is(err, sandbox.ErrPoolAgentUnsupported):
		// The recording is there; the relay that reads it is not. Reporting
		// that as "nothing was recorded" is the one answer ADR 0130 rules out.
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf(
			"pool %s cannot be read: its pool agent predates the audit read; the pool moves onto the current agent when it is next reconciled", poolID))
	case errors.Is(err, sandbox.ErrNotFound):
		return nil, apperrors.NewStatusError(http.StatusNotFound, fmt.Sprintf("pool %s recorded no %s for exchange %s", poolID, artifact, id))
	case err != nil:
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s cannot be read: %s", poolID, err))
	}
	return opened, nil
}

// auditPoolRuntime resolves one pool and the runtime that reaches its proxy,
// for the reads that name a single pool. A pool with no agent to ask is a 503
// rather than a wait: unlike the merged list there is no other pool's answer to
// return beside it.
func (s *Service) auditPoolRuntime(ctx context.Context, projectID, poolID string) (sandbox.PoolRuntime, *model.Pool, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, nil, apperrors.NotFound(err, "pool not found")
	}
	if reason := unaskableAuditPool(pool); reason != "" {
		return nil, nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s cannot be read: %s", poolID, reason))
	}
	runtime, err := s.auditRuntime(ctx, pool)
	if err != nil {
		return nil, nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s cannot be read: %s", poolID, err))
	}
	return runtime, pool, nil
}

// auditRuntime resolves the runtime that reaches a pool's proxy.
func (s *Service) auditRuntime(ctx context.Context, pool *model.Pool) (sandbox.PoolRuntime, error) {
	provider, err := s.store.GetSandboxProviderInstance(ctx, pool.ProjectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, fmt.Errorf("its provider instance could not be loaded: %w", err)
	}
	if s.providers == nil {
		return nil, errors.New("no sandbox provider manager is configured")
	}
	instance, err := s.providers.ResolveInstance(ctx, provider)
	if err != nil {
		return nil, err
	}
	runtime, ok := instance.(sandbox.PoolRuntime)
	if !ok {
		return nil, fmt.Errorf("provider %q runs no pool proxy", provider.Type)
	}
	return runtime, nil
}

// OpenPoolPprof fetches one profile from one of a pool's processes through
// its agent (ADR 26-11-24-418 §3). It keeps nothing and, like the audit reads,
// never reconciles the pool. A pool with profiling off is refused here as the
// agent would refuse it, so the answer does not wait on the pool.
func (s *Service) OpenPoolPprof(ctx context.Context, projectID, poolID, process, profile string, seconds int) (*sandbox.PoolProfile, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	if !pool.Profiling {
		return nil, apperrors.NewStatusError(http.StatusNotFound, fmt.Sprintf(
			"profiling is off for pool %s; turn it on with `discobox admin pool update %s --profiling`", poolID, poolID))
	}
	if reason := unaskableAuditPool(pool); reason != "" {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s cannot be profiled: %s", poolID, reason))
	}
	runtime, err := s.auditRuntime(ctx, pool)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s cannot be profiled: %s", poolID, err))
	}
	profiled, err := runtime.OpenPprof(ctx, pool, process, profile, seconds)
	var statusErr interface{ StatusCode() int }
	switch {
	case errors.Is(err, sandbox.ErrPoolAgentUnsupported):
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf(
			"pool %s cannot be profiled: its pool agent predates profiling; the pool moves onto the current agent when it is next reconciled, unless its provider pins an older agent bundle", poolID))
	case errors.As(err, &statusErr):
		// The agent's refusal, or the profiled process's: its status and words.
		return nil, err
	case err != nil:
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s cannot be profiled: %s", poolID, err))
	}
	return profiled, nil
}

// OpenPoolConsole opens the pool host's administrative console: one command,
// or a terminal (sandbox.ConsoleOptions.Terminal).
//
// It resolves the pool's provider and asks it for the console directly. It
// deliberately does not require the pool to be ready, registered, or
// schedulable, and it does not refuse a disabled provider instance: a console
// is asked for when the pool is broken, and every one of those checks would
// withhold it exactly then.
func (s *Service) OpenPoolConsole(ctx context.Context, projectID, poolID string, opts sandbox.ConsoleOptions) (sandbox.Stream, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool provider instance not found")
	}
	if s.providers == nil {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox provider manager is not configured")
	}
	instance, err := s.providers.ResolveInstance(ctx, provider)
	if err != nil {
		return nil, err
	}
	runtime, ok := instance.(sandbox.PoolRuntime)
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotImplemented, fmt.Sprintf("provider %q hosts no pool runtime to open a console on", provider.Type))
	}
	console, err := runtime.OpenConsole(ctx, provider, pool, opts)
	if err != nil {
		if errors.Is(err, sandbox.ErrPoolConsoleUnsupported) {
			return nil, apperrors.NewStatusError(http.StatusNotImplemented, err.Error())
		}
		return nil, err
	}
	return console, nil
}

// OpenSnapshotBuildLogs streams a snapshot build's feature logs, through the
// pool's agent, which holds the build (ADR 26-11-23-004 §4). The server keeps
// nothing of the build: the key is the pool's, as its report lists it.
func (s *Service) OpenSnapshotBuildLogs(ctx context.Context, projectID, poolID, key string, opts sandbox.SnapshotBuildLogOptions) (io.ReadCloser, error) {
	pool, runtime, err := s.snapshotBuildRuntime(ctx, projectID, poolID)
	if err != nil {
		return nil, err
	}
	logs, err := runtime.OpenSnapshotBuildLogs(ctx, pool, key, opts)
	return logs, snapshotBuildError(err)
}

// DialSnapshotBuildExec opens a command, or a shell, in a snapshot build's
// box, through the pool's agent (ADR 26-11-23-004 §§4-5).
func (s *Service) DialSnapshotBuildExec(ctx context.Context, projectID, poolID, key string, opts sandbox.ConsoleOptions) (net.Conn, error) {
	pool, runtime, err := s.snapshotBuildRuntime(ctx, projectID, poolID)
	if err != nil {
		return nil, err
	}
	conn, err := runtime.DialSnapshotBuildExec(ctx, pool, key, opts)
	return conn, snapshotBuildError(err)
}

// snapshotBuildRuntime is the pool and the runtime its builds are reached
// through.
func (s *Service) snapshotBuildRuntime(ctx context.Context, projectID, poolID string) (*model.Pool, sandbox.PoolRuntime, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, nil, apperrors.NotFound(err, "pool not found")
	}
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, nil, apperrors.NotFound(err, "pool provider instance not found")
	}
	if s.providers == nil {
		return nil, nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox provider manager is not configured")
	}
	instance, err := s.providers.ResolveInstance(ctx, provider)
	if err != nil {
		return nil, nil, err
	}
	runtime, ok := instance.(sandbox.PoolRuntime)
	if !ok {
		return nil, nil, apperrors.NewStatusError(http.StatusNotImplemented, fmt.Sprintf("provider %q hosts no pool runtime that builds snapshots", provider.Type))
	}
	return pool, runtime, nil
}

// snapshotBuildError is how a refused read of a build is answered: an agent
// too old for the routes is a conflict about a pool that is plainly there,
// not a not-found.
func snapshotBuildError(err error) error {
	if errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		return apperrors.NewStatusError(http.StatusConflict, "the pool's agent is too old to reach its snapshot builds; upgrade the pool")
	}
	if errors.Is(err, sandbox.ErrNotFound) {
		return apperrors.NewStatusError(http.StatusNotFound, strings.TrimPrefix(err.Error(), sandbox.ErrNotFound.Error()+": "))
	}
	return err
}

// poolReadTimeout bounds a read that a pool agent answers from its own
// records. A client asks several pools at once and shows those that answer, so
// one that does not must not hold the rest for long.
const poolReadTimeout = 10 * time.Second

// PoolSnapshots lists the pool's snapshots as its agent does now. The server
// keeps no copy (ADR 27-01-01-163 §3).
func (s *Service) PoolSnapshots(ctx context.Context, projectID, poolID string) (*apimodel.PoolSnapshots, error) {
	ctx, cancel := context.WithTimeout(ctx, poolReadTimeout)
	defer cancel()
	pool, runtime, err := s.snapshotBuildRuntime(ctx, projectID, poolID)
	if err != nil {
		return nil, err
	}
	snapshots, err := runtime.PoolSnapshots(ctx, pool)
	if err != nil {
		return nil, poolReadError(pool, "snapshots", err)
	}
	var out apimodel.PoolSnapshots
	if err := convertPoolAnswer(snapshots, &out); err != nil {
		return nil, fmt.Errorf("the snapshots of pool %s: %w", pool.ID, err)
	}
	services.RedactPoolSnapshots(ctx, &out)
	return &out, nil
}

// PoolProcesses lists the busiest processes of the pool's running sandboxes, as
// its agent last ranked them (ADR 27-01-01-163 §2).
func (s *Service) PoolProcesses(ctx context.Context, projectID, poolID string) (*apimodel.ListPoolProcessesBody, error) {
	ctx, cancel := context.WithTimeout(ctx, poolReadTimeout)
	defer cancel()
	pool, runtime, err := s.snapshotBuildRuntime(ctx, projectID, poolID)
	if err != nil {
		return nil, err
	}
	processes, err := runtime.PoolProcesses(ctx, pool)
	if err != nil {
		return nil, poolReadError(pool, "processes", err)
	}
	var out apimodel.ListPoolProcessesBody
	if err := convertPoolAnswer(processes, &out); err != nil {
		return nil, fmt.Errorf("the processes of pool %s: %w", pool.ID, err)
	}
	return &out, nil
}

// convertPoolAnswer makes the public API's type of a pool agent's answer. The
// two contracts give these answers one JSON shape, whose unknown fields, from a
// newer agent, are handed on.
func convertPoolAnswer(answer json.Marshaler, into json.Unmarshaler) error {
	body, err := answer.MarshalJSON()
	if err != nil {
		return err
	}
	return into.UnmarshalJSON(body)
}

// poolReadError is how a failed read of what a pool agent answers itself is
// told: an agent from before the routes as a conflict about the pool, the
// agent's own refusal in its words, and any other failure as a pool that could
// not be reached.
func poolReadError(pool *model.Pool, what string, err error) error {
	var status apperrors.StatusError
	switch {
	case errors.Is(err, sandbox.ErrPoolAgentUnsupported):
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("the agent of pool %s is too old to be asked for its %s; upgrade the pool", pool.ID, what))
	case errors.As(err, &status), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s did not answer within %s when it was asked for its %s", pool.ID, poolReadTimeout, what))
	default:
		return apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s could not be asked for its %s: %v", pool.ID, what, err))
	}
}

// BuildPoolGuestImage rebuilds the guest image the pool's backend boots.
//
// It resolves the pool the same way OpenPoolLogs does and gates on nothing more
// for a related reason: the build needs the pool's Docker daemon and nothing
// else about the pool, and requiring a ready pool would withhold the operation
// from someone whose pool is unhealthy precisely because of the guest image
// they are trying to replace.
func (s *Service) BuildPoolGuestImage(ctx context.Context, projectID, poolID string, opts sandbox.GuestImageBuildOptions) (*sandbox.GuestImageBuild, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool provider instance not found")
	}
	if s.providers == nil {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox provider manager is not configured")
	}
	instance, err := s.providers.ResolveInstance(ctx, provider)
	if err != nil {
		return nil, err
	}
	runtime, ok := instance.(sandbox.PoolRuntime)
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotImplemented, fmt.Sprintf("provider %q hosts no pool runtime with a guest image to build", provider.Type))
	}
	build, err := runtime.BuildGuestImage(ctx, provider, pool, opts)
	if err != nil {
		if errors.Is(err, sandbox.ErrGuestImageBuildUnsupported) {
			return nil, apperrors.NewStatusError(http.StatusNotImplemented, err.Error())
		}
		return nil, err
	}
	return build, nil
}

// OpenPoolLogs reads what the pool's backend recorded about its host.
//
// It resolves the pool's provider the same way OpenPoolConsole does, and gates
// on nothing for the same reason: a host log is read when the pool is broken.
// What it adds is a status for the backends that keep no such record — that is
// a settled answer about this provider, not a failure to reach the host, and an
// operator should be told which of the two they got.
func (s *Service) OpenPoolLogs(ctx context.Context, projectID, poolID string, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	provider, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool provider instance not found")
	}
	if s.providers == nil {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox provider manager is not configured")
	}
	instance, err := s.providers.ResolveInstance(ctx, provider)
	if err != nil {
		return nil, err
	}
	runtime, ok := instance.(sandbox.PoolRuntime)
	if !ok {
		return nil, apperrors.NewStatusError(http.StatusNotImplemented, fmt.Sprintf("provider %q hosts no pool runtime to read host logs from", provider.Type))
	}
	stream, err := runtime.OpenLogs(ctx, provider, pool, opts)
	if err != nil {
		if errors.Is(err, sandbox.ErrPoolLogsUnsupported) {
			return nil, apperrors.NewStatusError(http.StatusNotImplemented, err.Error())
		}
		return nil, err
	}
	return stream, nil
}

// ResolveDriverKey answers a pool's proxy with what replaces the sentinel the
// pool's host holds for its provider's key, where the provider's driver sends
// it to host (ADR 26-11-11-080 §9). It is the pool's own: poolID is the
// asking pool's, from its assertion, so the provider is the one that pool is
// bound to, and never another's. A pool being deleted is given nothing, nor
// one whose host holds no sentinel, not that one, or whose driver never sends
// its key to host: each is a 403, which the proxy leaves the sentinel in
// place on.
func (s *Service) ResolveDriverKey(ctx context.Context, poolID, sentinel, host string) (string, error) {
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return "", apperrors.NotFound(err, "pool not found")
	}
	if pool.DesiredState != model.DesiredStatePresent {
		return "", apperrors.NewStatusError(http.StatusForbidden, fmt.Sprintf("pool %s is being deleted, and is given no key", poolID))
	}
	provider, err := s.store.GetSandboxProviderInstance(ctx, pool.ProjectID, pool.ProviderInstanceID)
	if err != nil {
		return "", apperrors.NotFound(err, "pool provider instance not found")
	}
	if s.providers == nil {
		return "", apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox provider manager is not configured")
	}
	instance, err := s.providers.ResolveInstance(ctx, provider)
	if err != nil {
		return "", err
	}
	runtime, ok := instance.(sandbox.PoolRuntime)
	if !ok {
		return "", apperrors.NewStatusError(http.StatusForbidden, fmt.Sprintf("provider %q hosts no pool, and its key is given to none", provider.Type))
	}
	value, err := runtime.ResolveDriverKey(ctx, provider, pool, sentinel, host)
	if errors.Is(err, sandbox.ErrDriverKeyRefused) {
		return "", apperrors.NewStatusError(http.StatusForbidden, err.Error())
	}
	if err != nil {
		// Anything else is not settled: the proxy asks again, where a
		// refusal would have it send the sentinel on. Why is logged and not
		// answered, since it may quote the provider's account.
		slog.WarnContext(ctx, "the pool's driver key cannot be resolved yet", "pool", poolID, "error", err)
		return "", apperrors.NewStatusError(http.StatusServiceUnavailable, fmt.Sprintf("pool %s's provider key cannot be resolved yet", poolID))
	}
	return value, nil
}
