// Package config loads discobox-server runtime configuration from the
// environment.
package config

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adrg/xdg"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/configfile"
	"github.com/discobox-ai/discobox/pkg/devimage"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/pprofserve"
	"github.com/discobox-ai/discobox/pkg/releasemanifest"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/x/gormdb"
)

const appName = "discobox"

// The OpenTelemetry specification's own variables. Three name an exporter and
// one counts milliseconds, so none binds to its field the way every other
// setting does; Load reads them by hand.
const (
	otelExporterEnv       = "OTEL_METRICS_EXPORTER"
	otelExportIntervalEnv = "OTEL_METRIC_EXPORT_INTERVAL"
	otelTracesExporterEnv = "OTEL_TRACES_EXPORTER"
	otelLogsExporterEnv   = "OTEL_LOGS_EXPORTER"
)

// Where the server's log records go, the values of logOutput.
const (
	LogOutputConsole = "console"
	LogOutputOTLP    = "otlp"
	LogOutputBoth    = "both"
)

// Config holds all configuration for discobox-server.
//
// The struct tags are the source of truth for the configuration file and its
// JSON Schema (ADR 0096 §2, configuration file): `yaml` is the key, `env` the variable that
// overrides it, `default` the literal default rendered into the schema, and
// `doc` the description an operator reads in their editor, and `example` a
// sample value in YAML, shown beside it ("-" for a setting that deliberately
// has none). A field tagged
// `yaml:"-"` is derived rather than configured, and appears in neither.
type Config struct {
	Pools        PoolSettings          `yaml:"pools" doc:"Pool outbound defaults and per-pool overrides."`
	PoolOutbound pooloutbound.Defaults `yaml:"-"`

	ReleaseManifest string                    `yaml:"releaseManifest" env:"DISCOBOX_RELEASE_MANIFEST" doc:"Path to a release manifest supplying the runtime image set, including built-in harnesses. Overrides individual image settings and disables development image synchronization." example:"/opt/discobox/release.json"`
	Release         *releasemanifest.Manifest `yaml:"-"`
	// Harnesses is what the built-in harnesses resolve against: the platform
	// bundle, and each built-in's bundle and image overrides.
	Harnesses harnessdefs.References `yaml:"-"`

	// ConfigFile is the configuration file Load looked for, and ConfigFileRead
	// whether it found one there. Derived: the path comes from the environment
	// alone (ADR 0096 §1), and an empty ConfigFile means ConfigFileVar was set
	// empty and nothing was looked for.
	ConfigFile     string `yaml:"-"`
	ConfigFileRead bool   `yaml:"-"`
	// Warnings are what Load read and accepted but an operator should change:
	// a retired key it still reads for one release (retiredKeys). The server
	// logs them at startup, beside the file it read.
	Warnings []string `yaml:"-"`

	// Server settings.
	Port   int      `yaml:"port" env:"PORT" default:"18080" doc:"TCP port for an http:// listen endpoint that does not name one."`
	Listen []string `yaml:"listen" env:"DISCOBOX_SERVER_LISTEN" doc:"Endpoints to listen on, from unix:// (npipe:// on Windows), http://<host>:<port> and iroh://. Bare unix://, npipe:// and iroh:// mean this machine's default socket, pipe and iroh identity; an iroh listener logs the discobox:// address clients use. Local IPC is added when none is named, so the CLI can always reach the server. The environment variable takes a comma-separated list." example:"[unix://, iroh://, http://127.0.0.1:18080]"`
	// PprofListen is where Go's pprof endpoints are served: a loopback
	// host:port on a listener of its own, which no API transport reaches.
	// Load turns pprofserve.Off into empty, and empty opens nothing. PprofTokenFile
	// is where the server writes the token every request to it must carry.
	PprofListen    string `yaml:"pprofListen" env:"DISCOBOX_PPROF_LISTEN" doc:"Loopback host:port to serve Go's pprof profiling endpoints on, under /debug/pprof/: CPU, heap, goroutine and execution trace. They get a listener of their own, which no API transport (local IPC, HTTP, iroh, a pool's connection) reaches. The host must be a loopback address or localhost; a wildcard or any other address is refused. Every request must send the token in pprofTokenFile as its basic-auth password, because loopback alone is reachable from a Docker Desktop pool's sandbox, and a profile shows the server's command line and every goroutine's stack, and a long one stalls it. Empty or off opens none, which is the default." example:"127.0.0.1:18060"`
	PprofTokenFile string `yaml:"pprofTokenFile" env:"DISCOBOX_PPROF_TOKEN_FILE" doc:"Where the server writes the token its pprofListen endpoints require, new on each start, readable only by the server's user, and removed when it stops. Defaults to <stateDir>/pprof.token." example:"/var/lib/discobox/state/pprof.token"`
	// InstallDefaultProvider is whether the server installs this host's
	// default sandbox provider and a default pool on it, once, on its first
	// start, and checks at every start that the host can run that provider. A
	// server that drives only remote providers turns it off: no provider, no
	// pool and no installed marker are written, so turning it back on later
	// installs them then. It removes nothing already installed, and skipping
	// the check is unconditional: a platform pool the server keeps is not
	// checked at startup.
	InstallDefaultProvider bool `yaml:"installDefaultProvider" env:"DISCOBOX_INSTALL_DEFAULT_PROVIDER" default:"true" doc:"Install this host's default sandbox provider, and a default pool on it, the first time the server starts, and check at every start that this host can run that provider (on Windows, that WSL Containers is installed). Turn it off for a server that drives only remote providers, such as a control plane in a container: it then installs neither, skips the check, and leaves any provider and pool it already has as they are. Turning it back on later installs them on the next start, if they were never installed; that pool becomes the default pool only if there is none, and is named Default, or Default 2 and so on if that name is taken."`
	// DefaultPoolProfiling makes the default pool, when the server first seeds
	// it, with profiling on (ADR 26-11-24-418 §3): the dev loop sets it, so
	// its pool can be profiled with no step of its own. It changes nothing
	// once the pool exists.
	DefaultPoolProfiling bool `yaml:"defaultPoolProfiling" env:"DISCOBOX_DEFAULT_POOL_PROFILING" doc:"Make the default pool, when the server first creates it, with profiling on: its agent, proxy and BuildKit mediator each serve Go's pprof profiles on the pool's own loopback, which discobox admin pool pprof fetches. It changes nothing once the pool exists, or while installDefaultProvider is off and no default pool is created; turn a pool's profiling on or off with discobox admin pool update --profiling."`
	// Name is what this server calls itself, and what a client offers as the
	// name to register it under (ADR 0116 §2). It identifies nothing: two
	// servers may share one, and nothing but a client's default choice reads it.
	Name string `yaml:"name" env:"DISCOBOX_SERVER_NAME" doc:"What this server calls itself: the name a client registering it is offered. Defaults to this machine's hostname." example:"build-server"`

	// XDG-backed application directories. Their defaults are derived from the
	// platform's base directories rather than being literals, so they are
	// described here and computed in Load.
	DataDir   string `yaml:"dataDir" env:"DISCOBOX_DATA_DIR" doc:"Durable server state: the default SQLite database, authorized_keys and authorized_ids. Defaults to <XDG data home>/discobox." example:"/var/lib/discobox"`
	ConfigDir string `yaml:"configDir" env:"DISCOBOX_CONFIG_DIR" doc:"Operator-edited configuration. Defaults to <XDG config home>/discobox. It cannot relocate the configuration file itself, which is found from the environment." example:"/etc/discobox"`
	CacheDir  string `yaml:"cacheDir" env:"DISCOBOX_CACHE_DIR" doc:"Reproducible data that may be deleted. Defaults to <XDG cache home>/discobox." example:"/var/cache/discobox"`
	StateDir  string `yaml:"stateDir" env:"DISCOBOX_STATE_DIR" doc:"State that should survive a restart but is not precious. Defaults to <XDG state home>/discobox." example:"/var/lib/discobox/state"`

	// Database settings.
	DatabaseDSN     string        `yaml:"databaseDsn" env:"DATABASE_DSN" doc:"Database DSN: postgres:// or postgresql:// for PostgreSQL, sqlite3:///<path> for SQLite. Defaults to a SQLite file under dataDir. To move a SQLite server's data into PostgreSQL, stop the server and run discobox admin server migrate-database --to <DSN>, which prints this setting and leaves the SQLite file as the way back." example:"postgres://discobox:password@db.internal:5432/discobox?sslmode=require"`
	DatabaseReadDSN string        `yaml:"databaseReadDsn" env:"DATABASE_READ_DSN" doc:"Optional separate DSN for reads, for a deployment with a read replica. Same forms as databaseDsn." example:"postgres://discobox:password@db-replica.internal:5432/discobox?sslmode=require"`
	DatabaseDriver  gormdb.Driver `yaml:"databaseDriver" env:"DATABASE_DRIVER" enum:"sqlite,postgres" doc:"Database driver. Detected from databaseDsn when unset." example:"postgres"`

	// Secret encryption settings (ADR 26-11-02-902).
	Encryption EncryptionSettings `yaml:"encryption" doc:"How stored secrets are sealed: each project's with its own data key, wrapped by the configured provider."`
	// EncryptionKey is retired into Encryption.Local.Key, where Load moves it.
	EncryptionKey string `yaml:"encryptionKey" env:"DISCOBOX_ENCRYPTION_KEY" doc:"Retired: use encryption.local.key with encryption.provider: local. Read for now as if it were those, with a warning. Setting both is an error." example:"-"`

	// AuthRequired leaves the default user out of authentication (ADR
	// 26-10-07-005).
	AuthRequired bool `yaml:"authRequired" env:"DISCOBOX_AUTH_REQUIRED" doc:"Never serve the default user, who holds every scope, on any listener. Every request must then authenticate: an enrolled iroh peer, an OIDC workload or person bearer, or a pool agent's or sandbox's own credential. CLI requests over local IPC or HTTP require a bearer or other accepted credential. SSH is reachable only over iroh. Health, the API spec, and docs still answer. An enrolled iroh peer authenticates as the operator's own client, so the CLI still reaches the server over iroh. Requires a trusted workload issuer or an iroh endpoint in listen. A workload bearer reaches its fixed project role, and a person reaches the projects they hold a role in. A people issuer requires this setting and an iroh endpoint."`
	// RetiredDiscobotPublicKey is server.yaml's discobotPublicKey, which named
	// the key Discobot's assertions were checked against. Nothing accepts an
	// assertion any more (ADR 26-12-29-690 §3), so it is read only to warn
	// (retiredKeys), and means nothing.
	RetiredDiscobotPublicKey string `yaml:"discobotPublicKey" doc:"Retired, and ignored: Discobot sign-in was removed, and people sign in through an identity provider. It does not count toward authRequired. Read with a warning, and refused from the next release." example:"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="`

	// Reconcile engine settings.
	DispatcherPollInterval              time.Duration `yaml:"dispatcherPollInterval" env:"DISPATCHER_POLL_INTERVAL" default:"1s" doc:"How often the job dispatcher polls for work."`
	SandboxReconcileJobConcurrency      int           `yaml:"sandboxReconcileJobConcurrency" env:"SANDBOX_RECONCILE_JOB_CONCURRENCY" default:"32" doc:"How many sandbox reconcile jobs (a create, start, stop, delete or repair) run at once. One pool's jobs take at most half of them."`
	SandboxPowerReconcileJobConcurrency int           `yaml:"sandboxPowerReconcileJobConcurrency" env:"SANDBOX_POWER_RECONCILE_JOB_CONCURRENCY" default:"32" doc:"How many sandbox power jobs (an idle power-down or a scheduled wake) run at once."`

	// Sandbox settings.
	// PlatformBundle is the platform bundle every harness's manifest is
	// composed on and every box applies (ADR 26-10-16-423 §§2, 7): the one this
	// build pins, unless configured or a release manifest names its own.
	PlatformBundle string `yaml:"platformBundle" env:"DISCOBOX_PLATFORM_BUNDLE" doc:"The platform bundle every harness's manifest is composed on and every discobox applies. Defaults to the one this build ships." example:"ghcr.io/discobox-ai/discobox-platform:v0.8.0"`
	// RetiredSandboxImage and RetiredSandboxImageDigest are server.yaml's
	// defaultSandboxImage and its digest, which named the runnable image a
	// sandbox with no harness ran. No harness is an image any more and no
	// sandbox runs one (ADR 26-10-16-423 §10), so they are read only to warn
	// (retiredKeys), and mean nothing.
	RetiredSandboxImage       string `yaml:"defaultSandboxImage" doc:"Retired, and ignored: no discobox runs an image of its own any more. Read with a warning, and refused from the next release; remove it rather than moving it to platformBundle, which names a platform bundle and not an image." example:"ghcr.io/discobox-ai/discobox-sandbox-agent:v0.8.0"`
	RetiredSandboxImageDigest string `yaml:"defaultSandboxImageDigest" doc:"Retired, and ignored with defaultSandboxImage. Read with a warning, and refused from the next release." example:"sha256:4f2a9c1e7b3d8a6f0e5c2b9d7a1f3e8c6b4d2a0f9e7c5b3a1d8f6e4c2b0a9d7e"`

	// RetiredJudge* and RetiredJev* are server.yaml's judging keys. No judge
	// decides credential use any more (ADR 26-10-27-880), so they are read
	// only to warn (retiredKeys), and mean nothing.
	RetiredJudgeCommands    string `yaml:"judgeCommands" doc:"Retired, and ignored: no judge decides credential use any more. Read with a warning, and refused from the next release." example:"true"`
	RetiredJudgeCredentials string `yaml:"judgeCredentials" doc:"Retired, and ignored: no judge decides credential use any more. Read with a warning, and refused from the next release." example:"false"`
	RetiredJudgeBackend     string `yaml:"judgeBackend" doc:"Retired, and ignored: no judge decides credential use any more. Read with a warning, and refused from the next release." example:"harness"`
	RetiredJevAPIKey        string `yaml:"jevApiKey" doc:"Retired, and ignored: nothing asks Jev any more. Read with a warning, and refused from the next release. No example: it was a credential." example:"-"`
	RetiredJevModel         string `yaml:"jevModel" doc:"Retired, and ignored: nothing asks Jev any more. Read with a warning, and refused from the next release." example:"jev-1.13.0"`
	RetiredJevUnsure        string `yaml:"jevUnsure" doc:"Retired, and ignored: nothing asks Jev any more. Read with a warning, and refused from the next release." example:"harness"`

	// ArchiveRetention is how long an archived sandbox is kept before it is
	// purged, for projects that have not set their own retention. Zero means
	// nothing configured it and sandboxes.DefaultArchiveRetention applies; a
	// project's own setting always wins over both.
	ArchiveRetention time.Duration `yaml:"archiveRetention" env:"DISCOBOX_ARCHIVE_RETENTION" doc:"How long an archived sandbox is kept before purging, for projects with no retention of their own, as a Go duration. Defaults to 24h." example:"168h"`

	// ImageRetention is how long an unused Discobox image is kept on the host
	// daemon. Zero means nothing configured it, and that distinction is
	// load-bearing: the engine records a configured value in each pool
	// container's configuration, so materializing a default here would change
	// every pool's revision and recreate it for no reason. This field is where
	// that distinction lives now; imagereap keeps its own unexported copy for
	// the pool agent's side of the same wire.
	ImageRetention time.Duration `yaml:"imageRetention" env:"DISCOBOX_IMAGE_RETENTION" doc:"How long an unused Discobox image is kept on the host Docker daemon. The configured value is propagated into pool containers, so one setting governs both. A Go duration; defaults to 24h." example:"72h"`

	// ProviderEndpoints are the endpoints, private ones included, that a
	// provider's Privileged fields may name beyond public https hosts (ADR
	// 26-11-11-080 §3): a private boxd cluster, say. The server dials these
	// from its own network with the provider's key, so nothing else that is
	// not public is. It is also the allow list for the private addresses a
	// person's settings and discoboxes may reach (ADR 26-12-14-049 §§5, 6).
	ProviderEndpoints []string `yaml:"providerEndpoints" env:"DISCOBOX_PROVIDER_ENDPOINTS" doc:"Endpoints a provider may send its key to beyond public https hosts, private ones included: each a HOST (every port) or HOST:PORT. A provider's endpoint fields, such as boxd's addr and tokenUrl, otherwise name only a public host over TLS. It also lists the private addresses that what signed-in people set, and their discoboxes on this machine, may reach. A link-local address (169.254.0.0/16, fe80::/10), or the cloud metadata addresses fd00:ec2::254, fd20:ce::254 and 100.100.100.200, is never reached by a discobox, whether it is listed or not. The environment variable takes a comma-separated list." example:"[boxd.internal.example.com, 10.0.0.5:9443]"`

	// RetiredDockerPoolImage is server.yaml's dockerPoolImage, which named the
	// pool-agent image a Docker pool's container ran. A pool's container runs
	// the sandbox base image and is provisioned from the pool bundle (ADR
	// 26-10-24-953 §2), so it is read only to warn (retiredKeys), and means
	// nothing.
	RetiredDockerPoolImage string `yaml:"dockerPoolImage" doc:"Retired, and ignored: a pool's container runs the sandbox base image (dockerSandboxBaseImage), provisioned from the pool bundle (poolAgentBundle). Read with a warning, and refused from the next release." example:"ghcr.io/discobox-ai/discobox-pool-agent:v0.8.0"`

	// DockerSandboxBaseImage overrides the Docker driver's sandbox base image
	// (ADR 26-10-16-423 §10).
	DockerSandboxBaseImage string `yaml:"dockerSandboxBaseImage" env:"DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE" doc:"The Docker driver's Debian sandbox base image, which every sandbox container and every Docker pool's container runs, for a provider whose own sandboxBaseImage setting names none. Defaults to the released image for this build." example:"ghcr.io/discobox-ai/discobox-sandbox-base:v0.8.0"`

	// AgentBundle overrides the agent bundle, the sandbox agent alone, which
	// every box is placed with (ADR 26-10-24-953 §2).
	AgentBundle string `yaml:"agentBundle" env:"DISCOBOX_AGENT_BUNDLE" doc:"The agent bundle, the sandbox agent alone, which a pool places in every discobox before it starts. Defaults to the one this build ships." example:"ghcr.io/discobox-ai/discobox-agent:v0.8.0"`

	// PoolAgentBundle overrides the pool bundle, a pool's box's one bundle
	// (ADR 26-10-24-953 §2).
	PoolAgentBundle string `yaml:"poolAgentBundle" env:"DISCOBOX_POOL_AGENT_BUNDLE" doc:"The pool bundle every pool's box applies: the pool agent, its proxy and, on a Docker pool, its builder. Defaults to the released bundle for this build." example:"ghcr.io/discobox-ai/discobox-pool-agent-bundle:v0.8.0"`

	// ImageCacheDir is the image store (ADR 0113): an OCI layout a CLI stages a
	// release's images into before it starts this server, which a provider
	// fetches a VM guest through and a pool on this machine loads a container
	// image from before pulling one. The CLI names its own on every server it
	// launches; a server started otherwise keeps one under its cache.
	ImageCacheDir string `yaml:"imageCacheDir" env:"DISCOBOX_IMAGE_CACHE_DIR" doc:"OCI image layout that VM guest images are fetched through, and that a pool on this machine loads images from before pulling them. The CLI names the one it stages a release's images into. Defaults to <cacheDir>/images." example:"/var/cache/discobox/images"`

	// AssetDir is the server's blob store, which bundles are served to pools
	// from by digest (ADR 26-10-16-423 §13). Every byte in it is fetched again
	// by digest when it is gone, so it lives under the cache.
	AssetDir string `yaml:"assetDir" env:"DISCOBOX_ASSET_DIR" doc:"Blob store the server serves bundles to pools from, by digest. Every blob in it is fetched again when it is missing. Defaults to <cacheDir>/assets." example:"/var/cache/discobox/assets"`

	// RetiredOverlayDir is server.yaml's overlayDir, the one directory a
	// harness's file:// manifest file was read from. No harness is a manifest
	// file any more (ADR 26-11-01-122), so it is read only to warn
	// (retiredKeys), and means nothing. It is a field rather than a gap because
	// the file is decoded with unknown keys refused, which would stop the server
	// before the warning.
	RetiredOverlayDir string `yaml:"overlayDir" doc:"Retired, and ignored: no harness is a file:// manifest file any more, and nothing is staged there. Read with a warning, and refused from the next release." example:"/var/cache/discobox/overlays"`

	// WSLCCommand overrides the WSL Containers program the Windows host is
	// checked for at startup, for a host that keeps it somewhere this check
	// would not look. It accepts a full path.
	WSLCCommand string `yaml:"wslcCommand" env:"DISCOBOX_WSLC_COMMAND" doc:"The WSL Containers program to look for on a Windows host, as a name on PATH or a full path. Empty looks for the component's own name, wslc. Windows only." example:"'C:\\tools\\wslc.exe'"`

	// DevImageSync converges the watcher-built images onto each Docker daemon
	// before it hosts a development pool, and DevImageManifest names the file
	// listing them.
	DevImageSync     bool   `yaml:"devImageSync" env:"DISCOBOX_DEV_DOCKER_IMAGE_SYNC" doc:"Converge locally built images onto each Docker daemon before it hosts a development pool."`
	DevImageManifest string `yaml:"devImageManifest" env:"DISCOBOX_DEV_DOCKER_IMAGE_MANIFEST" doc:"Path to the manifest listing the images devImageSync converges. Required when devImageSync is set." example:"/tmp/discobox-dev-images.json"`

	// DevelopmentImages is the image set read from DevImageManifest, and
	// DevelopmentBundles the bundles it exported as OCI image layouts. Derived,
	// because they are the contents of a file rather than a setting.
	DevelopmentImages  []devimage.Image  `yaml:"-"`
	DevelopmentBundles []devimage.Bundle `yaml:"-"`

	// Iroh groups the settings of the iroh transport (ADR 0052).
	Iroh IrohSettings `yaml:"iroh" doc:"Settings for the iroh transport, which is how a server is reached from another network without a port, a certificate, or a name."`

	// OpenTelemetry metrics, trace and log settings.
	// OTelMetricsEnabled has no env tag because OTEL_METRICS_EXPORTER names an
	// exporter rather than carrying a boolean, and that name is fixed by the
	// OpenTelemetry environment specification rather than by us. Load applies
	// it by hand; the file spells the same choice as a boolean.
	OTelMetricsEnabled bool `yaml:"otelMetricsEnabled" doc:"Export OpenTelemetry metrics over OTLP/HTTP, to the collector the standard OTEL_EXPORTER_OTLP_ENDPOINT environment variable names, such as http://otel-collector:4318. The OTEL_METRICS_EXPORTER=otlp environment variable sets this too."`
	// OTelMetricExportInterval has no env tag for the same reason
	// OTelMetricsEnabled has none: the OpenTelemetry specification defines
	// OTEL_METRIC_EXPORT_INTERVAL as a number of milliseconds, not a Go
	// duration, and that spelling is not ours to change. The file spells it as
	// a duration like every other interval here.
	OTelMetricExportInterval time.Duration `yaml:"otelMetricExportInterval" default:"60s" doc:"How often metrics are exported. The OTEL_METRIC_EXPORT_INTERVAL environment variable sets this too, in milliseconds, as the OpenTelemetry specification defines it."`
	// OTelTracesEnabled has no env tag for the reason OTelMetricsEnabled has
	// none: OTEL_TRACES_EXPORTER names an exporter.
	OTelTracesEnabled bool `yaml:"otelTracesEnabled" doc:"Export OpenTelemetry traces over OTLP/HTTP, to the collector the standard OTEL_EXPORTER_OTLP_ENDPOINT environment variable names, such as http://otel-collector:4318. An incoming W3C traceparent header continues its trace, and the standard OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG environment variables choose which traces are kept. The OTEL_TRACES_EXPORTER=otlp environment variable sets this too."`
	// OTelLogsEnabled has no env tag for the reason OTelMetricsEnabled has
	// none: OTEL_LOGS_EXPORTER names an exporter.
	OTelLogsEnabled bool `yaml:"otelLogsEnabled" doc:"Export the server's log records over OTLP/HTTP, to the collector the standard OTEL_EXPORTER_OTLP_ENDPOINT environment variable names, such as http://otel-collector:4318. A record logged while serving a traced request carries that request's trace and span IDs. logOutput says whether the console keeps them too. The OTEL_LOGS_EXPORTER=otlp environment variable sets this too."`
	// LogOutput only narrows what otelLogsEnabled turns on: with export off
	// the console is the one output there is, so otlp is refused then rather
	// than read as a server that logs nowhere.
	LogOutput string `yaml:"logOutput" env:"DISCOBOX_LOG_OUTPUT" enum:"console,otlp,both" default:"both" doc:"Where the server's log records go when otelLogsEnabled is on: console (standard error, and the server.log a launched server writes), otlp (the collector only), or both. With otelLogsEnabled off, records go to the console whatever this says, and otlp is refused. Slow and failed SQL statements stay on the console in every case. Collect one of the two: a log agent that also reads the console or server.log of a server sending both gets every record twice."`

	// Projects is what the server keeps on its projects, by handle: default
	// or a project ID (ADR 26-10-17-271). No environment variable can spell
	// it, so the file alone sets it.
	Projects map[string]ProjectSettings `yaml:"projects" doc:"What the server keeps on its projects, keyed by default (the default user's default project) or a project ID. A project that does not exist is skipped with a warning. When default is a project also named by its ID, the entry under its ID applies." example:"{default: {gateways: {anthropic: {match: 'https://api.anthropic.com/v1', target: 'https://gateway.example.com/anthropic/v1', requestHeaders: {set: [{name: cf-aig-authorization, valueFrom: {env: DISCOBOX_GATEWAY_CF_TOKEN}}]}}}, providers: {boxd: {type: boxd, config: {driver: {region: fra}}, secrets: {driver.apiKey: {valueFrom: {file: /run/secrets/boxd-api-key}}}}}}}"`
}

// IrohSettings configures the iroh transport's reach.
type IrohSettings struct {
	// RelayURLs replaces n0's public relays with a deployment's own
	// (ADR 0096 §6, configuration file). Empty keeps n0's, which are free but rate-limited,
	// shared, and carry no uptime guarantee.
	//
	// Clients need the same list. An address carries a peer ID and nothing
	// else, so a server that moves off n0's relays does not move its clients
	// with it.
	RelayURLs []string `yaml:"relayUrls" env:"DISCOBOX_IROH_RELAY_URLS" doc:"Relay servers to use instead of n0's public ones, which are free and need no configuration but rate-limit traffic, are shared with every other iroh deployment, and carry no uptime guarantee. Running your own means running iroh-relay and listing it here. Clients need the same list (discobox --iroh-relay): an address does not carry the server's relay, so a half-configured pair fails when it tries to connect. Address discovery is separate, still uses n0's public service, and is not configurable yet." example:"[https://relay.example.com]"`

	// LogLevel turns on the transport's own account of itself. An iroh
	// connection fails in layers — the socket, the relay, the handshake, the
	// admission check — and the error a client is handed names only the top
	// one, so a server that cannot say what it did at each layer can only be
	// diagnosed from the client side.
	LogLevel string `yaml:"logLevel" env:"DISCOBOX_IROH_LOG" doc:"Log the iroh transport as it binds, accepts and refuses: off (the default), error, warn, info, debug, or trace. It also sets the verbosity of iroh's own tracing, which is written to this server's log. The matching client-side setting is discobox --iroh-log." example:"debug"`

	// BindAddrs names the UDP sockets the endpoint binds, for a server reached
	// on a port somebody else fixed: a container runtime publishes one UDP
	// port, and the port iroh would pick inside the container is not it. Set,
	// it replaces both iroh's own wildcard sockets and the ones remembered
	// from the last start, and a socket that cannot be bound fails startup
	// rather than falling back to a port nobody published.
	BindAddrs []string `yaml:"bindAddrs" env:"DISCOBOX_IROH_BIND_ADDRS" doc:"UDP sockets the iroh endpoint binds, as IP:port, for a server reached on a fixed port, such as the one a container runtime publishes. Set, the endpoint binds exactly these, instead of a socket per IP family on the ports of its last start, and startup fails if one cannot be bound. The port must not be 0, the IP must be unspecified (0.0.0.0 or [::]) or unicast, and an IPv6 address is written in brackets, without a zone, and not link-local. Comma-separated in the environment." example:"['0.0.0.0:18081', '[::]:18081']"`
}

// BindAddrPorts parses BindAddrs. Every address is one iroh can bind as
// given: iroh-go hands it to the native library as a string, so a zone has no
// way through, and a port of 0 or a multicast address would bind something
// other than the fixed socket the setting exists to name.
func (s IrohSettings) BindAddrPorts() ([]netip.AddrPort, error) {
	if len(s.BindAddrs) == 0 {
		return nil, nil
	}
	out := make([]netip.AddrPort, 0, len(s.BindAddrs))
	for _, raw := range s.BindAddrs {
		addr, err := netip.ParseAddrPort(raw)
		if err != nil {
			return nil, fmt.Errorf("iroh.bindAddrs: %q is not an IP:port, with an IPv6 address in brackets: %w", raw, err)
		}
		ip := addr.Addr()
		switch {
		case addr.Port() == 0:
			return nil, fmt.Errorf("iroh.bindAddrs: %q has port 0; name the port the endpoint is reached on", raw)
		case ip.Zone() != "":
			return nil, fmt.Errorf("iroh.bindAddrs: %q has a zone, which the endpoint cannot bind; use [::] or a global IPv6 address", raw)
		case ip.Is6() && !ip.Is4In6() && ip.IsLinkLocalUnicast():
			// Without the zone iroh cannot be given, the kernel refuses to
			// bind a link-local IPv6 address at all.
			return nil, fmt.Errorf("iroh.bindAddrs: %q is a link-local IPv6 address, which cannot be bound without a zone; use [::] or a global IPv6 address", raw)
		case !ip.IsUnspecified() && !ip.IsLoopback() && !ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast():
			return nil, fmt.Errorf("iroh.bindAddrs: %q is not an unspecified or unicast address", raw)
		}
		out = append(out, addr)
	}
	return out, nil
}

// ConfigFileVar names the configuration file, and DefaultConfigFileName is
// what Load reads inside the platform's config directory when it does not.
//
// The path comes from the environment and nowhere else. `configDir` is itself
// a setting, so letting it relocate the file that declares it is a loop with no
// fixed point (ADR 0096 §1, configuration file).
const (
	ConfigFileVar         = "DISCOBOX_CONFIG_FILE"
	DefaultConfigFileName = "server.yaml"
)

// ConfigFilePath is the file Load reads: ConfigFileVar when set, otherwise
// DefaultConfigFileName under the platform's config directory. An empty
// ConfigFileVar means read nothing.
func ConfigFilePath() string {
	if name, ok := os.LookupEnv(ConfigFileVar); ok {
		return strings.TrimSpace(name)
	}
	return filepath.Join(xdg.ConfigHome, appName, DefaultConfigFileName)
}

// Load resolves configuration from defaults, then the configuration file, then
// the environment — in that order, so the environment wins (ADR 0096 §4, configuration file).
//
// A missing file is not an error: the environment alone configures a server
// completely, which is what keeps a deployment that has never seen this file
// working exactly as before. A file that exists and cannot be parsed, or that
// names a key nothing defines, is an error.
func Load() (*Config, error) {
	cfg := &Config{}
	if err := configfile.ApplyDefaults(cfg); err != nil {
		return nil, err
	}

	path := ConfigFilePath()
	_, named := os.LookupEnv(ConfigFileVar)
	fromFile := map[string]bool{}
	cfg.ConfigFile = path
	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			if fromFile, err = configfile.Decode(cfg, data, path); err != nil {
				return nil, err
			}
			cfg.ConfigFileRead = true
		case os.IsNotExist(err) && !named:
			// Nothing at the default path, which is the ordinary case: the
			// environment alone configures a server completely.
		case os.IsNotExist(err):
			// A path the operator named explicitly is different. Reading
			// nothing there and starting on defaults is the silent
			// misconfiguration this file exists to prevent (ADR 0096 §3, configuration file), and
			// it is the one setting no schema can check, because it is what
			// finds the schema.
			return nil, fmt.Errorf("%s names %s, which does not exist", ConfigFileVar, path)
		default:
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
	}

	fromEnv, err := configfile.ApplyEnv(cfg, os.LookupEnv)
	if err != nil {
		return nil, err
	}
	if exporter, ok := os.LookupEnv(otelExporterEnv); ok && strings.TrimSpace(exporter) != "" {
		cfg.OTelMetricsEnabled = strings.EqualFold(strings.TrimSpace(exporter), "otlp")
		fromEnv["otelMetricsEnabled"] = true
	}
	if exporter, ok := os.LookupEnv(otelTracesExporterEnv); ok && strings.TrimSpace(exporter) != "" {
		cfg.OTelTracesEnabled = strings.EqualFold(strings.TrimSpace(exporter), "otlp")
		fromEnv["otelTracesEnabled"] = true
	}
	if exporter, ok := os.LookupEnv(otelLogsExporterEnv); ok && strings.TrimSpace(exporter) != "" {
		cfg.OTelLogsEnabled = strings.EqualFold(strings.TrimSpace(exporter), "otlp")
		fromEnv["otelLogsEnabled"] = true
	}
	if raw, ok := os.LookupEnv(otelExportIntervalEnv); ok && strings.TrimSpace(raw) != "" {
		milliseconds, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a number of milliseconds", otelExportIntervalEnv, raw)
		}
		cfg.OTelMetricExportInterval = time.Duration(milliseconds) * time.Millisecond
		fromEnv["otelMetricExportInterval"] = true
	}
	configured := func(path string) bool { return fromFile[path] || fromEnv[path] }
	if err := cfg.resolvePoolOutbound(configured); err != nil {
		return nil, err
	}
	cfg.Warnings = retiredKeyWarnings(fromFile)
	if err := cfg.applyLegacyEncryptionKey(configured); err != nil {
		return nil, err
	}

	// Defaults that are computed rather than literal, applied only where
	// nothing claimed the field.
	if !configured("dataDir") {
		cfg.DataDir = filepath.Join(xdg.DataHome, appName)
	}
	if !configured("configDir") {
		cfg.ConfigDir = filepath.Join(xdg.ConfigHome, appName)
	}
	if !configured("cacheDir") {
		cfg.CacheDir = filepath.Join(xdg.CacheHome, appName)
	}
	if !configured("stateDir") {
		cfg.StateDir = filepath.Join(xdg.StateHome, appName)
	}
	// Empty counts as absent, as the image store's does: a blank line would
	// otherwise leave the token nowhere to be written, and the server would
	// not start.
	if !configured("pprofTokenFile") || strings.TrimSpace(cfg.PprofTokenFile) == "" {
		cfg.PprofTokenFile = filepath.Join(cfg.StateDir, PprofTokenFileName)
	}
	// A key written empty counts as absent here, unlike most: the store is not
	// optional (ADR 0113 §3), and a server without one cannot fetch a VM guest
	// at all — so one blank line in a configuration file would take every VM
	// pool on the machine down.
	if !configured("imageCacheDir") || strings.TrimSpace(cfg.ImageCacheDir) == "" {
		cfg.ImageCacheDir = filepath.Join(cfg.CacheDir, "images")
	}
	// Empty counts as absent for the reason the image store's does: a blank
	// line would otherwise leave no directory at all.
	if !configured("assetDir") || strings.TrimSpace(cfg.AssetDir) == "" {
		cfg.AssetDir = filepath.Join(cfg.CacheDir, "assets")
	}
	if !configured("databaseDsn") {
		cfg.DatabaseDSN = defaultDatabaseDSN(cfg.DataDir)
	}
	if !configured("databaseDriver") {
		cfg.DatabaseDriver = gormdb.DetectDriver(cfg.DatabaseDSN)
	}
	if !configured("name") {
		cfg.Name = defaultName()
	}
	cfg.Name = strings.TrimSpace(cfg.Name)
	// The listen list always carries local IPC, whether it came from the file,
	// the environment, or nowhere: a running server no one can reach is worse
	// than one that opened a socket nobody asked for.
	cfg.Listen = requireLocalListenEndpoint(cfg.Listen)
	cfg.PprofListen = strings.TrimSpace(cfg.PprofListen)
	if strings.EqualFold(cfg.PprofListen, pprofserve.Off) {
		cfg.PprofListen = ""
	}

	if !configured("platformBundle") {
		cfg.PlatformBundle = harness.PlatformBundleRef()
	}
	if !configured("agentBundle") {
		cfg.AgentBundle = harness.AgentBundleRef()
	}
	bundles := harnessdefs.OverridesFromEnv(os.Getenv)
	if cfg.ReleaseManifest != "" {
		manifest, err := releasemanifest.Read(cfg.ReleaseManifest)
		if err != nil {
			return nil, err
		}
		if !manifest.HasBundles() {
			return nil, fmt.Errorf("release manifest %s names no bundles: it is from a release before harness bundles, which this server cannot run", cfg.ReleaseManifest)
		}
		if !manifest.HasPoolBox() {
			return nil, fmt.Errorf("release manifest %s names no sandbox base image, agent bundle or pool bundle: it is from a release before a pool was a box, which this server cannot run", cfg.ReleaseManifest)
		}
		for slug := range manifest.Bundles.Harnesses {
			if err := harnessdefs.ValidateSlug(slug); err != nil {
				return nil, fmt.Errorf("release manifest harness: %w", err)
			}
		}
		cfg.Release = &manifest
		cfg.DockerSandboxBaseImage = manifest.Images.SandboxBase
		cfg.PoolAgentBundle = manifest.Bundles.PoolAgent
		cfg.AgentBundle = manifest.Bundles.Agent
		cfg.PlatformBundle = manifest.Bundles.Platform
		bundles = manifest.Bundles.Harnesses
		cfg.DevImageSync = false
		cfg.DevImageManifest = ""
	}
	cfg.Harnesses = harnessdefs.References{PlatformBundle: strings.TrimSpace(cfg.PlatformBundle), Bundles: bundles}
	if cfg.DevImageSync {
		if cfg.DevImageManifest == "" {
			return nil, fmt.Errorf("devImageManifest is required when devImageSync is set")
		}
		manifest, err := devimage.Read(cfg.DevImageManifest)
		if err != nil {
			return nil, err
		}
		cfg.DevelopmentImages = manifest.Images
		cfg.DevelopmentBundles = manifest.Bundles
	}

	if err := cfg.validate(configured); err != nil {
		return nil, err
	}
	return cfg, nil
}

// retiredKeys are the server.yaml keys read for one release, with a warning,
// before a release refuses them (ADR 26-10-16-423 §10, ADR 26-10-24-953 §2),
// each with what to do about it. They mean nothing: the runnable images they
// named are not built any more, and every box, a pool's among them, applies
// bundles instead. The file is
// the operator's (ADR 0096), so it is warned rather than refused at once.
var retiredKeys = []struct{ key, advice string }{
	{"defaultSandboxImage", "no discobox runs an image of its own any more, so it is ignored; do not move its value to platformBundle, which names a platform bundle and not an image"},
	{"defaultSandboxImageDigest", "it goes with defaultSandboxImage"},
	{"dockerPoolImage", "no pool runs a pool-agent image any more: its container runs dockerSandboxBaseImage, provisioned from poolAgentBundle"},
	{"discobotPublicKey", "Discobot sign-in was removed, so it is ignored and does not count toward authRequired; people sign in through an identity provider"},
	{"judgeCommands", "no judge decides credential use any more (ADR 26-10-27-880)"},
	{"judgeCredentials", "no judge decides credential use any more (ADR 26-10-27-880)"},
	{"judgeBackend", "no judge decides credential use any more (ADR 26-10-27-880)"},
	{"jevApiKey", "nothing asks Jev any more (ADR 26-10-27-880)"},
	{"jevModel", "nothing asks Jev any more (ADR 26-10-27-880)"},
	{"jevUnsure", "nothing asks Jev any more (ADR 26-10-27-880)"},
	{"overlayDir", "no harness is a file:// manifest file any more, and nothing is staged there (ADR 26-11-01-122)"},
}

// retiredKeyWarnings names each retired key the file set.
func retiredKeyWarnings(fromFile map[string]bool) []string {
	var warnings []string
	for _, retired := range retiredKeys {
		if fromFile[retired.key] {
			warnings = append(warnings, fmt.Sprintf("%s is retired and the next release refuses it: remove it (%s)", retired.key, retired.advice))
		}
	}
	return warnings
}

// HasIrohEndpoint reports whether listen names an iroh endpoint, the one
// transport whose peers prove an enrolled identity.
func HasIrohEndpoint(listen []string) bool {
	return slices.ContainsFunc(listen, IsIrohEndpoint)
}

// IsIrohEndpoint reports whether raw is an iroh listen endpoint.
func IsIrohEndpoint(raw string) bool {
	parsed, err := endpoint.Parse(raw)
	return err == nil && parsed.Scheme == "iroh"
}

// validate rejects a configuration the server cannot run on. Messages name the
// YAML key rather than the environment variable, because the key is what the
// schema, the editor, and this package all agree on; the variable that set it
// is one of several ways in.
func (c *Config) validate(configured func(string) bool) error {
	if c.Port <= 0 || c.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if len(c.Listen) == 0 {
		return fmt.Errorf("listen must include at least one endpoint")
	}
	for _, raw := range c.Listen {
		if _, err := endpoint.Parse(raw); err != nil {
			return fmt.Errorf("listen: %w", err)
		}
	}
	if err := pprofserve.Validate("pprofListen", c.PprofListen); err != nil {
		return err
	}
	for _, dir := range []struct{ key, value string }{
		{"dataDir", c.DataDir},
		{"configDir", c.ConfigDir},
		{"cacheDir", c.CacheDir},
		{"stateDir", c.StateDir},
	} {
		if dir.value == "" {
			return fmt.Errorf("%s is required", dir.key)
		}
	}
	if c.DatabaseDSN == "" {
		return fmt.Errorf("databaseDsn is required")
	}
	switch c.DatabaseDriver {
	case gormdb.DriverSQLite, gormdb.DriverPostgres:
	default:
		return fmt.Errorf("databaseDriver must be one of: sqlite, postgres")
	}
	if c.DispatcherPollInterval <= 0 {
		return fmt.Errorf("dispatcherPollInterval must be greater than 0")
	}
	if c.SandboxReconcileJobConcurrency < 1 {
		return fmt.Errorf("sandboxReconcileJobConcurrency must be at least 1")
	}
	if c.SandboxPowerReconcileJobConcurrency < 1 {
		return fmt.Errorf("sandboxPowerReconcileJobConcurrency must be at least 1")
	}
	// Zero means unconfigured for both retentions, which is why they are
	// checked against what was actually set rather than against the value: a
	// window somebody wrote as 0 would purge on sight, and the two ways to get
	// a retention wrong are destroying data that was still wanted and never
	// reclaiming any. Neither should happen quietly.
	for _, retention := range []struct {
		key   string
		value time.Duration
	}{
		{"archiveRetention", c.ArchiveRetention},
		{"imageRetention", c.ImageRetention},
	} {
		if configured(retention.key) && retention.value <= 0 {
			return fmt.Errorf("%s must be greater than 0", retention.key)
		}
	}
	if c.OTelMetricsEnabled && c.OTelMetricExportInterval <= 0 {
		return fmt.Errorf("otelMetricExportInterval must be greater than 0")
	}
	switch c.LogOutput {
	case LogOutputConsole, LogOutputOTLP, LogOutputBoth:
	default:
		return fmt.Errorf("logOutput %q is not console, otlp or both", c.LogOutput)
	}
	if !c.OTelLogsEnabled && c.LogOutput == LogOutputOTLP {
		return fmt.Errorf("logOutput otlp sends log records only to an OpenTelemetry collector, and otelLogsEnabled is off, so the server would log nowhere; set otelLogsEnabled (or OTEL_LOGS_EXPORTER=otlp), or logOutput to console or both")
	}
	if _, err := c.Iroh.BindAddrPorts(); err != nil {
		return err
	}
	if _, _, err := c.GatewayRoutes(); err != nil {
		return err
	}
	if err := c.checkProviders(); err != nil {
		return err
	}
	return c.Encryption.validate()
}

// PprofTokenFileName is pprofTokenFile's name in the state directory when
// nothing configures it.
const PprofTokenFileName = "pprof.token"

// DatabaseInDataDir reports whether the database is the SQLite file in the
// data directory, where the server kept its key files before they moved into
// the database (ADR 26-11-24-664 §6): a copy of the directory still carries
// them, and reading them takes what reading the files took.
func (c *Config) DatabaseInDataDir() bool {
	return c.DatabaseDSN == defaultDatabaseDSN(c.DataDir)
}

func defaultDatabaseDSN(dataDir string) string {
	return "sqlite3://" + filepath.Join(dataDir, "discobox.db")
}

// requireLocalListenEndpoint adds the local IPC endpoint the server always
// needs but the operator may not have named. It is how the CLI reaches the
// server, and losing it silently would leave a running server no one can talk
// to.
//
// Nothing else is implied. The server opens no TCP listener unless
// DISCOBOX_SERVER_LISTEN names one: a TCP port is a machine-wide surface — and
// on Windows a firewall prompt — that most deployments never need. No pool
// backend requires it either. libkrun dials over VSOCK, wslc over its guest
// relay's socket, and the Docker provider binds this socket into its pool
// containers whenever its daemon is local. HTTP is for the cases that genuinely
// reach the control plane over IP: a remote Docker daemon, or a cloud backend.
func requireLocalListenEndpoint(endpoints []string) []string {
	for _, raw := range endpoints {
		parsed, err := endpoint.Parse(raw)
		if err != nil {
			continue
		}
		if parsed.Scheme == "unix" || parsed.Scheme == "npipe" {
			return endpoints
		}
	}
	return append([]string{endpoint.DefaultEndpoint()}, endpoints...)
}

// defaultName is the name a server takes when nothing gives it one: this
// machine's hostname. A hostname that cannot be read leaves the name empty
// rather than failing startup — a client names an unnamed server after its
// address, which is what it does for one that predates names altogether.
func defaultName() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return name
}
