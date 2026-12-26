package server

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/goroutinedump"
	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/pkg/pprofserve"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/auth/discobot"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/gateways"
	resourceproviders "github.com/discobox-ai/discobox/server/internal/resources/providers"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/service"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport/carrierhub"
	"github.com/discobox-ai/discobox/server/providers"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
)

// Run loads configuration, initializes storage and services, and starts the HTTP server.
func Run(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	reportConfigFile(cfg)
	// The platform's own pool backend is the default on the host it belongs to,
	// so a machine missing what it needs — WSL Containers on Windows — can run
	// no pool at all, and every sandbox create would fail with whatever the
	// platform says about a component that is not installed, which names neither
	// the component nor the one command that installs it.
	//
	// Before the singleton lock, and before anything binds: this reads the
	// configuration and nothing else, and a refusal that came later would have
	// already asked the running server to shut down — so a wrong answer here
	// would cost the user the working server they had rather than just the one
	// that will not start. The CLI reports a server that exits this early from
	// its launch log (endpoint.EnsureRunning).
	//
	// A server told not to install this host's provider is one that drives
	// remote providers, such as a control plane in a container, and does not
	// need the platform's component. It skips the check outright: a pool of
	// the platform's provider that it already has, or is given later, meets a
	// missing component at its first create instead.
	if cfg.InstallDefaultProvider {
		if err := providers.EnsurePlatformPrerequisites(ctx, providers.FactoryOptions{
			WSLCCommand: cfg.WSLCCommand,
		}); err != nil {
			return err
		}
	}
	// Wait until we are the only server on this data directory, asking any
	// incumbent to shut down. This is deferred first so it releases last: the
	// listener cleanup below must have removed the socket before the next
	// server takes the lock and binds it.
	singleton, err := acquireSingleton(ctx, cfg.DataDir, cfg.Listen, func(phase string) {
		writeLauncherRecord(endpoint.StartupWaitFileEnv, phase)
	})
	if err != nil {
		writeLauncherRecord(endpoint.StartupErrorFileEnv, err.Error())
		return err
	}
	defer singleton.release()
	// After the lock, so an incumbent on this data directory has let go of the
	// same address; before the slow work, so startup itself can be profiled.
	_, stopPprof, err := pprofserve.Start(ctx, pprofserve.Config{
		Setting:   "pprofListen",
		Addr:      cfg.PprofListen,
		TokenFile: cfg.PprofTokenFile,
		Remedy:    "set pprofListen, or DISCOBOX_PPROF_LISTEN, to another loopback address, or to off",
	})
	if err != nil {
		return err
	}
	defer stopPprof()
	shutdownTelemetry, err := initTelemetry(ctx, TelemetryOptions{
		MetricsEnabled:       cfg.OTelMetricsEnabled,
		MetricExportInterval: cfg.OTelMetricExportInterval,
		TracesEnabled:        cfg.OTelTracesEnabled,
		LogsEnabled:          cfg.OTelLogsEnabled,
		LogOutput:            cfg.LogOutput,
	})
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
		defer cancel()
		if err := shutdownTelemetry(ctx); err != nil {
			log.Printf("shutdown telemetry: %v", err)
		}
	}()

	// Guest-initiated control-plane connections are served by the same handler
	// as every other request; only the way the connection arrived differs.
	controlPlaneStreams := carrierhub.New()
	defer func() { _ = controlPlaneStreams.Close() }()

	// Bind before initializing, and answer while initializing.
	//
	// Everything below this point is slow at least once: opening the database,
	// migrating it, building the services, reaching a registry to seed the
	// built-in harness configs. Done before anything was listening, all of it
	// would leave a client a refused connection to look at and no way to tell a
	// server still coming up from one that died on startup — two very different
	// problems that would look identical, with a CLI sitting out its whole
	// start timeout with nothing to report.
	//
	// Every endpoint but iroh's: it answers as this server's identity, which is
	// kept sealed in the database, so it binds once that is read (ADR
	// 26-11-24-664 §3).
	otherEndpoints, irohEndpoints := splitIrohEndpoints(cfg.Listen)
	listeners, err := listenAll(ctx, otherEndpoints)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer cleanupListeners(listeners)
	// The hub has no address to log: every connection on it was opened by a
	// pool guest through its own transport.
	listeners = append(listeners, serverListener{Listener: controlPlaneStreams, display: "pool control-plane streams"})

	startup := newStartupHandler("opening the database")
	httpServer := &http.Server{
		Handler:           startup,
		ReadHeaderTimeout: 10 * time.Second,
		// No ReadTimeout/WriteTimeout: those set absolute per-request conn
		// deadlines that survive protocol upgrades (exec attach websockets
		// proxied to pool agents) and cut long-lived streams (log follows) off
		// mid-flight. Liveness comes from ReadHeaderTimeout,
		// IdleTimeout, and websocket keepalive pings on attach tunnels.
		IdleTimeout: 120 * time.Second,
		BaseContext: baseContext,
		ConnContext: connContext,
	}
	// stopServing is every way the HTTP server is stopped on purpose. It says
	// so in the holder record before the listeners close: from then on a
	// server starting against this data directory cannot reach this one, and
	// must wait for it rather than refuse it as unreachable.
	stopServing := func(ctx context.Context) error {
		singleton.markStopping()
		return httpServer.Shutdown(ctx)
	}
	// Gracefully shut down on context cancellation (SIGINT/SIGTERM) so the
	// listeners are released promptly instead of dying with the process. Armed
	// before the slow work below, so an interrupt during startup is honored.
	go shutdownOnCancel(ctx, stopServing) //nolint:gosec // G118: intentional detached context for post-cancellation drain.
	serving := &serveGroup{server: httpServer}
	serving.serve(listeners)

	if cfg.Release != nil {
		startup.setPhase("downloading release images")
		_, err := imagecache.Open(cfg.ImageCacheDir).Stage(ctx, cfg.Release.Images.References(runtime.GOOS, runtime.GOARCH), imagecache.Options{
			OnProgress: func(p imagecache.Progress) {
				startup.setPhase(fmt.Sprintf("downloading release images (%d/%d): %s", p.Index, p.Images, p.Image))
			},
		})
		if err != nil {
			return fmt.Errorf("stage release images: %w", err)
		}
		startup.setPhase("opening the database")
	}
	db, err := database.New(database.Config{
		Driver:  cfg.DatabaseDriver,
		DSN:     cfg.DatabaseDSN,
		ReadDSN: cfg.DatabaseReadDSN,
		// Goroutine dumps of a stalled statement are diagnostics, not
		// precious: state, not data.
		StallDumpDir: filepath.Join(cfg.StateDir, "database-stalls"),
	})
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	// Held until the services have started: what a start writes on the
	// assumption that nothing else is writing it (the schema upgrade, the
	// default data, the sweeps that bring stored rows up to this release) is
	// written by one server sharing the database at a time (ADR 26-12-08-417
	// §2). Nothing on SQLite, which no other server shares.
	startup.setPhase("waiting for other servers on the database to finish starting")
	unlockStartup, err := cluster.LockStartup(ctx, db.Write)
	if err != nil {
		return fmt.Errorf("take the startup lock: %w", err)
	}
	startupLocked := true
	defer func() {
		if startupLocked {
			unlockStartup()
		}
	}()
	startup.setPhase("migrating the database")
	if err := db.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	if !config.HasIrohEndpoint(cfg.Listen) {
		issuers, err := store.New(db.Write, db.CurrentRead()).ListOIDCIssuers(ctx)
		if err != nil {
			return fmt.Errorf("read OIDC trust: %w", err)
		}
		if err := checkTrustWithoutIroh(cfg, issuers); err != nil {
			return err
		}
	}
	startup.setPhase("analyzing the database")
	db.Maintain(ctx)

	// A provider that cannot reach its key, or whose key cannot wrap, fails
	// here, before anything is served (ADR 26-11-02-902 §3).
	startup.setPhase("connecting to the encryption provider")
	keyring, err := encryption.New(ctx, cfg.Encryption, store.NewEncryptionKeys(db.Write, db.CurrentRead()))
	if err != nil {
		return fmt.Errorf("initialize encryption: %w", err)
	}
	defer keyring.Close()

	// A store of its own, before the app's: the identity is read before the
	// services are built, so the iroh endpoint is up while they start. Its
	// reads decide its writes (a missing row is created, a lost create read
	// back), so they are made where a replica cannot lag behind them.
	//
	// The iroh gate reads enrollments through it too, once NewApp returns:
	// whether a peer is enrolled decides whether it is admitted and whether
	// what it holds open ends, and the re-check a revocation asks for runs
	// the moment the delete commits (ADR 26-12-10-585 §2).
	startup.setPhase("reading the server's identity")
	currentStore := store.New(db.Write, db.CurrentRead())
	irohAdmission, irohPeerID, irohWatch, err := configureIroh(ctx, currentStore, keyring, cfg.DataDir, irohEndpoints, cfg.Iroh)
	if err != nil {
		return err
	}
	if len(irohEndpoints) > 0 {
		irohListeners, err := listenAll(ctx, irohEndpoints)
		if err != nil {
			return fmt.Errorf("listen: %w", err)
		}
		defer cleanupListeners(irohListeners)
		// Served by the same startup handler as every other endpoint, which
		// reports the phases still to come.
		serving.serve(irohListeners)
		listeners = append(listeners, irohListeners...)
	}

	// Nil, not a nil *irohd.Admission, when there is no iroh listener: an
	// interface holding a nil pointer is not nil.
	var irohGate auth.IrohAdmission
	if irohAdmission != nil {
		irohGate = irohAdmission
	}
	var discobotKey ed25519.PublicKey
	if cfg.DiscobotPublicKey != "" {
		// Validated with the configuration; parsed again for the key itself.
		if discobotKey, err = discobot.ParsePublicKey(cfg.DiscobotPublicKey); err != nil {
			return fmt.Errorf("discobotPublicKey: %w", err)
		}
	}

	// Validated by config.Load already; asked again for the routes.
	defaultGateways, projectGateways, err := cfg.GatewayRoutes()
	if err != nil {
		return err
	}
	// The providers' secrets are read here, once: a variable unset or a file
	// that cannot be read stops the server (ADR 26-12-21-261 §2).
	defaultProviders, projectProviders, err := cfg.ConfiguredProviders(os.LookupEnv, os.ReadFile)
	if err != nil {
		return fmt.Errorf("server configuration file: %w", err)
	}

	startup.setPhase("starting services")
	var imageCache *imagecache.Layout
	if dir := strings.TrimSpace(cfg.ImageCacheDir); dir != "" {
		imageCache = imagecache.Open(dir)
	}
	router, appServices, appStore, shutdownApp, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), AppOptions{
		StartupWarning:      startup.addWarning,
		DataDir:             cfg.DataDir,
		ServerPeer:          serverPeer(irohPeerID),
		ServerInfo:          services.ServerInfo{Name: cfg.Name},
		IrohListener:        irohListenerService(irohWatch),
		ControlPlaneStreams: controlPlaneStreams,
		ChannelStallDumps: &goroutinedump.Writer{
			Dir: filepath.Join(cfg.StateDir, "channel-stalls"), Every: time.Minute, Keep: 20,
		},
		UserID:                              service.DefaultUserID,
		DiscobotPublicKey:                   discobotKey,
		AuthRequired:                        cfg.AuthRequired,
		IrohAdmission:                       irohGate,
		Keyring:                             keyring,
		DatabaseInDataDir:                   cfg.DatabaseInDataDir(),
		ReclaimFreePages:                    db.ReclaimFreePages,
		DispatcherPollInterval:              cfg.DispatcherPollInterval,
		SandboxReconcileJobConcurrency:      cfg.SandboxReconcileJobConcurrency,
		SandboxPowerReconcileJobConcurrency: cfg.SandboxPowerReconcileJobConcurrency,
		DevelopmentImages:                   cfg.DevelopmentImages,
		DevelopmentBundles:                  cfg.DevelopmentBundles,
		DevelopmentBundleDir:                filepath.Join(cfg.CacheDir, "development-bundles"),
		Harnesses:                           cfg.Harnesses,
		ListenEndpoints:                     cfg.Listen,
		ArchiveRetention:                    cfg.ArchiveRetention,
		InstallDefaultProvider:              cfg.InstallDefaultProvider,
		DefaultPoolProfiling:                cfg.DefaultPoolProfiling,
		ConfiguredGateways:                  gateways.Configured{Default: defaultGateways, ByProject: projectGateways},
		ConfiguredProviders:                 resourceproviders.Configured{Default: defaultProviders, ByProject: projectProviders},
		PoolOutbound:                        cfg.PoolOutbound,
		ProviderEndpoints:                   sandbox.EndpointPolicy{Allowed: cfg.ProviderEndpoints, Proxy: sandbox.EnvironmentProxy()},
		ServerDefaults: dockerworker.ServerDefaults{
			SandboxBaseImage: cfg.DockerSandboxBaseImage,
			PoolAgentBundle:  cfg.PoolAgentBundle,
			AgentBundle:      cfg.AgentBundle,
			Release:          cfg.Release,
			ImageRetention:   cfg.ImageRetention,
			ImageCache:       imageCache,
		},
		WSLCCommand: cfg.WSLCCommand,
		AssetDir:    cfg.AssetDir,
	})
	if err != nil {
		return fmt.Errorf("initialize app: %w", err)
	}
	// Runs however this returns from here, not only on cancellation: a
	// listener error, or a start refused below (no harness to run), tears the
	// backends down too and lets go of this server's leases, so the others
	// do not wait out a TTL for a server that is not running. The HTTP server
	// has stopped accepting by then, so nothing new arrives mid-teardown.
	defer func() {
		// Serve can also return on a listener error, with nothing having
		// marked the stop yet.
		singleton.markStopping()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := shutdownApp(shutdownCtx); err != nil {
			log.Printf("shut down services: %v", err)
		}
	}()
	stopGauges, err := registerDatabaseGauges(appStore, time.Now)
	if err != nil {
		return err
	}
	// Before the database closes: telemetry's own shutdown, after it, exports
	// once more, and would read a closed database.
	defer func() {
		if err := stopGauges(); err != nil {
			log.Printf("stop the database gauges: %v", err)
		}
	}()
	startupLocked = false
	unlockStartup()
	// The iroh gate has been answering from authorized_ids alone since the
	// listener bound; this is the managed layer arriving (ADR 0095 §4, enrolled iroh IDs). Any
	// peer parked waiting for it is released here. If startup had failed
	// before this line, cleanupListeners would have closed the endpoint and
	// refused them instead.
	//
	// The identity's store, not appStore, whose reads go to the read pool: a
	// replica there may lag behind a revocation (store/REVIEW.md).
	if irohAdmission != nil {
		irohAdmission.SetStore(currentStore)
	}

	// A server that seeded no harness has nothing it can run: sandbox create
	// resolves a harness or refuses (ADR 0048), so every route it would serve
	// ends in the same error. Seeding tolerates an image it cannot inspect
	// because the harnesses that did seed still work; none of them is not a
	// degraded server but a broken one, and the cause is always outside the
	// product — an image published without its manifest labels (ADR 0086 §1), a
	// Docker daemon that is not running, a registry that cannot be reached.
	// So the process refuses to serve, saying why for each image, rather than
	// handing over a router that reports itself ready and cannot make a sandbox.
	startup.setPhase("checking the built-in harnesses")
	defaultProject, err := appStore.GetDefaultProjectForUser(ctx, service.DefaultUserID)
	if err != nil {
		return fmt.Errorf("resolve the default project: %w", err)
	}
	if err := appServices.HarnessConfigs.EnsureHarnessAvailable(ctx, defaultProject.ID); err != nil {
		return err
	}

	router.Post("/shutdown", shutdownRoute(stopServing))

	handler := otelhttp.NewHandler(router, "discobox-server")
	// From here the endpoints serve the API instead of a startup status. The
	// listeners have been accepting since before the database was opened, so
	// nothing rebinds and no client is dropped.
	startup.setReady(handler, appServices.PoolUpgrades)
	for _, listener := range listeners {
		log.Printf("listening on %s", listener.display)
		// Beside the address, not instead of it: the address is what an
		// operator reads and enrolls, and this is what a peer dials when
		// discovery cannot resolve it (ADR 0097 §3).
		if fallback, err := irohFallbackURL(listener.display); err == nil {
			log.Printf("without discovery, dial %s", fallback)
		}
		log.Printf("openapi spec available at %s/openapi.yaml", listener.display)
		log.Printf("api docs available at %s/docs", listener.display)
	}
	return serving.wait()
}

// writeLauncherRecord atomically replaces the per-launch file the environment
// variable env names, if the CLI that launched this server set it, with text.
// Atomic so the launcher never reads a partial record. The launcher creates the
// file before the launch and removes it when it is done waiting, so a file
// that is gone is not recreated: nobody would read it, or remove it.
func writeLauncherRecord(env, text string) {
	path := os.Getenv(env)
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".server-launch-record-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(text)
	if closeErr := f.Close(); writeErr == nil && closeErr == nil {
		_ = os.Rename(f.Name(), path)
	}
}

type serverListener struct {
	net.Listener
	display string
	cleanup func()
}

const (
	// reclaimTimeout bounds how long listenWithReclaim waits for a previous
	// server to release an endpoint before giving up.
	reclaimTimeout = 5 * time.Second
	// reclaimRetryInterval is the backoff between bind attempts while waiting
	// for an endpoint to be released.
	reclaimRetryInterval = 100 * time.Millisecond
)

func listenAll(ctx context.Context, endpoints []string) ([]serverListener, error) {
	listeners := make([]serverListener, 0, len(endpoints))
	for _, endpoint := range endpoints {
		listener, err := listenWithReclaim(ctx, endpoint)
		if err != nil {
			cleanupListeners(listeners)
			return nil, err
		}
		listeners = append(listeners, listener)
	}
	return listeners, nil
}

// listenWithReclaim binds a single endpoint, retrying while the address is still
// held by a previous server. On each in-use failure it re-requests shutdown of
// whoever holds the endpoint, then retries until reclaimTimeout elapses. This
// replaces a fixed post-shutdown sleep with a verified reclaim: we bind as soon
// as the address is actually free rather than guessing a drain time.
func listenWithReclaim(ctx context.Context, raw string) (serverListener, error) {
	deadline := time.Now().Add(reclaimTimeout)
	for {
		listener, display, cleanup, err := endpoint.Listen(raw)
		if err == nil {
			return serverListener{Listener: listener, display: display, cleanup: cleanup}, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) || !time.Now().Before(deadline) {
			return serverListener{}, err
		}
		requestEndpointShutdown(ctx, raw, takeoverShutdownReason("needs "+raw))
		select {
		case <-ctx.Done():
			return serverListener{}, ctx.Err()
		case <-time.After(reclaimRetryInterval):
		}
	}
}

func cleanupListeners(listeners []serverListener) {
	for _, listener := range listeners {
		if listener.cleanup != nil {
			listener.cleanup()
		}
	}
}

// shutdownExistingLocalServer asks any server currently listening on the given
// endpoints to shut down. It is best-effort: unreachable endpoints are ignored.
// Every endpoint is contacted (not just the first per scheme) so a stray server
// holding only one of them is still told to leave.
func shutdownExistingLocalServer(ctx context.Context, endpoints []string, reason string) {
	for _, endpoint := range endpoints {
		requestEndpointShutdown(ctx, endpoint, reason)
	}
}

// requestEndpointShutdown POSTs /shutdown to a single endpoint, saying why in
// reason, ignoring any error (including an unreachable endpoint).
func requestEndpointShutdown(ctx context.Context, raw, reason string) bool {
	shutdownCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	target, err := endpoint.Parse(raw)
	if err != nil {
		return false
	}
	baseURL, client, err := endpoint.HTTPClient(target, nil)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(shutdownCtx, http.MethodPost, baseURL+"/shutdown", nil)
	if err != nil {
		return false
	}
	req.Header.Set(endpoint.ShutdownReasonHeader, reason)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	log.Printf("requested shutdown of existing server at %q", raw)
	return true
}

// serveGroup serves one HTTP server on listeners added as they bind: the
// iroh endpoint binds after the others (ADR 26-11-24-664 §3). The first
// listener to fail shuts the server down, which ends every other.
type serveGroup struct {
	server *http.Server
	wg     sync.WaitGroup
	mu     sync.Mutex
	err    error
}

func (g *serveGroup) serve(listeners []serverListener) {
	for _, listener := range listeners {
		g.wg.Go(func() {
			err := g.server.Serve(listener)
			if err == nil || errors.Is(err, http.ErrServerClosed) {
				return
			}
			// Log before teardown so the listener failure is visible immediately.
			log.Printf("shutting down: listener %s failed: %v", listener.display, err)
			g.mu.Lock()
			first := g.err == nil
			if first {
				g.err = fmt.Errorf("%s: %w", listener.display, err)
			}
			g.mu.Unlock()
			if first {
				_ = g.server.Shutdown(context.Background())
			}
		})
	}
}

// wait returns once every listener has stopped serving, with the first
// listener's failure.
func (g *serveGroup) wait() error {
	g.wg.Wait()
	if g.err != nil {
		return fmt.Errorf("server failed: %w", g.err)
	}
	return nil
}

// reportConfigFile says which configuration file this server read, because a
// file at a path nothing prints is a file nobody knows to write.
//
// When there is none it refreshes the reference beside where it belongs, so
// what an operator finds there lists every setting this server has. A reference
// that cannot be written is logged and not fatal: it is documentation, and a
// read-only configuration directory is an ordinary way to run a server.
func reportConfigFile(cfg *config.Config) {
	switch {
	case cfg.ConfigFile == "":
		log.Printf("configuration: %s is set empty, so no configuration file is read", config.ConfigFileVar)
	case cfg.ConfigFileRead:
		log.Printf("configuration: read %s", cfg.ConfigFile)
	default:
		if example, err := config.RefreshExample(cfg.ConfigFile); err != nil {
			log.Printf("configuration: no file at %s, and its reference could not be written: %v", cfg.ConfigFile, err)
		} else {
			log.Printf("configuration: no file at %s; every setting is listed in %s", cfg.ConfigFile, example)
		}
	}
	// A warning is not labeled with the file: a retired encryptionKey warns
	// from the environment as well as from it.
	for _, warning := range cfg.Warnings {
		log.Printf("configuration: %s", warning)
	}
}

// connContext is what every connection the server accepts tells its requests
// about where it came from. A stream the iroh listener accepted carries the
// enrolled identity its peer proved, for IrohPeerAuthenticator; a stream a
// pool's guest opened carries its pool, which every request on it is held to
// (ADR 26-10-30-875 §3). Both are type switches on the connection itself, so
// a listener that wraps either kind of connection loses what it says. The
// connection itself is kept too, for describePeer to name who sent a request.
func connContext(ctx context.Context, conn net.Conn) context.Context {
	ctx = context.WithValue(ctx, acceptedConnKey{}, conn)
	switch conn := conn.(type) {
	case *endpoint.IrohPeerConn:
		return auth.WithIrohPeer(ctx, conn.Peer)
	case *carrierhub.Conn:
		return auth.WithCarrierPool(ctx, conn.PoolID)
	}
	return ctx
}

func loadConfig() (*config.Config, error) {
	endpoint.LoadServerEnvFile()
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	return cfg, nil
}

// checkTrustWithoutIroh refuses a configuration with no iroh endpoint that
// would leave its operator, or a person, no way in. The operator connects
// over iroh once people sign in with tokens, so a people issuer needs one,
// and is no substitute for one (ADR 26-12-14-049 §1).
func checkTrustWithoutIroh(cfg *config.Config, issuers []model.OIDCIssuer) error {
	workloads := 0
	for i := range issuers {
		if issuers[i].People() {
			return errors.New("a people OIDC issuer requires an iroh endpoint in listen")
		}
		workloads++
	}
	if cfg.AuthRequired && cfg.DiscobotPublicKey == "" && workloads == 0 {
		return errors.New("authRequired requires a trusted OIDC issuer, discobotPublicKey or an iroh endpoint in listen")
	}
	return nil
}
