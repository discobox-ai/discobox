// Package service contains application services.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/goroutinedump"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/devbundles"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/assets"
	"github.com/discobox-ai/discobox/server/internal/resources/gateways"
	"github.com/discobox-ai/discobox/server/internal/resources/harnessconfigs"
	resourcejobs "github.com/discobox-ai/discobox/server/internal/resources/jobs"
	"github.com/discobox-ai/discobox/server/internal/resources/oidc"
	"github.com/discobox-ai/discobox/server/internal/resources/peers"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
	"github.com/discobox-ai/discobox/server/internal/resources/projects"
	"github.com/discobox-ai/discobox/server/internal/resources/providers"
	sandboxes "github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/resources/skillssources"
	"github.com/discobox-ai/discobox/server/internal/resources/sshkeys"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport/carrierhub"
	providerregistry "github.com/discobox-ai/discobox/server/providers"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
)

const (
	DefaultUserID = "user_default"
)

// Service implements the API service interfaces using the database store.
type Service struct {
	services.ProjectService
	services.HarnessConfigService
	*sandboxes.Service
	services.SandboxProviderInstanceService
	services.PoolService
	services.JobService
	services.SecretService
	services.HostTrustService
	services.SSHKeyService
	services.SkillsSourceService
	services.GatewayService
	services.PeerService
	services.OIDCService

	store            *store.Store
	engine           *reconcile.Engine
	options          Options
	jobs             *resourcejobs.Service
	providerService  *providers.Service
	poolControlPlane *pools.ControlPlane
	pools            *pools.Service
	harnessConfigs   *harnessconfigs.Service
	secrets          *secrets.Service
	assets           *assets.Service
	oidcAuth         *auth.OIDCAuthenticator
	gateways         *gateways.Service

	// stopWatchingProviders ends the loop that resolves the provider
	// instances other servers create (watchProviderInstances), and waits for
	// it, so no provider is built after Stop closes them.
	stopWatchingProviders func()
	// stopWatchingLevels ends the check of the other servers' levels.
	stopWatchingLevels func()
	// stopMovingSavedData ends the move of what harness save-back saved.
	stopMovingSavedData func()
	// stopWatchingHostMemory ends the watch of this machine's memory.
	stopWatchingHostMemory func()
	// stopPinningUndelivered ends the pinning of sandboxes from before
	// bundles.
	stopPinningUndelivered func()
	oidc                   *oidc.Service
}

type Options struct {
	// StartupWarning adds a warning to the startup health response: a
	// first-run default-provider fallback, or a conflict of a provider the
	// configuration file names, on any start. The caller has already logged
	// it.
	StartupWarning                 func(string)
	Harnesses                      harnessdefs.References
	SandboxReconcileJobConcurrency int
	// SandboxPowerReconcileJobConcurrency caps the sandboxPower type the same
	// way. Zero leaves either at the engine's DefaultConcurrency.
	SandboxPowerReconcileJobConcurrency int
	DevelopmentImageSync                *dockerworker.DevelopmentImageSynchronizer
	// DevelopmentBundles are the development bundles: the ones the watcher
	// exported as OCI image layouts, and in build-mode the ones a pool's
	// daemon builds. Harness seeding reads their labels, and the asset API
	// serves them, from their layouts (ADR 26-10-16-423 §13).
	DevelopmentBundles *devbundles.Set
	// ControlPlaneStreams carries guest-initiated control-plane connections,
	// each its pool's: for backends that cannot be dialed inward, and remote
	// pools reached over a control-plane channel (ADR 26-10-30-875).
	ControlPlaneStreams *carrierhub.Hub
	// ChannelStallDumps takes a goroutine dump while a pool's control-plane
	// channel is stalled. Nil takes none.
	ChannelStallDumps *goroutinedump.Writer
	// ListenEndpoints are the endpoints the server listens on; the default
	// libkrun pool is seeded with the server's socket from them. Empty means
	// the local IPC endpoint an unconfigured server binds, which is the same
	// rule config applies.
	ListenEndpoints []string
	// AuthRequired is the server configuration's, which a people issuer
	// needs.
	AuthRequired bool
	// RolesChanged asks what people hold open to be checked again now
	// (auth.Holds.Recheck). Required.
	RolesChanged func()
	// Cluster is this server among those sharing the database (ADR
	// 26-12-08-417). Required.
	Cluster *cluster.Member
	// ServerDefaults are the provider settings the server configures rather
	// than any one provider instance: the sandbox base image and bundle
	// overrides, and the host daemon's image retention window.
	PoolOutbound   pooloutbound.Defaults
	ServerDefaults dockerworker.ServerDefaults
	// WSLCCommand overrides the WSL Containers program the Windows host is
	// checked for.
	WSLCCommand string
	// AssetDir is the blob store bundles are served to pools from (ADR
	// 26-10-16-423 §13). Required.
	AssetDir string
	// ArchiveRetention is the server-wide default an archived sandbox is kept
	// for, which a project follows until it sets its own. Zero leaves the
	// package default (24h) in force.
	ArchiveRetention time.Duration
	// DefaultPoolProfiling makes the default pool, when it is first seeded,
	// with profiling on (ADR 26-11-24-418 §3).
	DefaultPoolProfiling bool
	// ServerPeerID is this server's own peer ID, which names it in the address
	// a sandbox is started with. Empty when the server does not listen on iroh,
	// where that address would reach nothing; sandboxes then get none.
	ServerPeerID string
	// PeerRevoked is called once an enrolled peer is revoked, for the iroh
	// admission gate to end the requests it holds open
	// (irohd.Admission.Recheck). Nil when the server does not listen on
	// iroh, where no peer holds anything open.
	PeerRevoked func()
	// SSHKeyRevoked is called once a project's SSH key is deleted, for the
	// SSH server to end the connections it admitted (sshd.Grants.Recheck).
	// Required: every server serves SSH.
	SSHKeyRevoked func()
	// ConfiguredGateways is the server configuration file's gateways
	// (ADR 26-10-17-271).
	ConfiguredGateways gateways.Configured
	// ConfiguredProviders is the server configuration file's providers,
	// their secrets read (ADR 26-12-21-261).
	ConfiguredProviders providers.Configured
	// ProviderEndpoints is where providers' Privileged endpoints may point
	// (ADR 26-11-11-080 §3).
	ProviderEndpoints sandbox.EndpointPolicy
}

func New(store, oidcStore *store.Store, engine *reconcile.Engine, options Options) *Service {
	if options.Cluster == nil {
		panic("service: a cluster member is required")
	}
	if options.RolesChanged == nil {
		options.RolesChanged = func() {}
	}
	if len(options.ListenEndpoints) == 0 {
		options.ListenEndpoints = []string{endpoint.DefaultEndpoint()}
	}
	manager := sandbox.NewProviderManager(store)
	manager.SetEndpointPolicy(options.ProviderEndpoints)
	poolControlPlane := pools.NewControlPlane(store, manager, engine)
	poolControlPlane.OutboundDefaults = options.PoolOutbound
	providerregistry.RegisterBuiltInSandboxProviderFactories(manager, poolControlPlane, providerregistry.FactoryOptions{
		DevelopmentImageSync: options.DevelopmentImageSync,
		ControlPlaneStreams:  options.ControlPlaneStreams,
		StallDumps:           options.ChannelStallDumps,
		Cluster:              options.Cluster,
		ServerDefaults:       options.ServerDefaults,
		WSLCCommand:          options.WSLCCommand,
	})
	sandboxService := sandboxes.NewService(store, manager, DefaultUserID, engine)
	providerService := providers.NewService(store, sandboxService, poolControlPlane, options.ConfiguredProviders, DefaultUserID)
	poolService := pools.NewService(store, manager, poolControlPlane, sandboxService, options.ProviderEndpoints)
	poolService.SetSandboxStateReporter(sandboxService)
	jobsService := resourcejobs.NewService(store, engine)
	sandboxService.SetArchiveRetention(options.ArchiveRetention)
	sandboxService.SetServerPeerID(options.ServerPeerID)
	harnessConfigService := harnessconfigs.NewService(store, options.Harnesses, options.ServerDefaults.Release != nil,
		// A sign-in is refused while a server that does not honor one
		// shares the database (ADR 26-12-15-359 §2).
		options.Cluster)
	harnessConfigService.SetEndpointPolicy(options.ProviderEndpoints)
	harnessConfigService.SetDevelopmentBundles(options.DevelopmentBundles)
	// A config change fans out to the config's sandboxes.
	harnessConfigService.SetSandboxRuntime(sandboxService)
	// One service answers both: host trust is the credential broker's act
	// about a different thing (ADR 0149), and shares its pool-ownership check.
	secretService := secrets.NewService(store, options.Cluster, options.ProviderEndpoints)
	// A create's bindings are prepared by the credential broker, which holds
	// a discobox giving them to what it was delegated (ADR 26-10-27-880 §3).
	sandboxService.SetSecrets(secretService)
	// And back: a change to a secret's routes, or to a binding, is carried to
	// the discoboxes it reaches (ADR 26-10-27-880 §2).
	secretService.SetSecretHolders(sandboxService)
	// The bundles a release names are the ones the server's own registry
	// credentials pull; a project's are pulled without them.
	var releaseBundles []string
	for _, seed := range harnessdefs.Seeds(options.Harnesses, options.ServerDefaults.Release != nil) {
		releaseBundles = append(releaseBundles, seed.Bundle)
	}
	assetService := assets.New(store, assets.Options{
		Dir:            options.AssetDir,
		PlatformBundle: options.Harnesses.PlatformBundle,
		AgentBundle:    dockerworker.EffectiveAgentBundle(options.ServerDefaults),
		// The pool bundle: what makes a pool's box a pool's, served from the
		// blob store to the box that fetches it (ADR 26-10-24-953 §2).
		PoolBundle:     dockerworker.EffectivePoolAgentBundle(options.ServerDefaults),
		ReleaseBundles: releaseBundles,
		Development:    options.DevelopmentBundles,
		Endpoints:      options.ProviderEndpoints,
	})
	// A development bundle a pool's daemon built is a new digest for what it
	// names: the built-in harnesses are seeded again onto it, and the platform
	// resolved again (ADR 26-10-16-423 §13).
	options.DevelopmentBundles.OnBuilt(func() {
		ctx := context.Background()
		projects, err := store.ListProjects(ctx)
		if err != nil {
			slog.WarnContext(ctx, "development bundle built but the harnesses were not seeded onto it", "error", err)
		}
		for _, project := range projects {
			if err := harnessConfigService.SeedBuiltIns(ctx, project.ID); err != nil {
				slog.WarnContext(ctx, "development bundle built but a project's harnesses were not seeded onto it", "projectId", project.ID, "error", err)
			}
		}
		assetService.ResolveRelease(ctx)
	})
	// Every sandbox is pinned to the platform and the agent the release
	// names, and a stopped one becomes eligible to follow them when a
	// reference resolves somewhere new (ADR 26-10-16-423 §7, ADR 26-10-24-953 §2). A pool's box
	// is placed with the agent and its bundles, and applies a moved one in
	// place at its next reconcile, which a move asks for.
	sandboxService.SetReleaseBundles(assetService)
	poolControlPlane.SetPoolBoxes(assetService)
	assetService.OnReleaseMoved(func(ctx context.Context) {
		reconcileEveryPool(ctx, store, poolControlPlane.SchedulePoolReconciliation, "a release bundle moved")
		if err := sandboxService.UpgradeReleaseSandboxes(ctx); err != nil {
			slog.WarnContext(ctx, "a release bundle moved but the sandbox upgrade sweep failed", "error", err)
		}
		// A sandbox from before bundles waits on them to be pinned to.
		if err := sandboxService.PinUndeliveredSandboxes(ctx); err != nil {
			slog.WarnContext(ctx, "pin sandboxes from before bundles", "error", err)
		}
	})
	// The server configuration file's gateways (ADR 26-10-17-271), which
	// follow the default project when it moves.
	gatewayService := gateways.NewService(store, sandboxService, options.ConfiguredGateways, DefaultUserID)
	// People are accepted only while authRequired is on (ADR 26-12-14-049 §1).
	oidcAuth := &auth.OIDCAuthenticator{Store: oidcStore, People: options.AuthRequired}
	oidcService := &oidc.Service{
		Store: oidcStore, Authenticator: oidcAuth, Servers: options.Cluster,
		AuthRequired: options.AuthRequired, IrohEndpoint: config.HasIrohEndpoint(options.ListenEndpoints),
		RolesChanged: options.RolesChanged,
	}
	return &Service{
		ProjectService:                 projects.NewService(store, providerService, poolService, harnessConfigService, sandboxService, gatewayService, options.RolesChanged),
		HarnessConfigService:           harnessConfigService,
		Service:                        sandboxService,
		SandboxProviderInstanceService: providerService,
		PoolService:                    poolService,
		JobService:                     jobsService,
		SecretService:                  secretService,
		HostTrustService:               secretService,
		SSHKeyService:                  sshkeys.NewService(store, options.SSHKeyRevoked),
		SkillsSourceService:            skillssources.NewService(store),
		GatewayService:                 gatewayService,
		PeerService:                    peers.NewService(store, options.PeerRevoked),
		OIDCService:                    oidcService,
		oidc:                           oidcService,
		oidcAuth:                       oidcAuth,

		jobs:            jobsService,
		providerService: providerService,

		store:            store,
		engine:           engine,
		options:          options,
		poolControlPlane: poolControlPlane,
		pools:            poolService,
		harnessConfigs:   harnessConfigService,
		secrets:          secretService,
		assets:           assetService,
		gateways:         gatewayService,
	}
}

func (s *Service) SetWorkerAgentAuthManager(manager *poolagentauth.Manager) {
	s.poolControlPlane.SetAgentAuthManager(manager)
}

func (s *Service) Start(ctx context.Context) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}
	if err := s.registerReconcilers(); err != nil {
		return err
	}
	// A server joining others that are already running leaves the pools'
	// health as they see it, and waits on no pool upgrade: the pools have a
	// control plane, which is the running servers, and which of the servers
	// reconciles a pool is the engine's choice (ADR 26-12-08-417 §4). A
	// server that starts alone is the whole control plane coming back.
	if !s.options.Cluster.OthersLiveAtJoin() {
		if err := s.store.BeginPoolHealthChecks(ctx); err != nil {
			return err
		}
		// The pools to wait on before the server reports ready (ADR
		// 26-11-14-624): every one registered before this start, fixed now,
		// after their health checks began and before anything reconciles one.
		if err := s.poolControlPlane.Upgrades().Begin(ctx); err != nil {
			return fmt.Errorf("list the pools to upgrade: %w", err)
		}
	}
	// Before anything resolves or mints a sentinel for one: a secret of the
	// retired exchange type becomes a token secret sent nowhere. It is here
	// rather than in the database migration because its value is sealed, and
	// the migration runs before there is a keyring (ADR 26-11-12-957 §2).
	if err := s.secrets.RetireExchangeSecrets(ctx); err != nil {
		return fmt.Errorf("retire exchange secrets: %w", err)
	}
	// Before anything mints a sentinel: a stored shape read under an older
	// provider table is brought up to date, so the first sandbox after an
	// upgrade already gets the current one.
	if err := s.store.RefreshSecretFormats(ctx); err != nil {
		return fmt.Errorf("refresh secret formats: %w", err)
	}
	// A policy carries the private addresses the operator allows, and the
	// setting is read only at start.
	if err := s.RemarkDestinations(ctx); err != nil {
		return fmt.Errorf("mark proxy policies for the allowed addresses: %w", err)
	}
	// Before anything resolves a provider: a credential an older server kept
	// in a provider's config in the clear is sealed, and an environment
	// reference resolved once, so the instances resolve with their keys and
	// no reconcile meets one unsealed (ADR 26-10-31-694 §4).
	if err := s.store.SealProviderCredentials(ctx, os.LookupEnv); err != nil {
		return fmt.Errorf("seal provider credentials: %w", err)
	}
	// Then each vm provider becomes its driver's type, its key sealed to
	// sealed, and the endpoints the server's environment gave its driver
	// carried into its row: the one read of a driver's variable the server
	// makes (ADR 26-11-11-080 §8).
	if err := s.store.MigrateVMProviders(ctx, os.LookupEnv); err != nil {
		return fmt.Errorf("upgrade vm providers: %w", err)
	}
	// Then the server configuration file's providers, once the stored rows
	// are current and before anything reconciles a pool, so a pool's first
	// reconcile in this run meets its provider as the file says (ADR
	// 26-12-21-261 §7). An entry wrong whatever is stored stops the start;
	// one that conflicts with what is stored is a warning.
	if err := s.providerService.PrepareConfiguredProviders(ctx); err != nil {
		return fmt.Errorf("server configuration file: %w", err)
	}
	conflicts, err := s.providerService.ApplyConfiguredProviders(ctx)
	if err != nil {
		return fmt.Errorf("apply the server configuration file's providers: %w", err)
	}
	if s.options.StartupWarning != nil {
		for _, conflict := range conflicts {
			s.options.StartupWarning(conflict)
		}
	}
	s.watchServerLevels(ctx)
	s.moveSavedHarnessData(ctx)
	if err := s.engine.Start(ctx); err != nil {
		s.stopFailedStart(ctx)
		return err
	}
	// Every pool reconciles once in this run, so a restart with no release
	// move settles its pools without waiting for the drift scan, and the
	// upgrade watch has a reconcile from this run to go on. The mark is
	// eligible at once even for a pool backing off from a failure the last
	// run recorded, so health has this run's error for it within seconds
	// (ADR 26-12-08-903).
	reconcileEveryPool(ctx, s.store, s.poolControlPlane.SchedulePoolStartupPass, "the server started")
	// Each pass over the sandboxes' reports arms the next, from this one on
	// (ADR 26-12-31-025 §5).
	if err := s.engine.MarkDirty(ctx, sandboxes.SandboxReportsResourceType, sandboxes.SandboxReportsID); err != nil {
		s.stopFailedStart(ctx)
		return fmt.Errorf("start the pass over the sandboxes' reports: %w", err)
	}
	s.assets.Start(ctx)
	s.stopPinningUndelivered = runUntilStopped(ctx, s.KeepPinningUndelivered)
	// The machine under every local pool VM, which only the server can read
	// (ADR 26-12-02-595).
	s.stopWatchingHostMemory = runUntilStopped(ctx, s.pools.WatchHostMemory)
	if err := s.EnsureExistingSandboxProviderInstances(ctx); err != nil {
		s.stopFailedStart(ctx)
		return err
	}
	s.watchProviderInstances(ctx)
	return nil
}

// stopFailedStart stops what Start started before it failed. The caller of a
// failed Start does not call Stop, and closes the database next.
func (s *Service) stopFailedStart(ctx context.Context) {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		slog.WarnContext(ctx, "stop the services after a failed start", "error", err)
	}
}

// runUntilStopped runs run in its own goroutine, with a context that ends with
// ctx or when stop is called. stop returns once run has.
func runUntilStopped(ctx context.Context, run func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// moveSavedHarnessData moves what harness save-back saved into each config's
// own files, in the background, at start and while an older server that
// still saves shares the database (ADR 26-12-18-506 §3).
func (s *Service) moveSavedHarnessData(ctx context.Context) {
	s.stopMovingSavedData = runUntilStopped(context.WithoutCancel(ctx), s.harnessConfigs.KeepMovingSavedHarnessData)
}

// watchServerLevels checks, at start and then regularly, that every server
// sharing the database can hold signed-in people to their roles, and whether
// one is from before the store's lock order (checkOlderServers, whose first
// check is InitializeDefaults').
func (s *Service) watchServerLevels(ctx context.Context) {
	s.oidc.CheckServers(ctx)
	s.stopWatchingLevels = runUntilStopped(context.WithoutCancel(ctx), func(ctx context.Context) {
		ticker := time.NewTicker(oidc.CheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.oidc.CheckServers(ctx)
				if err := s.checkOlderServers(ctx); err != nil {
					slog.WarnContext(ctx, "check for servers from before the store's lock order", "error", err)
				}
			}
		}
	})
}

// checkOlderServers tells the store whether a server from before its lock
// order shares the database (store.SetOlderServers). When the servers cannot
// be listed, the store keeps what the last check told it.
func (s *Service) checkOlderServers(ctx context.Context) error {
	older, err := s.options.Cluster.MembersBelow(ctx, model.ServerLevelLockOrder)
	if err != nil {
		return err
	}
	return s.store.SetOlderServers(ctx, len(older) > 0)
}

// Stop shuts down the reconcile engine, waiting for in-flight reconciles, then
// the loops Start left running, waiting for each to return, then the asset
// service's background work, waiting until nothing writes its blob
// store, and the secret service's token renewals, then closes every provider.
//
// Provider close is what releases a backend's own resources -- for wslc, the
// COM session whose lifetime is the pool VM's. Losing the handle when the
// process dies happens to tear that VM down too, but only after the service
// notices, and only for a backend whose resources are bound to this process at
// all. Closing them here makes teardown deterministic rather than incidental.
//
// Every loop has returned when Stop does, whether or not the context Start was
// given has ended: the caller closes the database next, which a loop still
// running would write to.
//
// The engine stops first: a reconcile still in flight may be talking to a
// provider, and closing underneath it would fail the operation rather than let
// it finish. The asset service stops after it for the same reason: a
// reconcile may be fetching a bundle a pool's box is placed with.
// The pinning of sandboxes from before bundles is waited for only once the
// asset service has stopped. It resolves the release's bundles, and a
// resolution runs on past the loop's own context, for up to ten minutes, until
// the asset service ends it.
// The secret service waits for an OAuth token renewal in flight, which may
// have spent the refresh token stored and must store the one that replaced it.
func (s *Service) Stop(ctx context.Context) error {
	var err error
	if s.engine != nil {
		err = s.engine.Stop(ctx)
	}
	if s.stopMovingSavedData != nil {
		s.stopMovingSavedData()
	}
	if s.stopWatchingLevels != nil {
		s.stopWatchingLevels()
	}
	if s.stopWatchingProviders != nil {
		s.stopWatchingProviders()
	}
	if s.stopWatchingHostMemory != nil {
		s.stopWatchingHostMemory()
	}
	err = errors.Join(err, s.assets.Stop(ctx))
	if s.stopPinningUndelivered != nil {
		s.stopPinningUndelivered()
	}
	err = errors.Join(err, s.secrets.Stop(ctx))
	s.SandboxProviderManager().Shutdown()
	return err
}

func (s *Service) registerReconcilers() error {
	if err := s.RegisterJobs(sandboxes.JobConcurrency{
		Sandbox: s.options.SandboxReconcileJobConcurrency,
		Power:   s.options.SandboxPowerReconcileJobConcurrency,
	}); err != nil {
		return err
	}
	// Removes lapsed bindings with their expired events (ADR 26-10-27-880 §3).
	if err := s.engine.Register(store.BindingExpiryResourceType, s.secrets.NewBindingExpiryReconciler()); err != nil {
		return err
	}
	// Clears the refusals nothing has seen lately, which sandbox events carry
	// (ADR 26-12-02-358 §1).
	if err := s.engine.Register(secrets.RejectionExpiryResourceType, s.secrets.NewRejectionExpiryReconciler()); err != nil {
		return err
	}
	return s.poolControlPlane.RegisterJobs(s.SandboxProviderManager(), s.Service)
}

func (s *Service) SandboxProviderManager() *sandbox.ProviderManager {
	return s.Service.SandboxProviderManager()
}

// PoolsUpgrading counts the pools this run has not yet brought onto its agent,
// which the health endpoint waits on (ADR 26-11-14-624), with the last error
// of each that has one, by name (ADR 26-12-02-231).
func (s *Service) PoolsUpgrading(ctx context.Context) services.PoolUpgrades {
	pending := s.poolControlPlane.Upgrades().Pending(ctx)
	count := services.PoolUpgrades{Upgrading: len(pending)}
	for _, pool := range pending {
		if pool.Draining {
			count.Draining++
		}
		if pool.Error != "" {
			count.Errors = append(count.Errors, health.PoolError{Pool: pool.Name, Error: pool.Error})
		}
	}
	return count
}

// OIDCAuthenticator shares the issuer key cache with the OIDC resource.
func (s *Service) OIDCAuthenticator() *auth.OIDCAuthenticator { return s.oidcAuth }

// Assets is the asset API's service, which only a pool reaches.
func (s *Service) Assets() *assets.Service { return s.assets }

// reconcileEveryPool marks every pool for a reconcile with mark, which
// provisions a pool's box again in place when its bundles moved (ADR
// 26-10-24-953 §5). A server start marks so as to cut a failure backoff; a
// moved bundle marks as drift, which does not (ADR 26-12-08-903 §3).
// why says what asked for it, in the warnings when a pool is not marked; the
// drift scan marks it later in any case.
func reconcileEveryPool(ctx context.Context, store *store.Store, mark func(ctx context.Context, projectID, poolID string) error, why string) {
	projects, err := store.ListProjects(ctx)
	if err != nil {
		slog.WarnContext(ctx, why+" but pools were not reconciled", "error", err)
		return
	}
	for _, project := range projects {
		listed, err := store.ListPools(ctx, project.ID)
		if err != nil {
			slog.WarnContext(ctx, why+" but a project's pools were not reconciled", "projectId", project.ID, "error", err)
			continue
		}
		for _, pool := range listed {
			if err := mark(ctx, pool.ProjectID, pool.ID); err != nil {
				slog.WarnContext(ctx, why+" but a pool was not reconciled", "poolId", pool.ID, "error", err)
			}
		}
	}
}
