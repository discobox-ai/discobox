package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-faster/jx"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxservices"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	sandboxtools "github.com/discobox-ai/discobox/pkg/tools"
	"github.com/discobox-ai/discobox/sandbox-agent/agenttls"
	"github.com/discobox-ai/discobox/sandbox-agent/approvalwait"
	"github.com/discobox-ai/discobox/sandbox-agent/autostop"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/credentials"
	"github.com/discobox-ai/discobox/sandbox-agent/desktop"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/files"
	harnesshooks "github.com/discobox-ai/discobox/sandbox-agent/hooks"
	"github.com/discobox-ai/discobox/sandbox-agent/intake"
	"github.com/discobox-ai/discobox/sandbox-agent/meta"
	"github.com/discobox-ai/discobox/sandbox-agent/monitors"
	"github.com/discobox-ai/discobox/sandbox-agent/oomwatch"
	"github.com/discobox-ai/discobox/sandbox-agent/ports"
	"github.com/discobox-ai/discobox/sandbox-agent/provision"
	"github.com/discobox-ai/discobox/sandbox-agent/rawsecrets"
	"github.com/discobox-ai/discobox/sandbox-agent/resources"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/secretswatch"
	"github.com/discobox-ai/discobox/sandbox-agent/services"
	"github.com/discobox-ai/discobox/sandbox-agent/sourceconverge"
	"github.com/discobox-ai/discobox/sandbox-agent/sourcesready"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

type Identity struct {
	ProjectID string
	SandboxID string
	PoolID    string
}

type Config struct {
	// Autostop supplies policy settings and filesystem paths. Runtime execs,
	// primary status and idle timeout are wired by the server.
	Autostop              autostop.Config
	Identity              Identity
	ControlPlanePublicKey string
	ListenAddress         string
	WorkingRoot           string
	ExecDefaults          config.ExecDefaults
	RuntimeDir            string
	DatabasePath          string
	Env                   map[string]string
	Prompt                []string
	// Description, Tags and MetaName seed the meta file when the sandbox has
	// none (ADR 0136, ADR 26-11-16-207 §4).
	Description string
	Tags        map[string]string
	MetaName    string
	Resources   config.ResourceConfig
	// PoolPublicKey verifies the tokens the pool signs to deliver runtime
	// config, and nothing else (ADR 26-10-08-127 §3). Empty accepts none.
	PoolPublicKey string
	// AwaitsRuntimeConfig holds the first harness launch and the declared
	// services until an applied runtime-config document grants readiness
	// (ADR 26-10-08-127 §6).
	AwaitsRuntimeConfig bool
	Harness             config.Harness
	Sources             []sandboxconfig.Source
	Skills              sandboxconfig.Skills
	SkillsSources       []sandboxconfig.SkillsSource
	Installer           terminal.Installer
	ExecUnitManager     execs.UnitManager
	ExecAuditRecorder   execs.AuditRecorder
	Store               *agentstore.Store
	// SecretEnv returns the sandbox's current secret-bound env->sentinel map.
	// Serve wires this to a live secretswatch.Watcher; callers that build a
	// router directly (e.g. tests) may leave it nil.
	SecretEnv func() map[string]string
	// SecretMetadata returns the per-variable secret metadata beside it (ADR
	// 26-12-03-730), wired by Serve with SecretEnv. Nil is none.
	SecretMetadata func() map[string]sandboxconfig.SecretMetadata
	// RawSecrets holds the sandbox's raw secrets (ADR 26-10-27-840). Serve
	// builds one and keeps it filled from the pool; callers that build a
	// router directly may leave it nil, which holds none.
	RawSecrets *rawsecrets.Holder
	// CredentialsBridgePath overrides where the agent credentials relay reads
	// the pool-staged mTLS material and endpoint. Empty uses the documented
	// mount path.
	CredentialsBridgePath string
	// RuntimeConfig is the runtime-config intake the pool delivers to (ADR
	// 0126 §3). The binary opens it before serving, so the document it kept is
	// applied before anything reads its files, and the idle timeout that
	// document carries is the one the idle stop starts with; nil leaves the
	// routes answering that there is no intake.
	RuntimeConfig *intake.Intake
	// Provision is the box's provisioning this boot, which the binary runs
	// beside the server (ADR 26-10-16-423 §5): the primary terminal and the
	// declared services wait for their provisioning dependencies, and the status report
	// carries its document. nil waits for nothing and reports none.
	Provision *provision.Tracker
	// ProvisionLogs is the directory of Provision's feature logs, which the
	// provisioning log route serves (ADR 26-11-25-752 §4); empty is
	// provision.LogDir.
	ProvisionLogs string
	// ClearCaches empties the sandbox's declared cache paths in place and
	// returns them (boot.ClearCaches). nil answers the cache-clear route that
	// the agent clears nothing.
	ClearCaches func() ([]string, error)
	// Reprovision runs the box's failed features again, in place, and is
	// the document once that run has started or been joined
	// (ADR 26-11-11-560 §§1, 5). nil, as on a box with no provisioning,
	// answers the reprovision route with a conflict.
	Reprovision func() provisionspec.Status
	// WorkloadCap is the cap the binary set on the box's workload when it
	// started (workload.Apply), which an out-of-memory kill at it reports as
	// its limit; zero is none.
	WorkloadCap int64
	// TLS is the keypair the agent serves its API over TLS alone with, as its
	// pool reaches it (ADR 26-10-29-481 §3). nil serves plain HTTP alone.
	TLS *agenttls.Keypair
	// DesktopTokenPath is the desktop's access token: made at the agent's
	// start when there is none, and reported on the desktop's service. Empty,
	// as in a test that builds a router, makes none and reports none.
	DesktopTokenPath string
}

func ConfigFromHarnessConfig(cfg config.Config) Config {
	return Config{
		Identity: Identity{
			ProjectID: cfg.Identity.ProjectID,
			SandboxID: cfg.Identity.SandboxID,
			PoolID:    cfg.Identity.PoolID,
		},
		ControlPlanePublicKey: cfg.ControlPlanePublicKey,
		ListenAddress:         cfg.ListenAddress,
		WorkingRoot:           cfg.WorkingRoot,
		ExecDefaults:          cfg.ExecDefaults,
		RuntimeDir:            cfg.RuntimeDir,
		DatabasePath:          cfg.DatabasePath,
		Env:                   cfg.Env,
		Prompt:                cfg.Prompt,
		Description:           cfg.Description,
		Tags:                  cfg.Tags,
		MetaName:              cfg.MetaName,
		Resources:             cfg.Resources,
		PoolPublicKey:         cfg.PoolPublicKey,
		AwaitsRuntimeConfig:   cfg.AwaitsRuntimeConfig,
		Harness:               cfg.Harness,
		Sources:               cfg.Sources,
		Skills:                cfg.Skills,
		SkillsSources:         cfg.SkillsSources,
		DesktopTokenPath:      desktop.TokenPath,
	}
}

func NewRouter(cfg Config) (*chi.Mux, error) {
	built, err := newRouterAndManager(cfg)
	return built.router, err
}

// agentRuntime is everything newRouterAndManager builds. Serve owns the pieces
// that need a context to run under; NewRouter takes only the router.
type agentRuntime struct {
	router     *chi.Mux
	terminals  *terminal.Service
	execs      *execs.Manager
	services   *services.Manager
	store      *agentstore.Store
	portsWatch *ports.Watcher
	oomKills   *oomwatch.Watcher
	autostop   *autostop.Policy
	// approvalWaits are the waits the credentials relay records and the
	// idle stop reads.
	approvalWaits *approvalwait.Tracker
	listenAddr    string
	// awaitSources is the readiness gate — a push-delivered sandbox's working
	// tree, or the first runtime-config document a pool delivers — nil when
	// there is nothing to wait for. Built once and shared, because
	// everything that reads the tree at boot has to be behind the same answer:
	// a second, independently constructed copy of "wait for delivery" is how
	// one of them goes stale.
	awaitSources func(context.Context) error
	// sourceConverger clones the sources the runtime-config document names
	// and answers their origins' credential helper (ADR 0126 §4).
	sourceConverger *sourceconverge.Converger
	// rex is the box's rex-server, which TTY execs run under when the box
	// has the rex feature (ADR 26-12-08-817); nil when it has no
	// provisioning to ask.
	rex *rexexec.Runtime
}

// defaultListenAddress is where the agent serves when the manifest names no
// address. It is also what the port watcher excludes from what it reports.
const defaultListenAddress = ":3003"

func newRouterAndManager(cfg Config) (agentRuntime, error) {
	if cfg.WorkingRoot == "" {
		// The agent runs inside the sandbox, so the sandbox's platform is
		// the one it was built for.
		cfg.WorkingRoot = sandboxpath.For(platform.Current()).WorkingRoot()
	}
	if cfg.RuntimeDir == "" {
		cfg.RuntimeDir = "/run/discobox/harness-terminals"
	}
	if cfg.Resources.SampleInterval <= 0 {
		cfg.Resources.SampleInterval = time.Second
	}
	if cfg.Resources.RetentionCount <= 0 {
		cfg.Resources.RetentionCount = 300
	}
	if cfg.ListenAddress == "" {
		cfg.ListenAddress = defaultListenAddress
	}
	localStore := cfg.Store
	execAudit := cfg.ExecAuditRecorder
	if localStore == nil && execAudit == nil {
		st, err := agentstore.Open(context.Background(), cfg.DatabasePath)
		if err != nil {
			return agentRuntime{}, err
		}
		st.KeepReclaimed(context.Background())
		localStore = st
		execAudit = st
	}
	if execAudit == nil && localStore != nil {
		execAudit = localStore
	}
	authenticator, err := NewSignedTokenAuthenticator(cfg.Identity, cfg.ControlPlanePublicKey, cfg.PoolPublicKey)
	if err != nil {
		return agentRuntime{}, err
	}
	// A box with the rex feature runs its TTY execs under rex-server (ADR
	// 26-12-08-817). The runtime is made before the exec manager, which
	// places runs on it; which blocks still belong to a run is the manager's
	// to answer, once there is one.
	var execManager *execs.Manager
	var terminals *terminal.Service
	rex := newRexRuntime(cfg, localStore, func() *execs.Manager { return execManager }, func() *terminal.Service { return terminals })
	var rexRuntime execs.RexRuntime
	if rex != nil {
		rexRuntime = rex
	}
	var rexRuns execs.RexRunStore
	if localStore != nil {
		rexRuns = localStore
	}
	// One exec runtime backs both plain execs and terminals.
	execManager, err = execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot:     cfg.WorkingRoot,
		DefaultWorkdir:  cfg.ExecDefaults.Workdir,
		SourceRoot:      cfg.ExecDefaults.SourceRoot,
		DefaultUser:     execDefaultUser(cfg.ExecDefaults),
		RuntimeDir:      cfg.RuntimeDir,
		DatabasePath:    cfg.DatabasePath,
		Env:             cfg.Env,
		SecretEnv:       cfg.SecretEnv,
		FileSecrets:     cfg.Harness.FileSecrets,
		SecretMetadata:  cfg.SecretMetadata,
		RawSecrets:      rawSecretDeliveries(cfg.RawSecrets),
		RawSecretPath:   rawSecretPath(cfg.RawSecrets),
		AwaitRawSecrets: awaitRawSecrets(cfg.RawSecrets, cfg.RuntimeConfig),
		Units:           cfg.ExecUnitManager,
		Audit:           execAudit,
		Logs:            localStore,
		Rex:             rexRuntime,
		RexStore:        rexRuns,
		AgentPath:       stableAgentPath,
	})
	if err != nil {
		return agentRuntime{}, err
	}
	// A skills source's target may be home-relative (ADR 26-11-01-692 §3).
	// It is expanded here, once, against the home every exec starts in, so
	// nothing from here on — the readiness gate, skill links, the git route,
	// status, convergence — reads a `~`. A home that does not resolve leaves
	// such a target as it was: convergence refuses it, naming why, so it is
	// never cloned, and the rest find no checkout there.
	sourcesHome, _, err := runUserHome(execManager)
	if err != nil {
		slog.Default().Warn("sandbox user's home did not resolve; a home-relative source target is left unexpanded", "error", err)
		sourcesHome = ""
	}
	sandboxPaths := sandboxpath.For(platform.Current())
	cfg.Sources = sandboxconfig.ExpandSourcesHome(sandboxPaths, sourcesHome, cfg.Sources)
	cfg.SkillsSources = sandboxconfig.ExpandSkillsSourcesHome(sandboxPaths, sourcesHome, cfg.SkillsSources)
	// nil only for a sandbox no pool delivers runtime config to and whose
	// sources were in place before its container was created.
	awaitSources := sourcesready.Gate(cfg.Sources, cfg.AwaitsRuntimeConfig, "", slog.Default())
	var awaitProvision func(context.Context) error
	if cfg.Provision != nil {
		// A terminal's launch also waits for the rex feature a box asked for
		// (ADR 26-12-08-817), on its caller's context like the rest of
		// provisioning, so its run goes to rex rather than the shim.
		awaitProvision = func(ctx context.Context) error {
			if err := cfg.Provision.AwaitReady(ctx); err != nil {
				return err
			}
			return rex.AwaitFeature(ctx)
		}
	}
	var awaitProvisionRun func(context.Context) error
	if cfg.Provision != nil {
		awaitProvisionRun = func(ctx context.Context) error {
			return cfg.Provision.AwaitFeatures(ctx, nil)
		}
	}
	// A runtime with no database of its own (a test's) keeps the sentinel
	// history and the installed files' digests in memory.
	var sentinelHistory, installedFiles string
	if cfg.DatabasePath != "" {
		sentinelHistory = config.SentinelHistoryPath(cfg.DatabasePath)
		installedFiles = config.InstalledFilesPath(cfg.DatabasePath)
	}
	manager, err := terminal.NewService(terminal.ServiceConfig{
		SentinelHistoryPath:   sentinelHistory,
		InstalledFilesPath:    installedFiles,
		ManagedSkillsStateDir: filepath.Dir(cfg.DatabasePath),
		ManagedSkillsOwner:    cfg.Identity.ProjectID + "/" + cfg.Identity.SandboxID,
		Execs:                 execManager,
		Harness:               cfg.Harness,
		WorkingRoot:           cfg.WorkingRoot,
		RuntimeDir:            cfg.RuntimeDir,
		SecretEnv:             cfg.SecretEnv,
		SecretMetadata:        cfg.SecretMetadata,
		ExecDefaults:          cfg.ExecDefaults,
		Units:                 cfg.ExecUnitManager,
		Installer:             cfg.Installer,
		PrimaryState:          localStore,
		Prompt:                cfg.Prompt,
		Skills:                cfg.Skills,
		SkillsSources:         cfg.SkillsSources,
		AwaitSources:          awaitSources,
		AwaitProvision:        awaitProvision,
		AwaitProvisionRun:     awaitProvisionRun,
	})
	if err != nil {
		return agentRuntime{}, err
	}
	var liveRuntimeConfig chan struct{}
	if cfg.RuntimeConfig != nil && cfg.AwaitsRuntimeConfig {
		liveRuntimeConfig = make(chan struct{})
	}
	if cfg.RuntimeConfig != nil {
		manager.SetBootSkillsLoader(func(ctx context.Context) error {
			if liveRuntimeConfig != nil {
				select {
				case <-liveRuntimeConfig:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			doc, applied := cfg.RuntimeConfig.Applied()
			if !applied || doc.ManagedSkills == nil {
				return nil
			}
			return manager.SetManagedSkills(ctx, *doc.ManagedSkills)
		})
		if doc, ok := cfg.RuntimeConfig.Applied(); ok && doc.ManagedSkills != nil {
			if err := manager.SetManagedSkills(context.Background(), *doc.ManagedSkills); err != nil {
				slog.Default().Warn("restore managed skills", "error", err)
			}
		}
	}
	manager.SetHookSocketPath(harnesshooks.SocketPath(cfg.RuntimeDir))
	terminals = manager
	if rex != nil {
		rex.Bind(execManager)
		execManager.SetRestorer(manager)
	}
	// Services are declared in the primary source's working tree, which is the
	// directory an exec that names no workdir starts in. Asking the exec
	// manager rather than reading the config keeps the two from disagreeing
	// about where that is (ADR 0070 §1).
	if err := ensureDesktopToken(execManager, cfg.DesktopTokenPath); err != nil {
		// The desktop then refuses every request and its service reports no
		// token; nothing else in the sandbox depends on it.
		slog.Default().Warn("make the desktop access token", "path", cfg.DesktopTokenPath, "error", err)
	}
	serviceManager, err := newServiceManager(execManager, cfg.Provision, cfg.DesktopTokenPath)
	if err != nil {
		// A sandbox whose default workdir does not resolve is broken for every
		// exec, not just for services, and it has to come up far enough to be
		// diagnosed. The service routes then answer "not available here"
		// rather than reporting an empty listing, which would read as "this
		// repository declares no services".
		slog.Default().Warn("sandbox agent services disabled", "error", err)
		serviceManager = nil
	}
	// Tools are declared beside services, in the same working tree, so they
	// are rooted at the same source root (ADR 0125 §7).
	var declaredTools toolDirs
	if root, err := execManager.SourceRoot(); err == nil {
		declaredTools = toolDirs{image: sandboxtools.ImageDir, source: filepath.Join(root, sandboxtools.SourceDirName)}
	} else {
		slog.Default().Warn("sandbox agent tools disabled", "error", err)
	}
	portsWatch, err := newPortsWatcher(cfg, execManager, serviceManager)
	if err != nil {
		// Telemetry must not be what keeps a sandbox from booting. A sandbox
		// whose run identity does not resolve is broken for execs too, and it
		// has to come up far enough to be diagnosed — so this reports no ports
		// rather than substituting a guess for the uid or failing startup.
		slog.Default().Warn("sandbox agent listening port watcher disabled", "error", err)
		portsWatch = nil
	}
	// The idle stop reads every exec's shim-reported activity — screen
	// changes, attachers, last access — fresh on each evaluation (ADR 0108,
	// ADR 0124).
	//
	// Its timeout is the pool's, from the runtime-config document the sandbox
	// holds, and a later delivery changes it in place (ADR 26-10-08-127 §5).
	//
	// Wakes live in the run user's home, beside meta.json, because they have
	// to outlive the stop they ask to come back from (ADR 26-10-16-337 §2). A
	// sandbox whose run user does not resolve reads none and still stops.
	appliedAgent := appliedRuntimeAgent(cfg.RuntimeConfig)
	idleStopConfig := cfg.Autostop
	idleStopConfig.Execs = execManager.List
	idleStopConfig.PrimaryStatus = manager.PrimaryProgramStatus
	idleStopConfig.Primary = manager.CurrentPrimary
	// The credentials relay records the waits it carries, and the idle stop
	// reads them (ADR 26-12-02-054 §1).
	approvalWaits := &approvalwait.Tracker{}
	idleStopConfig.Waits = approvalWaits
	idleStopConfig.IdleTimeout = appliedAgent.IdleTimeoutDuration()
	if home, owner, err := runUserHome(execManager); err != nil {
		slog.Default().Warn("sandbox agent wakes disabled", "error", err)
	} else if idleStopConfig.WakeDir == "" {
		idleStopConfig.WakeDir = filepath.Join(home, ".discobox", "wake")
		if owner.UID != nil && owner.GID != nil {
			idleStopConfig.WakeOwner = &autostop.Owner{UID: int(*owner.UID), GID: int(*owner.GID)}
		}
	}
	idleStop := autostop.New(idleStopConfig)
	idleStop.SetControlPlanePower(appliedAgent.ControlPlanePower)
	metaFile, err := newMetaFile(execManager)
	if err != nil {
		// Like the port watcher: meta is not worth failing a boot over, and a
		// sandbox whose run identity does not resolve has to come up far enough
		// to be diagnosed. Its status then says why it reports no meta.
		slog.Default().Warn("sandbox agent meta disabled", "error", err)
		metaFile = nil
	} else if err := metaFile.Seed(sandboxmeta.Meta{Name: cfg.MetaName, Description: cfg.Description, Tags: cfg.Tags}); err != nil {
		slog.Default().Warn("seed sandbox meta", "path", metaFile.Path(), "error", err)
	}
	// git runs with the sandbox's own environment, so a clone takes the route
	// off the box a user's fetch does, and as whoever owns each checkout; the
	// default user is who that normally is.
	sourceConverger := sourceconverge.New(sourceconverge.Config{
		ResetStatePath:   filepath.Join(filepath.Dir(cfg.DatabasePath), "source-resets.json"),
		ResetOwner:       cfg.Identity.ProjectID + "/" + cfg.Identity.SandboxID,
		Manifest:         cfg.Sources,
		Env:              cfg.Env,
		User:             execManager.DefaultUser(),
		Home:             sourcesHome,
		CredentialHelper: gitCredentialHelper(cfg.RuntimeDir),
	})
	fileService, err := files.New()
	if err != nil {
		slog.Default().Warn("sandbox agent files API disabled", "error", err)
		fileService = nil
	}
	oomKills := oomwatch.New(oomwatch.Config{Logger: slog.Default(), WorkloadCap: cfg.WorkloadCap})
	handler := &handler{
		identity:          cfg.Identity,
		terminals:         manager,
		execs:             execManager,
		services:          serviceManager,
		tools:             declaredTools,
		store:             localStore,
		resourceSampler:   resources.NewSampler(),
		resourceInterval:  cfg.Resources.SampleInterval,
		resourceRetention: cfg.Resources.RetentionCount,
		sources:           cfg.Sources,
		execUser:          execManager.DefaultUser(),
		ports:             portsWatch,
		oomKills:          oomKills,
		autostop:          idleStop,
		meta:              metaFile,
		runtimeConfig:     cfg.RuntimeConfig,
		liveRuntimeConfig: liveRuntimeConfig,
		rawSecrets:        cfg.RawSecrets,
		sourceConverger:   sourceConverger,
		provision:         cfg.Provision,
		provisionLogs:     cmp.Or(cfg.ProvisionLogs, provision.LogDir),
		files:             fileService,
		clearCaches:       cfg.ClearCaches,
		reprovision:       cfg.Reprovision,
	}
	generated, err := sandboxapi.NewServer(handler)
	if err != nil {
		return agentRuntime{}, err
	}

	router := chi.NewRouter()
	health := agentlayer.Health{OK: true, Layer: runningLayer(), ManagedSkills: cfg.RuntimeConfig != nil, SignIns: true}
	router.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, health)
	})
	router.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ready": true, "schedulable": true})
	})
	router.HandleFunc("/metadata", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"projectId": cfg.Identity.ProjectID,
			"sandboxId": cfg.Identity.SandboxID,
			"poolId":    cfg.Identity.PoolID,
		})
	})
	router.Group(func(protected chi.Router) {
		protected.Use(authenticator.Middleware)
		protected.Get("/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/attach", func(w http.ResponseWriter, r *http.Request) {
			handler.attachExecHTTP(w, r, chi.URLParam(r, "execId"))
		})
		// POST to the same path is the one-shot form: the body is the exec's
		// stdin and the response is its output, for callers that want plain
		// request/response instead of a duplex stream. GET remains the websocket
		// attach.
		protected.Post("/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/attach", func(w http.ResponseWriter, r *http.Request) {
			handler.oneShotExecHTTP(w, r, chi.URLParam(r, "execId"))
		})
		protected.Post("/api/projects/{projectId}/sandboxes/{sandboxId}/execs/{execId}/start", func(w http.ResponseWriter, r *http.Request) {
			handler.startExecHTTP(w, r, chi.URLParam(r, "execId"))
		})
		// The box's Rex route (ADR 26-12-08-817 §9), gated as attach is. A
		// box with no rex answers it as one whose rex is not up.
		protected.Get("/api/projects/{projectId}/sandboxes/{sandboxId}"+rexrelay.ControlPath, serveRex(rex, func(rex *rexexec.Runtime, w http.ResponseWriter, r *http.Request) {
			rex.ServeControl(w, r, requestCaller(r.Context()))
		}))
		protected.Get("/api/projects/{projectId}/sandboxes/{sandboxId}"+rexrelay.DataPath, serveRex(rex, (*rexexec.Runtime).ServeData))
		protected.Get("/api/projects/{projectId}/sandboxes/{sandboxId}/tcp/attach", handler.attachTCPTunnelHTTP)
		protected.Get("/api/projects/{projectId}/sandboxes/{sandboxId}/unix/attach", handler.attachUnixTunnelHTTP)
		protected.Get("/api/projects/{projectId}/sandboxes/{sandboxId}/udp/attach", handler.attachUDPTunnelHTTP)
		protected.Handle("/api/projects/{projectId}/sandboxes/{sandboxId}/git-repositories/*", http.HandlerFunc(handler.serveGitRepositoryHTTP))
		// The provisioning log is a stream whose lines are worth sending as
		// they come, which the generated encoder's copy never flushes.
		protected.With(flushEachWrite).Get("/api/projects/{projectId}/sandboxes/{sandboxId}/provision/logs", generated.ServeHTTP)
		// So is the watch, whose events are worth nothing late.
		protected.With(flushEachWrite).Get("/api/projects/{projectId}/sandboxes/{sandboxId}/watch", generated.ServeHTTP)
		protected.Mount("/", generated)
	})
	return agentRuntime{
		router:        router,
		terminals:     manager,
		execs:         execManager,
		services:      serviceManager,
		store:         localStore,
		portsWatch:    portsWatch,
		oomKills:      oomKills,
		autostop:      idleStop,
		approvalWaits: approvalWaits,
		listenAddr:    cfg.ListenAddress,
		awaitSources:  awaitSources,

		sourceConverger: sourceConverger,
		rex:             rex,
	}, nil
}

// gitCredentialHelper is the credential helper each source's origin is
// configured with: this binary's git-credential mode, against the socket the
// converger answers on. Without a path to this binary there is no helper to
// name, and origins are configured without one.
func gitCredentialHelper(runtimeDir string) string {
	executable, err := os.Executable()
	if err != nil {
		slog.Default().Warn("no git credential helper for source origins", "error", err)
		return ""
	}
	return sourceconverge.HelperCommand(executable, sourceconverge.SocketPath(runtimeDir))
}

// runningLayer is the digest of the agent layer this agent runs from, or
// nothing for an agent that runs from none: the layer its own executable is
// in, which a box's maker reads on /healthz to learn whether a layer it
// placed is the one running (agentlayer.Health).
func runningLayer() string {
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	// Linux names the file the process runs, its links resolved, already;
	// elsewhere it may be the path it was started by.
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	layer, _ := agentlayer.RunningLayer(executable)
	return layer
}

// newServiceManager resolves where this sandbox's service declarations live
// and wires the service layer to the exec primitive that runs them, and to
// the features provisioning turned off.
func newServiceManager(execManager *execs.Manager, tracker *provision.Tracker, desktopTokenPath string) (*services.Manager, error) {
	root, err := execManager.SourceRoot()
	if err != nil {
		return nil, err
	}
	cfg := services.ManagerConfig{Execs: execManager, Root: root}
	if desktopTokenPath != "" {
		cfg.AccessTokens = map[string]string{sandboxservices.DesktopID: desktopTokenPath}
	}
	if tracker != nil {
		cfg.FeatureOff = func(feature string) bool { return tracker.Status().Off(feature) }
		cfg.AwaitFeatures = tracker.AwaitFeatures
	}
	return services.NewManager(cfg)
}

// newPortsWatcher wires the listening-port watcher to the identity the sandbox
// actually runs processes as, and to the declarations that name ports it cannot
// discover. That identity is asked of the exec manager rather than rebuilt from
// the manifest (see REVIEW.md), and a manifest that names nobody means an exec
// inherits this process's own identity (ADR 0025 §5), so that is the uid whose
// sockets count.
//
// Discobox's own listeners are excluded by port (agentListenPorts): the agent,
// the credentials endpoint, and the forwarders the pool stages. The uid filter
// already excludes them in the normal case, where they run as root and the
// sandbox user does not, but a sandbox whose run user *is* root would otherwise
// report them as its own services — and probe the forwarders, sending the probe
// out of the sandbox.
//
// The declared set is read through the service manager on every tick, so a
// declaration added while the sandbox is up is honored without a restart
// (ADR 0076). A sandbox whose services are unavailable — the workdir above did
// not resolve — declares nothing, which is the same answer as a repository with
// no declarations.
func newPortsWatcher(cfg Config, execManager *execs.Manager, serviceManager *services.Manager) (*ports.Watcher, error) {
	user, err := execManager.ResolveUser(execs.CreateRequest{})
	if err != nil {
		return nil, err
	}
	uid := int64(os.Getuid())
	if user != nil && user.UID != nil {
		uid = *user.UID
	}
	watcher := ports.Config{
		UID:             uid,
		ExcludeTCPPorts: append(agentListenPorts(cfg.ListenAddress), desktop.InternalTCPPorts...),
	}
	// One seam, two directories behind it: the image's declarations and the
	// repository's, which services.Discover already merges. A declaration that
	// states a protocol keeps its port out of the probe queue entirely, which
	// is what stops a classification probe from socket-activating the desktop
	// (ADR 26-09-05-409, image-declared services).
	if serviceManager != nil {
		watcher.Declared = serviceManager.Declarations
	}
	return ports.New(watcher), nil
}

// ensureDesktopToken makes the desktop's access token, owned by the user the
// sandbox runs processes as, which is who the viewer runs as. It is made here,
// at the agent's start, rather than by boot, because the agent starts on every
// boot of every kind of box, and the token lives under /run: a machine's later
// boots wire only its mounts (boot.wireMachineBoot). A token already there is
// kept, so an agent restarted in place does not lock out an open viewer.
func ensureDesktopToken(execManager *execs.Manager, path string) error {
	if path == "" || runtime.GOOS != "linux" {
		return nil
	}
	user, err := execManager.ResolveUser(execs.CreateRequest{})
	if err != nil {
		return err
	}
	uid, gid := os.Getuid(), os.Getgid()
	if user != nil && user.UID != nil {
		uid = int(*user.UID)
	}
	if user != nil && user.GID != nil {
		gid = int(*user.GID)
	}
	return desktop.EnsureToken(path, uid, gid)
}

// newMetaFile is the sandbox's meta file, in the home of the identity the
// sandbox runs processes as and owned by it, so the agent working in the
// sandbox can edit what an API write leaves there (ADR 0136). That identity is
// asked of the exec manager, as the port watcher asks it (see REVIEW.md). A
// manifest that names nobody means an exec inherits this process's identity
// (ADR 0025 §5), so the home is this process's own and nothing is chowned.
func newMetaFile(execManager *execs.Manager) (*meta.File, error) {
	home, owner, err := runUserHome(execManager)
	if err != nil {
		return nil, err
	}
	return meta.New(home, owner), nil
}

// runUserHome is the run user's home and who owns what the agent writes in
// it: this process's own home, owned by nobody in particular, when the
// sandbox runs as whoever started the agent.
func runUserHome(execManager *execs.Manager) (string, meta.Owner, error) {
	user, err := execManager.ResolveUser(execs.CreateRequest{})
	if err != nil {
		return "", meta.Owner{}, err
	}
	if user == nil {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", meta.Owner{}, err
		}
		return home, meta.Owner{}, nil
	}
	home := strings.TrimSpace(user.HomeDirectory)
	if home == "" {
		return "", meta.Owner{}, errors.New("the sandbox user has no home directory")
	}
	return home, meta.Owner{UID: user.UID, GID: user.GID}, nil
}

// agentListenPorts are the TCP ports Discobox's own plumbing listens on inside
// the sandbox, which are never a discobox's ports: the agent itself, the
// credentials endpoint, and the forwarders (egress, BuildKit, the DNS stub).
// The uid filter does not keep them out when the sandbox user is root. They
// must not be probed either: a forwarder carries what it is sent out of the
// sandbox, so a classification probe of one is traffic nobody meant.
//
// The forwarders' addresses are the sandbox's own (ADR 26-10-08-127 §4), so
// they are excluded whether or not the pool has delivered the material that
// starts them yet.
func agentListenPorts(listenAddress string) []int {
	var out []int
	for _, address := range []string{
		listenAddress,
		credentials.ListenAddress,
		sandboxconfig.SandboxEgressListenAddress,
		sandboxconfig.SandboxBuildKitListenAddress,
		sandboxconfig.SandboxDNSListenAddress,
	} {
		out = append(out, listenPorts(address)...)
	}
	return out
}

// appliedRuntimeAgent is the agent section of the runtime-config document the
// sandbox holds — its idle timeout, and whether the control plane holds its
// power — and the zero section, the idle stop's defaults, when it holds none.
func appliedRuntimeAgent(runtimeConfig *intake.Intake) sandboxconfig.RuntimeAgent {
	if runtimeConfig == nil {
		return sandboxconfig.RuntimeAgent{}
	}
	applied, ok := runtimeConfig.Applied()
	if !ok {
		return sandboxconfig.RuntimeAgent{}
	}
	return applied.Agent
}

// listenPorts is the port a listen address binds, or nothing when the address
// does not name one a discobox's port could collide with.
func listenPorts(address string) []int {
	_, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 {
		return nil
	}
	return []int{port}
}

// execDefaultUser is the manifest layer: the sandbox's declared user, as the
// exec defaults carry it. Whether it names anybody is asked of sandboxuser.Named
// rather than re-tested here -- that predicate having been written per-site is
// what let an exec naming only a group fall through the gap between two copies
// of it (ADR 0033 §1).
func execDefaultUser(defaults config.ExecDefaults) *execs.User {
	user := &execs.User{
		Name:             defaults.Username,
		UID:              cloneInt64(defaults.UID),
		GID:              cloneInt64(defaults.GID),
		GroupName:        defaults.GroupName,
		HomeDirectory:    defaults.HomeDirectory,
		AdditionalGroups: append([]string(nil), defaults.AdditionalGroups...),
	}
	if !sandboxuser.Named(user) {
		return nil
	}
	return user
}

// rawSecretDeliveries and rawSecretPath are the exec manager's view of the
// raw secrets held: none without a holder.
func rawSecretDeliveries(holder *rawsecrets.Holder) func() map[string]string {
	if holder == nil {
		return nil
	}
	return holder.Deliveries
}

// awaitRawSecrets holds a process's start until the pool has answered for the
// raw secrets the applied document names (rawsecrets.Holder.AwaitFetched). It
// tells the holder that document first, so a start that the document's
// readiness let through before its delivery reached the holder still waits.
func awaitRawSecrets(holder *rawsecrets.Holder, runtimeConfig *intake.Intake) func(context.Context) error {
	if holder == nil {
		return nil
	}
	return func(ctx context.Context) error {
		if runtimeConfig != nil {
			if applied, ok := runtimeConfig.Applied(); ok {
				holder.SetApplied(applied.RawSecrets)
			}
		}
		return holder.AwaitFetched(ctx)
	}
}

func rawSecretPath(holder *rawsecrets.Holder) func(string) string {
	if holder == nil {
		return nil
	}
	return holder.Path
}

func cloneInt64(in *int64) *int64 {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func Serve(ctx context.Context, logger *slog.Logger, cfg Config) error {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.SecretEnv == nil {
		watcher := secretswatch.Watch(ctx, "", "", func(err error) {
			logger.Warn("sandbox agent secrets watch", "error", err)
		})
		cfg.SecretEnv = watcher.Env
		cfg.SecretMetadata = watcher.Metadata
	}
	if cfg.RawSecrets == nil {
		var owner rawsecrets.Owner
		if user := execDefaultUser(cfg.ExecDefaults); user != nil {
			owner = rawsecrets.Owner{UID: user.UID, GID: user.GID}
		}
		cfg.RawSecrets = rawsecrets.New(rawsecrets.Config{Owner: owner, Logger: logger})
	}
	// Before anything can start a process: values a previous run kept are not
	// trusted to still stand, and are asked for again (ADR 26-10-27-840 §3).
	if err := cfg.RawSecrets.Sweep(); err != nil {
		logger.Warn("remove the raw secrets a previous run kept", "error", err)
	}
	built, err := newRouterAndManager(cfg)
	if err != nil {
		return err
	}
	manager, execManager, localStore := built.terminals, built.execs, built.store
	// The wakes that fell due while the sandbox was down, and the notes left
	// for the next start, are handed to the harness this boot launches, and
	// nowhere else (ADR 26-10-16-337 §7, ADR 26-11-17-583).
	// They are taken before the launch starts, so an attach that beats
	// boot to the primary carries them as well as boot would.
	if paths, err := built.autostop.TakeDueWakes(); err != nil {
		logger.Warn("hand due wakes to the primary terminal", "error", err)
	} else if len(paths) > 0 {
		logger.Info("sandbox woken", "wakes", paths)
		manager.HandWake(paths)
	}
	go func() {
		switch err := manager.EnsurePrimary(ctx, cfg.Prompt); {
		case err == nil, errors.Is(err, context.Canceled):
		default:
			logger.Error("launch primary terminal", "error", err)
		}
	}()
	// The repository's declared services come up alongside the primary
	// terminal (ADR 0070 §5). Like the primary launch this runs from a
	// goroutine started before the server serves, so a slow service script
	// cannot hold up the agent answering.
	if built.services != nil {
		go startDeclaredServices(ctx, logger, built.awaitSources, built.services.EnsureStarted)
		if cfg.Provision != nil {
			go startReprovisionedServices(ctx, logger, cfg.Provision, built.services)
		}
	}
	// The monitors an agent enabled resume with the box (ADR 26-10-31-073
	// §5), once the working tree a monitor runs in is there and the whole
	// provisioning run, async features included, is over. A Windows box runs
	// none: it cannot run a monitor's script (monitors.Supported).
	if monitors.Supported {
		if reconciler, err := newMonitorReconciler(execManager, logger); err != nil {
			logger.Warn("sandbox agent monitors disabled", "error", err)
		} else {
			go runMonitors(ctx, logger, built.awaitSources, cfg.Provision, reconciler)
		}
	}
	// Exec state converges on notifications rather than a poll (ADR 0115): the
	// shim's own runtime write for an ordinary exit, and systemd's unit signals
	// for an end it could not write.
	go execs.NewWatcher(execs.WatcherConfig{Manager: execManager, Logger: logger}).Run(ctx)
	go execManager.RunPruner(ctx, logger, keepExec)
	if built.rex != nil {
		go built.rex.Run(ctx)
	}
	// A harness that reads its credential from a file can clear that file on an
	// upstream 401 it did nothing to cause, and cannot put it back: the refresh
	// token it holds is a placeholder. This restores the sentinel so the next
	// launch is signed in. See terminal/secretfiles.go.
	go manager.WatchSecretFiles(ctx, logger)
	// The listening-port watcher is the one status component with a standing
	// loop behind it, because classifying a port means connecting to whatever
	// is behind it (ADR 0046).
	go built.portsWatch.Run(ctx)
	go built.oomKills.Run(ctx)
	// The sandbox powers itself off once nothing has happened in it for the
	// idle timeout, and the pool agent's auto-start brings it back (ADR 0108).
	go built.autostop.Run(ctx)
	go func() {
		if err := harnesshooks.Serve(ctx, harnesshooks.SocketPath(cfg.RuntimeDir), localStore); err != nil && !errors.Is(err, context.Canceled) {
			logger.Debug("sandbox agent hook collector stopped", "error", err)
		}
	}()
	go serveCredentials(ctx, logger, cfg.CredentialsBridgePath, credentials.Box{SecretEnv: cfg.SecretEnv, Raw: cfg.RawSecrets}, built.approvalWaits)
	// The sources converge on the document the intake holds: the one it
	// restored at start, here, and each one delivered after, from the
	// handler (ADR 0126 §4).
	go func() {
		if err := built.sourceConverger.ServeCredentials(ctx, sourceconverge.SocketPath(cfg.RuntimeDir)); err != nil && !errors.Is(err, context.Canceled) {
			logger.Warn("sandbox agent git credential socket stopped", "error", err)
		}
	}()
	go built.sourceConverger.Run(ctx)
	if cfg.RuntimeConfig != nil {
		if applied, ok := cfg.RuntimeConfig.Applied(); ok {
			built.sourceConverger.Converge(applied)
			cfg.RawSecrets.SetApplied(applied.RawSecrets)
		}
	}
	httpServer := &http.Server{
		Addr:              built.listenAddr,
		Handler:           built.router,
		ReadHeaderTimeout: 10 * time.Second,
		// No ReadTimeout/WriteTimeout: those set absolute per-request conn
		// deadlines that survive the websocket hijack in exec attach
		// (coder/websocket Accept keeps them) and cut long-lived attaches off
		// mid-flight. Liveness comes from ReadHeaderTimeout, IdleTimeout, and
		// websocket keepalive pings on attach tunnels.
		IdleTimeout: 120 * time.Second,
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", httpServer.Addr)
	if err != nil {
		return err
	}
	// As its pool reaches it: TLS alone or plain HTTP alone (ADR 26-10-29-481
	// §3).
	if cfg.TLS != nil {
		listener = tls.NewListener(listener, agenttls.Config(cfg.TLS))
	}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("sandbox agent serving", "addr", httpServer.Addr, "tls", cfg.TLS != nil)
		errCh <- httpServer.Serve(listener)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		return ctx.Err()
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// serveCredentials runs the in-sandbox agent credentials endpoint (ADR 0031).
//
// The endpoint relays with the sandbox's proxy identity, which arrives in the
// pool's runtime-config document once the agent is up (ADR 26-10-08-127 §1),
// so it waits for the bridge config that names it rather than looking once at
// start. A sandbox no pool delivers proxy material to waits for as long as it
// runs, which is the same as the endpoint never coming up: the CLI reports a
// refused connection, which says more than an endpoint answering "denied" to
// everything.
//
// The raw secrets are asked for over the same relay (ADR 26-10-27-840 §3),
// from when it is up until ctx ends; the relay's endpoint does not serve them.
// The waits for an answer it relays are recorded in waits, for the idle stop.
func serveCredentials(ctx context.Context, logger *slog.Logger, bridgePath string, box credentials.Box, waits *approvalwait.Tracker) {
	if bridgePath == "" {
		bridgePath = credentials.DefaultBridgeConfigPath
	}
	if err := sourcesready.Wait(ctx, bridgePath, logger); err != nil {
		return
	}
	relay, err := credentials.New(bridgePath, box, waits)
	if err != nil {
		logger.Info("sandbox credentials endpoint not started", "reason", err)
		return
	}
	if box.Raw != nil {
		go box.Raw.Run(ctx, relay.RawSecrets)
	}
	if err := credentials.Serve(ctx, logger, relay, ""); err != nil && !errors.Is(err, context.Canceled) {
		logger.Warn("sandbox credentials endpoint stopped", "error", err)
	}
}

// startDeclaredServices waits for the sandbox's sources and then starts what
// the repository declares.
//
// The wait is the point. Services are declared *inside* the working tree, so a
// push-delivered sandbox — whose tree is materialized after its container is
// already running (ADR 0001) — has nothing to discover at the moment the agent
// boots. Discovery is a one-shot at boot and an absent directory is not an
// error, since most repositories declare none, so starting before delivery did
// not fail: it found nothing, said nothing, and never looked again. The same
// gate the primary terminal's first launch clears is what this clears.
func startDeclaredServices(ctx context.Context, logger *slog.Logger, await func(context.Context) error, start func(context.Context, *slog.Logger) error) {
	if await != nil {
		switch err := await(ctx); {
		case err == nil:
		case errors.Is(err, context.Canceled):
			return
		default:
			logger.Error("wait for the sandbox to be ready before starting its services", "error", err)
			return
		}
	}
	switch err := start(ctx, logger); {
	case err == nil, errors.Is(err, context.Canceled):
	default:
		logger.Error("start sandbox services", "error", err)
	}
}

// startReprovisionedServices starts, after each reprovision's run, the
// declared services a failed feature kept down at boot, or that the run
// installed (ADR 26-11-11-560; sandbox-agent/REVIEW.md, discovering
// provisioned image services).
func startReprovisionedServices(ctx context.Context, logger *slog.Logger, tracker *provision.Tracker, manager *services.Manager) {
	// The next run's signal is taken before the services are started for
	// this one, so a run that ends meanwhile is not missed.
	next := tracker.Reprovisioned()
	for {
		select {
		case <-ctx.Done():
			return
		case <-next:
		}
		next = tracker.Reprovisioned()
		if err := manager.StartReprovisioned(ctx, logger); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("start sandbox services after reprovisioning", "error", err)
		}
	}
}

// keepExec reports whether an ended exec is kept whatever its age, because
// something can still run it again under its id: a harness terminal, the
// primary among them, is resumed in place, and a service's or a monitor's exec
// is found by its name and relaunched. A service or an enabled monitor has one
// exec. An ended terminal stays until someone closes it, which deletes it.
func keepExec(e execs.Exec) bool {
	return terminal.HarnessID(e) != "" || terminal.IsPrimary(e) ||
		e.Metadata[services.MetadataServiceID] != "" ||
		e.Metadata[monitors.MetadataMonitorName] != ""
}

// newMonitorReconciler wires the monitors' reconciler to the run user's home,
// where instances and their events live, and to the agent at the path that
// outlives an upgrade, which is what an instance's exec runs: an exec record
// outlives the box's stop, and the layer os.Executable names may not.
func newMonitorReconciler(execManager *execs.Manager, logger *slog.Logger) (*monitors.Reconciler, error) {
	home, owner, err := runUserHome(execManager)
	if err != nil {
		return nil, err
	}
	executable, err := stableAgentPath()
	if err != nil {
		return nil, err
	}
	return &monitors.Reconciler{
		Execs:      execManager,
		Dirs:       monitors.HomeDirs(home),
		Owner:      monitors.Owner{UID: owner.UID, GID: owner.GID},
		Executable: executable,
		Home:       home,
		Logger:     logger,
	}, nil
}

// stableAgentPath is this agent at a path that outlives an upgrade, for a
// command an exec records and runs again: agentlayer.AgentPath where the box
// runs its agent from the bundle store, whose old layers are swept; elsewhere
// — a sandbox whose agent is not placed as layers, a macOS or Windows guest —
// there is no layer to sweep, and the executable's own path is the stable one.
func stableAgentPath() (string, error) {
	if _, err := os.Stat(agentlayer.AgentPath); err == nil {
		return agentlayer.AgentPath, nil
	}
	return os.Executable()
}

// runMonitors starts the reconciler once the sources are in place and the
// whole provisioning run is over, async features included, as a service waits
// by default: the image's monitors and the gh and jq they run on come from an
// async feature. A provisioning failure is logged and does not hold monitors
// back: one that needs the failed feature fails on its own, where the agent
// sees it.
func runMonitors(ctx context.Context, logger *slog.Logger, awaitSources func(context.Context) error, tracker *provision.Tracker, reconciler *monitors.Reconciler) {
	if awaitSources != nil {
		switch err := awaitSources(ctx); {
		case err == nil:
		case errors.Is(err, context.Canceled):
			return
		default:
			logger.Error("wait for the sandbox to be ready before starting its monitors", "error", err)
			return
		}
	}
	if tracker != nil {
		if err := tracker.AwaitFeatures(ctx, nil); err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Warn("monitors start with provisioning failed", "error", err)
		}
	}
	reconciler.Run(ctx)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	var body []byte
	if enc, ok := jxEncoder(value); ok {
		// ogen types must be encoded via jx: encoding/json mis-serializes their
		// optional fields (an unset OptString's MarshalJSON returns empty bytes,
		// which fails json.Marshal with "unexpected end of JSON input").
		var e jx.Encoder
		enc.Encode(&e)
		body = e.Bytes()
	} else {
		var err error
		body, err = json.Marshal(value)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// jxEncoder finds the generated encoder for value, including when value is a
// struct rather than a pointer to one.
//
// The generated Encode has a pointer receiver, so a value never satisfies the
// interface and would fall through to encoding/json — which is the thing that
// cannot encode an unset optional field. A caller that writes
// `writeJSON(w, status, sandboxapi.ErrorResponse{...})` is not making a
// mistake it could see, so the copy is taken here rather than asked for at
// every call site.
func jxEncoder(value any) (interface{ Encode(*jx.Encoder) }, bool) {
	if enc, ok := value.(interface{ Encode(*jx.Encoder) }); ok {
		return enc, true
	}
	held := reflect.ValueOf(value)
	if held.Kind() != reflect.Struct {
		return nil, false
	}
	addressable := reflect.New(held.Type())
	addressable.Elem().Set(held)
	enc, ok := addressable.Interface().(interface{ Encode(*jx.Encoder) })
	return enc, ok
}

type statusError struct {
	status  int
	message string
}

func (e statusError) Error() string { return e.message }

func (e statusError) StatusCode() int {
	if e.status == 0 {
		return http.StatusInternalServerError
	}
	return e.status
}

func errorStatus(status int, message string) *sandboxapi.ErrorResponseStatusCode {
	return &sandboxapi.ErrorResponseStatusCode{
		StatusCode: status,
		Response:   sandboxapi.ErrorResponse{Error: message},
	}
}
