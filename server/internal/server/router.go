// Package server wires and runs the HTTP server.
package server

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/goroutinedump"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"

	"github.com/discobox-ai/discobox/pkg/requestprogress"

	"github.com/discobox-ai/discobox/server/internal/devbundles"

	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/configfile"
	"github.com/discobox-ai/discobox/pkg/devimage"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/handlers"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/gateways"
	"github.com/discobox-ai/discobox/server/internal/resources/providers"
	"github.com/discobox-ai/discobox/server/internal/rexproject"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/service"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/sshd"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport/carrierhub"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"gorm.io/gorm"
)

const (
	Name    = "Discobox Sandbox Manager"
	Version = "0.1.0"
)

// AppOptions controls application wiring.
type AppOptions struct {
	StartupWarning func(string)
	// Harnesses is what the built-in harnesses resolve against.
	Harnesses harnessdefs.References
	UserID    string
	// DiscobotPublicKey verifies discobot's assertions of who a request is for
	// (ADR 26-10-07-005 §2). Nil refuses every assertion.
	DiscobotPublicKey ed25519.PublicKey
	// AuthRequired leaves the default user out of authentication altogether
	// (authRequired), so every request authenticates as someone.
	AuthRequired bool
	// IrohAdmission is the enrolled-peer gate the iroh listener admits by,
	// checked again per request by IrohPeerAuthenticator. Nil when this
	// server does not listen on iroh.
	IrohAdmission auth.IrohAdmission

	// DataDir is the server's data directory: where sshd reads
	// authorized_keys, and where a release before ADR 26-12-01-961 kept the
	// SSH host key, which the first start imports into the database.
	DataDir string

	// ServerPeer is what GET /api/server/peer serves: this server's own peer ID, which
	// every server has (ADR 0117). Resolved by the caller because the identity
	// is loaded with the iroh configuration, which happens before this
	// constructor runs (ADR 0098).
	ServerPeer services.ServerPeer

	// ServerInfo is what GET /api/server serves: the name this server offers a
	// client registering it (ADR 0116 §2).
	ServerInfo services.ServerInfo

	// IrohListener reports what this server's iroh listener is doing now, as
	// opposed to who it is. Nil on a server with no iroh endpoint.
	IrohListener services.IrohListenerService

	// Keyring seals what the server stores encrypted, over the store's
	// EncryptionKeys. Nil stores it unsealed.
	Keyring *encryption.Keyring
	// DatabaseInDataDir is config.Config.DatabaseInDataDir: false makes a
	// server with no Keyring warn that its private keys are unsealed in a
	// database outside its data directory.
	DatabaseInDataDir bool

	// ReclaimFreePages gives the database file back the pages a bulk delete
	// freed (database.DB.ReclaimFreePages). Nil leaves them in the file.
	ReclaimFreePages func(context.Context) error

	// DispatcherPollInterval is how often the reconcile engine looks for
	// claimable dirty rows beyond in-process wakeups.
	DispatcherPollInterval time.Duration

	SandboxReconcileJobConcurrency      int
	SandboxPowerReconcileJobConcurrency int

	// DevelopmentImages is the watcher-built image set synchronized to every
	// Docker daemon used by a pool provider, and DevelopmentBundles its
	// bundles, which no daemon holds: exported as OCI image layouts, or in
	// build-mode built by a pool's daemon and saved as layouts under
	// DevelopmentBundleDir.
	DevelopmentImages    []devimage.Image
	DevelopmentBundles   []devimage.Bundle
	DevelopmentBundleDir string

	// ControlPlaneStreams receives control-plane connections opened by pool
	// guests whose transport cannot be dialed inward. The caller owns it because
	// it must also be served (see Serve); when nil such backends still start but
	// their agents cannot register.
	ControlPlaneStreams *carrierhub.Hub
	// ChannelStallDumps takes a goroutine dump while a pool's control-plane
	// channel is stalled. Nil takes none.
	ChannelStallDumps *goroutinedump.Writer

	// ListenEndpoints are the endpoints this server is listening on, in
	// config.Config.Listen form. A pool backend that dials the control plane
	// inward derives its address from them, so it offers the agent a transport
	// the server actually answers on rather than assuming one.
	ListenEndpoints []string

	// ServerDefaults are the provider settings the server configures rather
	// than any one provider instance (ADR 0096 §5, configuration file).
	PoolOutbound   pooloutbound.Defaults
	ServerDefaults dockerworker.ServerDefaults

	// WSLCCommand overrides the WSL Containers program the Windows host is
	// checked for.
	WSLCCommand string
	// AssetDir is the blob store bundles are served to pools from (ADR
	// 26-10-16-423 §13). Required.
	AssetDir string

	// ArchiveRetention is how long an archived sandbox is kept before it is
	// purged, for projects that have not set their own. Zero is left zero rather
	// than defaulted here: DefaultAppOptions is production wiring, and the
	// package default is the production answer. See config.Config.
	ArchiveRetention time.Duration

	// InstallDefaultProvider installs this host's default sandbox provider and
	// a default pool on it, once, on the first start that has it set. Off,
	// InitializeDefaults installs neither and writes no installed marker. See
	// config.Config.
	InstallDefaultProvider bool

	// DefaultPoolProfiling makes the default pool, when it is first seeded,
	// with profiling on. See config.Config.
	DefaultPoolProfiling bool

	// ConfiguredGateways is the server configuration file's gateways
	// (ADR 26-10-17-271).
	ConfiguredGateways gateways.Configured
	// ConfiguredProviders is the server configuration file's providers, their
	// secrets read (ADR 26-12-21-261).
	ConfiguredProviders providers.Configured
	// ProviderEndpoints is where providers' Privileged endpoints may point
	// (ADR 26-11-11-080 §3).
	ProviderEndpoints sandbox.EndpointPolicy
}

// DefaultAppOptions returns the production defaults for the app: the
// configuration's own defaults, so a setting's default has one owner, its
// config.Config tag. It names no AssetDir, which every caller sets.
func DefaultAppOptions() AppOptions {
	var cfg config.Config
	if err := configfile.ApplyDefaults(&cfg); err != nil {
		// The defaults are struct tags; config.Load fails on the same error at
		// every server start, and its tests on every build.
		panic(fmt.Sprintf("config defaults: %v", err))
	}
	return AppOptions{
		DispatcherPollInterval:              cfg.DispatcherPollInterval,
		SandboxReconcileJobConcurrency:      cfg.SandboxReconcileJobConcurrency,
		SandboxPowerReconcileJobConcurrency: cfg.SandboxPowerReconcileJobConcurrency,
		InstallDefaultProvider:              cfg.InstallDefaultProvider,
	}
}

// NewRouter creates a chi router backed by the generated OpenAPI server.
func NewRouter(svc services.Services) (*chi.Mux, error) {
	router := chi.NewRouter()
	api := &apiRoutes{handWired: router}
	router.Use(api.middleware)
	RegisterHealthRoutes(router)
	RegisterDocsRoutes(router)
	registerSandboxGitRoutes(router, svc.Sandboxes)
	registerSandboxTransferRoutes(router, svc.Sandboxes)
	registerSandboxHTTPRoutes(router, svc.Sandboxes)
	registerSandboxAgentTerminalRoutes(router, svc.Sandboxes)
	registerSandboxEventRoutes(router, svc.Sandboxes)
	registerSandboxTunnelRoutes(router, svc.Sandboxes)
	registerSandboxRexRoutes(router, svc.Sandboxes)
	registerPoolConsoleRoutes(router, svc.Pools)
	registerPoolLogsRoutes(router, svc.Pools)
	registerPoolSnapshotBuildRoutes(router, svc.Pools)
	registerPoolHTTPAuditRoutes(router, svc.Pools)
	registerPoolPprofRoutes(router, svc.Pools)
	registerPoolGuestImageRoutes(router, svc.Pools)
	generated, err := handlers.NewServer(svc)
	if err != nil {
		return nil, err
	}
	// The body limit wraps the progress middleware, never the reverse:
	// http.MaxBytesReader asks the writer it is given, by type assertion, to
	// close an oversized request's connection, and the progress middleware's
	// writer would hide that from it.
	api.generated = generated
	router.Mount("/", boundInventoryReports(requestprogress.Middleware(generated)))
	return router, nil
}

// NewApp creates the app backed by persistent services. Alongside the router
// it returns the assembled services and store so an in-process, non-HTTP
// caller — the SSH ingress (ADR 0024) — can drive the same
// AcquireSandboxHTTPClient choke point and username resolution an HTTP
// caller would, without a wrapper or a second service assembly.
// The returned shutdown function stops the reconcile engine and closes every
// provider. It is separate from the router because a provider owns resources
// outside this process -- a wslc pool VM, for one -- that outlive the HTTP
// server unless something closes them.
//
// currentReadDB sees every committed write without queuing on SQLite's one
// write connection (database.DB.CurrentRead); readDB may be a replica that lags.
func NewApp(ctx context.Context, writeDB, readDB, currentReadDB *gorm.DB, opts AppOptions) (*chi.Mux, services.Services, *store.Store, func(context.Context) error, error) {
	// Before anything touches the database: an empty directory would put the
	// blob store in the process's working directory.
	if opts.AssetDir == "" {
		return nil, services.Services{}, nil, nil, errors.New("asset directory is required")
	}
	if opts.DataDir == "" {
		return nil, services.Services{}, nil, nil, errors.New("data directory is required")
	}
	if opts.UserID == "" {
		opts.UserID = service.DefaultUserID
	}
	if id := strings.TrimSpace(opts.UserID); strings.HasPrefix(id, auth.WorkloadUserPrefix) || auth.IsPersonID(id) {
		return nil, services.Services{}, nil, nil, errors.New("default user ID uses the workload or person namespace")
	}
	appStore := store.New(writeDB, readDB, store.WithKeyring(opts.Keyring), store.WithCurrentRead(currentReadDB), store.WithReclaim(opts.ReclaimFreePages))
	// Before anything the app owns reads a sealed value: every stored one is
	// brought up to the configured provider (ADR 26-11-02-902 §§4, 5). The
	// iroh endpoint key, read before the app is built, re-seals itself.
	report, err := appStore.PrepareEncryption(ctx)
	if err != nil {
		return nil, services.Services{}, nil, nil, fmt.Errorf("prepare encryption: %w", err)
	}
	logEncryption(opts.Keyring, report, opts.DatabaseInDataDir)
	// On currentReadDB: whether the issuer key exists decides whether this
	// server makes one, and a replica behind would have it skip the key
	// another server made, or fail the create it lost instead of using the
	// winner's key. Not the write handle: every token mint reads the key.
	poolAgentAuth := poolagentauth.NewManager(store.New(writeDB, currentReadDB), opts.Keyring)
	if err := poolAgentAuth.Reseal(ctx); err != nil {
		return nil, services.Services{}, nil, nil, fmt.Errorf("prepare encryption: %w", err)
	}
	// Beside the issuer key, and like it after PrepareEncryption: the host key
	// is a sealed server_state row (ADR 26-12-01-961), re-sealed here if it is
	// stored unsealed and a provider is now configured. Loaded before the
	// router is built, because GET /api/ssh is an ordinary generated handler
	// reading services.Services. Read through the write handle, which sees
	// every committed write even where readDB is a Postgres replica that may
	// lag: a server that loses the race to create the row has to read the
	// winner's. It is one read, at startup, before any service runs.
	sshHostKey, err := sshd.LoadOrCreateHostKey(ctx, store.New(writeDB, writeDB), opts.Keyring, opts.DataDir)
	if err != nil {
		return nil, services.Services{}, nil, nil, fmt.Errorf("load SSH host key: %w", err)
	}
	// This server among those sharing the database (ADR 26-12-08-417): on
	// SQLite it is the only one, and every claim and lease left in the
	// database is an earlier run's; on PostgreSQL others may be running, and
	// their claims and leases are theirs until they expire.
	singleNode := writeDB.Name() != "postgres"
	memberID, err := cluster.DataDirID(opts.DataDir)
	if err != nil {
		return nil, services.Services{}, nil, nil, err
	}
	member, err := cluster.Join(ctx, writeDB, cluster.Options{ID: memberID, Level: model.ServerLevel, SingleNode: singleNode})
	if err != nil {
		return nil, services.Services{}, nil, nil, fmt.Errorf("join the servers sharing the database: %w", err)
	}
	// A start that fails after this leaves the others' view as it found it:
	// the services stop first if they started, letting go of their leases,
	// and the member last.
	joined, started := false, false
	var appServices *service.Service
	defer func() {
		if joined {
			return
		}
		if started {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			if err := appServices.Stop(stopCtx); err != nil {
				log.Printf("stop services after a failed start: %v", err)
			}
			cancel()
		}
		member.Leave()
	}()
	if member.OthersLiveAtJoin() {
		log.Printf("joining the other servers running on this database")
	}
	reconcileEngine, err := reconcile.New(writeDB, reconcile.Options{
		WorkerID:     member.RunID(),
		SingleNode:   singleNode,
		PollInterval: opts.DispatcherPollInterval,
	})
	if err != nil {
		return nil, services.Services{}, nil, nil, err
	}
	developmentBundles := devbundles.New(opts.DevelopmentBundles, opts.DevelopmentBundleDir)
	developmentImageSync, err := dockerworker.NewDevelopmentImageSynchronizer(opts.DevelopmentImages, developmentBundles)
	if err != nil {
		return nil, services.Services{}, nil, nil, fmt.Errorf("configure development image synchronization: %w", err)
	}
	// Pool backends that cannot be dialed inward, and remote pools reached
	// over a control-plane channel, hand their guest-initiated control-plane
	// connections to this hub, each as its pool's; Serve treats it as one more
	// listener for the ordinary handler, whose authentication holds every
	// request on one to that pool's routes (CarrierPoolAuthenticator).
	controlPlaneStreams := opts.ControlPlaneStreams
	// A sandbox is told its discobox:// address only when that address
	// reaches this server: every server has a peer ID (ADR 0117), but a peer
	// ID is dialed only over iroh, and a server not listening on it answers
	// nothing there.
	var addressPeerID string
	if config.HasIrohEndpoint(opts.ListenEndpoints) {
		addressPeerID = opts.ServerPeer.ID
	}
	// Built before the services, like the iroh admission gate: the SSH keys
	// service asks it to re-check, and the SSH server that holds the
	// connections it ends is built after them. It reads the keys through
	// currentReadDB, so the re-check a delete asks for sees the delete
	// (ADR 26-12-10-628 §3).
	sshGrants := sshd.NewGrants(sshd.GrantsOptions{
		DataDir: opts.DataDir,
		Keys:    store.New(writeDB, currentReadDB),
	})
	var peerRevoked func()
	if opts.IrohAdmission != nil {
		peerRevoked = opts.IrohAdmission.Recheck
	}
	oidcStore := store.New(writeDB, currentReadDB)
	// What people, and the sandboxes they created, hold open. Roles are read
	// on currentReadDB, so the check a change asks for sees the change.
	personHolds := auth.NewHolds(auth.PersonRoles{Store: store.New(writeDB, currentReadDB)})
	appServices = service.New(appStore, oidcStore, reconcileEngine, service.Options{
		StartupWarning:                      opts.StartupWarning,
		SandboxReconcileJobConcurrency:      opts.SandboxReconcileJobConcurrency,
		SandboxPowerReconcileJobConcurrency: opts.SandboxPowerReconcileJobConcurrency,
		DevelopmentImageSync:                developmentImageSync,
		DevelopmentBundles:                  developmentBundles,
		Harnesses:                           opts.Harnesses,
		ControlPlaneStreams:                 controlPlaneStreams,
		ChannelStallDumps:                   opts.ChannelStallDumps,
		ListenEndpoints:                     opts.ListenEndpoints,
		Cluster:                             member,
		ArchiveRetention:                    opts.ArchiveRetention,
		DefaultPoolProfiling:                opts.DefaultPoolProfiling,
		ServerPeerID:                        addressPeerID,
		PeerRevoked:                         peerRevoked,
		SSHKeyRevoked:                       sshGrants.Recheck,
		AuthRequired:                        opts.AuthRequired,
		RolesChanged:                        personHolds.Recheck,
		ConfiguredGateways:                  opts.ConfiguredGateways,
		ConfiguredProviders:                 opts.ConfiguredProviders,
		ProviderEndpoints:                   opts.ProviderEndpoints,
		PoolOutbound:                        opts.PoolOutbound,
		ServerDefaults:                      opts.ServerDefaults,
		WSLCCommand:                         opts.WSLCCommand,
		AssetDir:                            opts.AssetDir,
	})
	appServices.SetWorkerAgentAuthManager(poolAgentAuth)
	var defaultsOptions []service.InitializeDefaultsOption
	if !opts.InstallDefaultProvider {
		defaultsOptions = append(defaultsOptions, service.WithoutDefaultProviderInstallation())
	}
	if _, err := appServices.InitializeDefaults(ctx, opts.UserID, defaultsOptions...); err != nil {
		return nil, services.Services{}, nil, nil, err
	}
	if err := appServices.Start(ctx); err != nil {
		return nil, services.Services{}, nil, nil, err
	}
	started = true
	svc := services.Services{
		SSH:            sshIngress(sshHostKey),
		ServerPeer:     opts.ServerPeer,
		ServerInfo:     opts.ServerInfo,
		IrohListener:   opts.IrohListener,
		Projects:       appServices,
		HarnessConfigs: appServices,
		Sandboxes:      appServices,
		Providers:      appServices,
		Pools:          appServices,
		Jobs:           appServices,
		Secrets:        appServices,
		HostTrusts:     appServices,
		SSHKeys:        appServices,
		SkillsSources:  appServices,
		Gateways:       appServices,
		Peers:          appServices,
		OIDC:           appServices,
		Assets:         appServices.Assets(),
		PoolUpgrades:   appServices,
	}
	authenticators := []auth.Authenticator{
		// First, so a forwarded sandbox call can never reach the default user.
		auth.SandboxForwardAuthenticator{Store: appStore},
		auth.PoolAuthenticator{Store: appStore},
		// Next, so a pool's control-plane stream that neither of those
		// claimed is refused before anything that answers as the operator.
		auth.CarrierPoolAuthenticator{},
		appServices.OIDCAuthenticator(),
		// Before the default user, so an assertion is never answered as it.
		auth.DiscobotAuthenticator{PublicKey: opts.DiscobotPublicKey},
		// Last before the default user: a request over iroh that nothing else
		// claimed is its enrolled peer's.
		auth.IrohPeerAuthenticator{Admission: opts.IrohAdmission, UserID: opts.UserID},
	}
	if !opts.AuthRequired {
		authenticators = append(authenticators, auth.DefaultUserAuthenticator{UserID: opts.UserID})
	}
	router := chi.NewRouter()
	api := &apiRoutes{handWired: router}
	router.Use(api.middleware)
	router.Use(auth.Authentication(authenticators...))
	// Once the request is a peer's, so revoking the peer ends it even when it
	// is already open.
	router.Use(auth.HoldIrohPeerRequests(opts.IrohAdmission))
	router.Use(auth.Authorization(
		// First, so a sandbox is held to its role before any authorizer that
		// admits every authenticated principal.
		auth.SandboxRoleAuthorizer{Store: appStore},
		// Next, so a person is answered by their roles alone.
		auth.PersonAuthorizer{Store: appStore},
		auth.WorkloadRoleAuthorizer{Store: oidcStore},
		auth.ProjectAuthorizer{Store: appStore},
		auth.PoolRouteAuthorizer{},
		auth.SSHConnectAuthorizer{},
		auth.AuthenticatedAuthorizer{},
	))
	// Once the request is authorized, so what a person holds open ends when
	// their role no longer allows it.
	router.Use(auth.HoldPersonRequests(personHolds))
	RegisterHealthRoutes(router)
	RegisterDocsRoutes(router)
	registerSandboxGitRoutes(router, appServices)
	registerSandboxTransferRoutes(router, appServices)
	registerSandboxHTTPRoutes(router, appServices)
	registerSandboxAgentTerminalRoutes(router, appServices)
	registerSandboxEventRoutes(router, appServices)
	registerSandboxTunnelRoutes(router, appServices)
	registerSandboxRexRoutes(router, appServices)
	// A project's Rex endpoint asks the project authorization again for
	// every client, which outlives its request, on currentReadDB, so it
	// sees a membership removed at once.
	rexproject.New(ctx, rexproject.SandboxBoxes{Sandboxes: appServices}, auth.ProjectAuthorizer{Store: store.New(writeDB, currentReadDB)}).RegisterRoutes(router)
	registerPoolConsoleRoutes(router, appServices)
	registerPoolLogsRoutes(router, appServices)
	registerPoolSnapshotBuildRoutes(router, appServices)
	registerPoolHTTPAuditRoutes(router, appServices)
	registerPoolPprofRoutes(router, appServices)
	registerPoolGuestImageRoutes(router, appServices)
	generated, err := handlers.NewServer(svc)
	if err != nil {
		return nil, services.Services{}, nil, nil, err
	}
	// The body limit wraps the progress middleware, never the reverse:
	// http.MaxBytesReader asks the writer it is given, by type assertion, to
	// close an oversized request's connection, and the progress middleware's
	// writer would hide that from it.
	api.generated = generated
	router.Mount("/", boundInventoryReports(requestprogress.Middleware(generated)))
	// SSH's only front door, on the same router so SSH is reachable wherever
	// the API is, which is what both `discobox tools ssh` and a written
	// ssh_config rely on (ADR 0057).
	sshServer, err := newSSHServer(opts.DataDir, sshHostKey, svc, appStore, sshGrants)
	if err != nil {
		return nil, services.Services{}, nil, nil, err
	}
	sshd.RegisterConnectRoute(router, sshServer)
	joined = true
	// It runs once the server has stopped serving. The member drains first,
	// so the duties that need the server serving (pools' channels) hand over
	// at once, and leaves last, once the services have let go of the leases
	// they hold, so the others see this server gone when it is.
	shutdown := func(ctx context.Context) error {
		member.Drain()
		defer member.Leave()
		return appServices.Stop(ctx)
	}
	return router, svc, appStore, shutdown, nil
}

// logEncryption says what PrepareEncryption did, and how values are sealed.
// With no provider, a database outside the data directory is warned about on every
// start, whether or not it holds a secret yet: the server's own private keys
// are in it (its iroh identity, its SSH host key, its pool-agent signing key),
// and anyone who can read it or its backups can answer as this server. In the
// data directory they are where the key files were before.
func logEncryption(keyring *encryption.Keyring, report store.EncryptionReport, databaseInDataDir bool) {
	if keyring == nil {
		if !databaseInDataDir {
			log.Printf("encryption: no encryption.provider is set, so this server's private keys (its iroh identity, SSH host key and pool-agent signing key) and %d stored secret values are unsealed in a database outside its data directory: anyone who can read the database or its backups can answer as this server; set encryption.provider", report.Unsealed)
			return
		}
		if report.Unsealed > 0 {
			log.Printf("encryption: no encryption.provider is set; %d stored secret values are not sealed", report.Unsealed)
		}
		return
	}
	provider, keyID := keyring.Provider()
	log.Printf("encryption: sealing with %s key %s", provider, keyID)
	if report.Rewrapped > 0 {
		log.Printf("encryption: rewrapped %d data keys with %s; once no key is left on it, remove encryption.previous and any retired key", report.Rewrapped, provider)
	}
	if report.Resealed > 0 {
		log.Printf("encryption: sealed %d stored values again with their project's data key; nothing is left in an earlier format", report.Resealed)
	}
}
