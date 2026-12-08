package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/controlplane"
	"github.com/discobox-ai/discobox/pkg/devimage"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/x/gormdb"
)

const (
	//nolint:gosec // Test fixture DSN verifies config parsing; it is not a real credential.
	testDatabaseDSN = "postgres://user:pass@localhost/discobox"
	//nolint:gosec // Test fixture DSN verifies config parsing; it is not a real credential.
	testDatabaseReadDSN = "postgres://user:pass@localhost/discobox_read"
)

// defaultListen is what an unconfigured server listens on: local IPC and
// nothing else. HTTP is opt-in on every platform.
func defaultListen() []string {
	return []string{endpoint.DefaultEndpoint()}
}

func TestLoadDefaults(t *testing.T) {
	clearConfigEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Port != controlplane.DefaultPort {
		t.Fatalf("Port = %d, want %d", cfg.Port, controlplane.DefaultPort)
	}
	if !reflect.DeepEqual(cfg.Listen, defaultListen()) {
		t.Fatalf("Listen = %#v, want %#v", cfg.Listen, defaultListen())
	}
	if cfg.DatabaseDSN == "" {
		t.Fatalf("DatabaseDSN is empty")
	}
	if cfg.DataDir == "" || cfg.ConfigDir == "" || cfg.CacheDir == "" || cfg.StateDir == "" {
		t.Fatalf("expected all XDG directories to be set")
	}
	if cfg.DatabaseDSN != "sqlite3://"+filepath.Join(cfg.DataDir, "discobox.db") {
		t.Fatalf("DatabaseDSN = %q, want sqlite database under DataDir %q", cfg.DatabaseDSN, cfg.DataDir)
	}
	if cfg.DatabaseDriver != gormdb.DriverSQLite {
		t.Fatalf("DatabaseDriver = %q, want %q", cfg.DatabaseDriver, gormdb.DriverSQLite)
	}
	if cfg.DispatcherPollInterval != time.Second {
		t.Fatalf("DispatcherPollInterval = %s, want 1s", cfg.DispatcherPollInterval)
	}
	if cfg.SandboxReconcileJobConcurrency != 32 {
		t.Fatalf("SandboxReconcileJobConcurrency = %d, want 32", cfg.SandboxReconcileJobConcurrency)
	}
	if cfg.SandboxPowerReconcileJobConcurrency != 32 {
		t.Fatalf("SandboxPowerReconcileJobConcurrency = %d, want 32", cfg.SandboxPowerReconcileJobConcurrency)
	}
	if cfg.OTelMetricsEnabled {
		t.Fatalf("OTelMetricsEnabled = true, want false")
	}
	if cfg.OTelMetricExportInterval != time.Second {
		t.Fatalf("OTelMetricExportInterval = %s, want 1s", cfg.OTelMetricExportInterval)
	}
}

func TestLoadEnvironmentOverrides(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PORT", "9090")
	t.Setenv("DISCOBOX_DATA_DIR", "/tmp/discobox/data")
	t.Setenv("DISCOBOX_CONFIG_DIR", "/tmp/discobox/config")
	t.Setenv("DISCOBOX_CACHE_DIR", "/tmp/discobox/cache")
	t.Setenv("DISCOBOX_STATE_DIR", "/tmp/discobox/state")
	t.Setenv("DATABASE_DSN", testDatabaseDSN)
	t.Setenv("DATABASE_READ_DSN", testDatabaseReadDSN)
	t.Setenv("DATABASE_DRIVER", "postgres")
	t.Setenv("DISPATCHER_POLL_INTERVAL", "250ms")
	t.Setenv("SANDBOX_RECONCILE_JOB_CONCURRENCY", "9")
	t.Setenv("SANDBOX_POWER_RECONCILE_JOB_CONCURRENCY", "7")
	t.Setenv("DISCOBOX_ENCRYPTION_KEY", "key")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "5000")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Port != 9090 {
		t.Fatalf("Port = %d, want 9090", cfg.Port)
	}
	// PORT does not imply a listener: it is only the port an explicitly
	// configured HTTP endpoint defaults to.
	if !reflect.DeepEqual(cfg.Listen, defaultListen()) {
		t.Fatalf("Listen = %#v, want %#v", cfg.Listen, defaultListen())
	}
	if cfg.DataDir != "/tmp/discobox/data" {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.ConfigDir != "/tmp/discobox/config" {
		t.Fatalf("ConfigDir = %q", cfg.ConfigDir)
	}
	if cfg.CacheDir != "/tmp/discobox/cache" {
		t.Fatalf("CacheDir = %q", cfg.CacheDir)
	}
	if cfg.StateDir != "/tmp/discobox/state" {
		t.Fatalf("StateDir = %q", cfg.StateDir)
	}
	if cfg.DatabaseDSN != testDatabaseDSN {
		t.Fatalf("DatabaseDSN = %q", cfg.DatabaseDSN)
	}
	if cfg.DatabaseDriver != gormdb.DriverPostgres {
		t.Fatalf("DatabaseDriver = %q, want %q", cfg.DatabaseDriver, gormdb.DriverPostgres)
	}
	if cfg.DatabaseReadDSN != testDatabaseReadDSN {
		t.Fatalf("DatabaseReadDSN = %q", cfg.DatabaseReadDSN)
	}
	if cfg.DispatcherPollInterval != 250*time.Millisecond {
		t.Fatalf("DispatcherPollInterval = %s, want 250ms", cfg.DispatcherPollInterval)
	}
	if cfg.SandboxReconcileJobConcurrency != 9 {
		t.Fatalf("SandboxReconcileJobConcurrency = %d, want 9", cfg.SandboxReconcileJobConcurrency)
	}
	if cfg.SandboxPowerReconcileJobConcurrency != 7 {
		t.Fatalf("SandboxPowerReconcileJobConcurrency = %d, want 7", cfg.SandboxPowerReconcileJobConcurrency)
	}
	if cfg.Encryption.Provider != EncryptionLocal || cfg.Encryption.Local.Key != "key" || cfg.EncryptionKey != "" {
		t.Fatalf("encryptionKey became provider %q, local key %q, left %q; want local, key, nothing", cfg.Encryption.Provider, cfg.Encryption.Local.Key, cfg.EncryptionKey)
	}
	if !cfg.OTelMetricsEnabled {
		t.Fatalf("OTelMetricsEnabled = false, want true")
	}
	if cfg.OTelMetricExportInterval != 5*time.Second {
		t.Fatalf("OTelMetricExportInterval = %s, want 5s", cfg.OTelMetricExportInterval)
	}
}

func TestLoadDevelopmentImageManifest(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), "dev-images.json")
	manifest, err := devimage.NewManifest([]devimage.Image{
		{Reference: "discobox-pool-agent:dev-test", ID: "sha256:test"},
	}, []devimage.Bundle{{
		Reference: "discobox-platform:dev-0a0a0a0a0a0a", Digest: "sha256:" + strings.Repeat("0a", 32),
		Layout: filepath.Join(t.TempDir(), "discobox-platform.tar"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := devimage.WriteAtomic(path, manifest); err != nil {
		t.Fatal(err)
	}
	t.Setenv(devimage.SyncEnv, "true")
	t.Setenv(devimage.ManifestEnv, path)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.DevelopmentImages, manifest.Images) {
		t.Fatalf("DevelopmentImages = %#v, want %#v", cfg.DevelopmentImages, manifest.Images)
	}
	if !reflect.DeepEqual(cfg.DevelopmentBundles, manifest.Bundles) {
		t.Fatalf("DevelopmentBundles = %#v, want %#v", cfg.DevelopmentBundles, manifest.Bundles)
	}
}

func TestLoadDevelopmentImageSyncRequiresManifest(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv(devimage.SyncEnv, "true")
	if _, err := Load(); err == nil {
		t.Fatal("Load() succeeded without a development image manifest")
	}
}

func TestLoadDevelopmentImageSyncRejectsInvalidBoolean(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv(devimage.SyncEnv, "sometimes")
	if _, err := Load(); err == nil {
		t.Fatal("Load() succeeded with an invalid development image sync flag")
	}
}

// Naming the endpoints explicitly yields exactly those. An implied TCP listener
// would be one the operator never asked for, which on Windows also costs a
// firewall prompt; configuring HTTP remains possible, it is just not automatic.
func TestLoadServerEndpointDoesNotImplyHTTP(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_SERVER_LISTEN", "unix:///tmp/discobox/server.sock")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := []string{"unix:///tmp/discobox/server.sock"}
	if !reflect.DeepEqual(cfg.Listen, want) {
		t.Fatalf("Listen = %#v, want %#v", cfg.Listen, want)
	}
}

func TestLoadServerEndpointListOverride(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_SERVER_LISTEN", "unix:///tmp/discobox/server.sock,http://0.0.0.0:18080")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := []string{"unix:///tmp/discobox/server.sock", "http://0.0.0.0:18080"}
	if !reflect.DeepEqual(cfg.Listen, want) {
		t.Fatalf("Listen = %#v, want %#v", cfg.Listen, want)
	}
}

// A server behind a shared address gives pools that address, not its own
// listener, so the servers sharing a database give a pool the same one.
func TestControlPlaneEndpointsAreTheAdvertisedOnesWhenSet(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_SERVER_LISTEN", "unix:///tmp/discobox/server-1.sock")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if want := []string{"unix:///tmp/discobox/server-1.sock"}; !reflect.DeepEqual(cfg.ControlPlaneEndpoints(), want) {
		t.Fatalf("ControlPlaneEndpoints() = %#v without advertise, want the listen endpoints %#v", cfg.ControlPlaneEndpoints(), want)
	}

	t.Setenv("DISCOBOX_SERVER_ADVERTISE", "unix:///tmp/discobox/front.sock,http://discobox.internal:18080")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := []string{"unix:///tmp/discobox/front.sock", "http://discobox.internal:18080"}
	if !reflect.DeepEqual(cfg.ControlPlaneEndpoints(), want) {
		t.Fatalf("ControlPlaneEndpoints() = %#v, want %#v", cfg.ControlPlaneEndpoints(), want)
	}

	t.Setenv("DISCOBOX_SERVER_ADVERTISE", "ftp://nowhere")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "advertise") {
		t.Fatalf("Load() error = %v, want one naming advertise", err)
	}
}

// "unix://,iroh://" is the shape an operator reaches for when they want the
// endpoint the CLI always uses plus a remote one. The local scheme with no
// path is that endpoint, so it counts as naming it and nothing is prepended.
func TestLoadServerEndpointAcceptsTheBareLocalScheme(t *testing.T) {
	clearConfigEnv(t)
	local, err := endpoint.Parse(endpoint.DefaultEndpoint())
	if err != nil {
		t.Fatalf("Parse(DefaultEndpoint()) error = %v", err)
	}
	bare := local.Scheme + "://"
	t.Setenv("DISCOBOX_SERVER_LISTEN", bare+",iroh://")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := []string{bare, "iroh://"}
	if !reflect.DeepEqual(cfg.Listen, want) {
		t.Fatalf("Listen = %#v, want %#v", cfg.Listen, want)
	}
	// And it has to resolve to the same socket the default names, or the CLI
	// reaches a server that is not there.
	parsed, err := endpoint.Parse(cfg.Listen[0])
	if err != nil {
		t.Fatalf("Parse(%q) error = %v", cfg.Listen[0], err)
	}
	if parsed.Value != local.Value {
		t.Fatalf("%q resolved to %q, want the default %q", bare, parsed.Value, local.Value)
	}
}

func TestLoadServerEndpointAddsDefaultLocalIPC(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_SERVER_LISTEN", "http://127.0.0.1:19090")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := []string{endpoint.DefaultEndpoint(), "http://127.0.0.1:19090"}
	if !reflect.DeepEqual(cfg.Listen, want) {
		t.Fatalf("Listen = %#v, want %#v", cfg.Listen, want)
	}
}

func TestLoadServerClientEndpointDoesNotOverrideListen(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_SERVER", "unix:///tmp/discobox/server.sock")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	// DISCOBOX_SERVER is where the client dials, not what the server binds.
	want := defaultListen()
	if !reflect.DeepEqual(cfg.Listen, want) {
		t.Fatalf("Listen = %#v, want %#v", cfg.Listen, want)
	}
}

func TestLoadUsesDataDirForDefaultDatabaseDSN(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_DATA_DIR", "/tmp/discobox-data")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := "sqlite3://" + filepath.Join("/tmp/discobox-data", "discobox.db")
	if cfg.DatabaseDSN != want {
		t.Fatalf("DatabaseDSN = %q, want %q", cfg.DatabaseDSN, want)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		key  string
		val  string
	}{
		{name: "port", key: "PORT", val: "0"},
		{name: "driver", key: "DATABASE_DRIVER", val: "mysql"},
		{name: "poll interval", key: "DISPATCHER_POLL_INTERVAL", val: "-1s"},
		{name: "sandbox concurrency", key: "SANDBOX_RECONCILE_JOB_CONCURRENCY", val: "0"},
		{name: "sandbox power concurrency", key: "SANDBOX_POWER_RECONCILE_JOB_CONCURRENCY", val: "0"},
		{name: "otel metric export interval", key: "OTEL_METRIC_EXPORT_INTERVAL", val: "0s"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
			t.Setenv(tt.key, tt.val)

			if _, err := Load(); err == nil {
				t.Fatalf("Load() error = nil, want error")
			}
		})
	}
}

func clearConfigEnv(t *testing.T) {
	t.Helper()
	// Nothing in a test may read the machine's real configuration file, and an
	// empty path is how Load is told to read none.
	t.Setenv(ConfigFileVar, "")
	for _, key := range []string{
		"PORT",
		"DISCOBOX_SERVER",
		"DISCOBOX_SERVER_LISTEN",
		"DISCOBOX_SERVER_ADVERTISE",
		"DISCOBOX_SERVER_NAME",
		"DISCOBOX_PPROF_LISTEN",
		"DISCOBOX_PPROF_TOKEN_FILE",
		"DISCOBOX_RELEASE_MANIFEST",
		"DISCOBOX_DATA_DIR",
		"DISCOBOX_CONFIG_DIR",
		"DISCOBOX_CACHE_DIR",
		"DISCOBOX_STATE_DIR",
		"DATABASE_DSN",
		"DATABASE_READ_DSN",
		"DATABASE_DRIVER",
		"DISPATCHER_POLL_INTERVAL",
		"SANDBOX_RECONCILE_JOB_CONCURRENCY",
		"SANDBOX_POWER_RECONCILE_JOB_CONCURRENCY",
		"DISCOBOX_PLATFORM_BUNDLE",
		devimage.SyncEnv,
		devimage.ManifestEnv,
		"DISCOBOX_ENCRYPTION_KEY",
		"DISCOBOX_ENCRYPTION_PROVIDER",
		"DISCOBOX_ENCRYPTION_PREVIOUS",
		"DISCOBOX_ENCRYPTION_CACHE_TTL",
		"DISCOBOX_ENCRYPTION_LOCAL_KEY",
		"DISCOBOX_ENCRYPTION_LOCAL_RETIRED_KEYS",
		"DISCOBOX_ENCRYPTION_AWSKMS_KEY",
		"DISCOBOX_ENCRYPTION_AWSKMS_REGION",
		"DISCOBOX_ENCRYPTION_GCPKMS_KEY",
		"DISCOBOX_ENCRYPTION_AZUREKEYVAULT_VAULT_URL",
		"DISCOBOX_ENCRYPTION_AZUREKEYVAULT_KEY",
		"DISCOBOX_ENCRYPTION_VAULTTRANSIT_ADDRESS",
		"DISCOBOX_ENCRYPTION_VAULTTRANSIT_NAMESPACE",
		"DISCOBOX_ENCRYPTION_VAULTTRANSIT_MOUNT",
		"DISCOBOX_ENCRYPTION_VAULTTRANSIT_KEY",
		"DISCOBOX_ENCRYPTION_VAULTTRANSIT_AUTH",
		"DISCOBOX_ENCRYPTION_VAULTTRANSIT_TOKEN",
		"DISCOBOX_ENCRYPTION_VAULTTRANSIT_ROLE",
		"OTEL_METRICS_EXPORTER",
		"OTEL_METRIC_EXPORT_INTERVAL",
		"DISCOBOX_ARCHIVE_RETENTION",
		"DISCOBOX_IMAGE_RETENTION",
		"DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE",
		"DISCOBOX_AGENT_BUNDLE",
		"DISCOBOX_POOL_AGENT_BUNDLE",
		"DISCOBOX_WSLC_COMMAND",
		"DISCOBOX_INSTALL_DEFAULT_PROVIDER",
		"DISCOBOX_IROH_RELAY_URLS",
		"DISCOBOX_IROH_BIND_ADDRS",
		"DISCOBOX_JUDGE_COMMANDS",
		"DISCOBOX_JUDGE_CREDENTIALS",
		"DISCOBOX_JUDGE_BACKEND",
		"DISCOBOX_JEV_API_KEY",
		"DISCOBOX_JEV_MODEL",
		"DISCOBOX_JEV_UNSURE",
	} {
		t.Setenv(key, "")
	}
}

// Archive retention is unset by default, which the sandbox reconciler reads as
// "the package default stands" rather than "purge immediately".
func TestLoadArchiveRetention(t *testing.T) {
	clearConfigEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ArchiveRetention != 0 {
		t.Fatalf("ArchiveRetention = %s, want 0 when unset", cfg.ArchiveRetention)
	}

	clearConfigEnv(t)
	t.Setenv("DISCOBOX_ARCHIVE_RETENTION", "15m")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ArchiveRetention != 15*time.Minute {
		t.Fatalf("ArchiveRetention = %s, want 15m", cfg.ArchiveRetention)
	}
}

// A retention that cannot be honored fails startup instead of silently
// reverting to a day: a typo here either destroys data early or keeps it
// forever, and both are worth a loud failure.
//
// Image retention is checked alongside it because engine construction no
// longer parses that value — the server does, here (ADR 0096 §5, configuration file).
func TestLoadRejectsUnusableRetentions(t *testing.T) {
	for _, key := range []string{"DISCOBOX_ARCHIVE_RETENTION", "DISCOBOX_IMAGE_RETENTION"} {
		for _, value := range []string{"fifteen minutes", "0", "-5m"} {
			t.Run(key+"="+value, func(t *testing.T) {
				clearConfigEnv(t)
				t.Setenv(key, value)
				if _, err := Load(); err == nil {
					t.Fatalf("Load() accepted %s=%q", key, value)
				}
			})
		}
	}
}

// A server nobody named takes this machine's hostname, which is what a client
// registering it is offered (ADR 0116 §2). The setting wins, trimmed.
func TestLoadNameDefaultsToTheHostname(t *testing.T) {
	clearConfigEnv(t)
	hostname, err := os.Hostname()
	if err != nil {
		t.Skipf("this machine has no hostname to default to: %v", err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Name != strings.TrimSpace(hostname) {
		t.Fatalf("Name = %q, want the hostname %q", cfg.Name, hostname)
	}

	t.Setenv("DISCOBOX_SERVER_NAME", "  workstation ")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Name != "workstation" {
		t.Fatalf("Name = %q, want %q", cfg.Name, "workstation")
	}
}

// Profiling is opt-in and loopback-only: unset or off opens nothing, a
// loopback address is kept as written, and anything another machine could
// reach is refused at load rather than bound.
func TestLoadPprofListen(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string
		ok    bool
	}{
		{value: "", want: "", ok: true},
		{value: "off", want: "", ok: true},
		{value: " OFF ", want: "", ok: true},
		{value: "127.0.0.1:6060", want: "127.0.0.1:6060", ok: true},
		{value: "127.0.0.2:6060", want: "127.0.0.2:6060", ok: true},
		{value: "[::1]:6060", want: "[::1]:6060", ok: true},
		{value: "localhost:6060", want: "localhost:6060", ok: true},
		{value: "127.0.0.1:0", want: "127.0.0.1:0", ok: true},
		{value: ":6060"},
		{value: "0.0.0.0:6060"},
		{value: "[::]:6060"},
		{value: "192.168.1.10:6060"},
		{value: "example.com:6060"},
		{value: "127.0.0.1"},
		{value: "127.0.0.1:"},
		{value: "127.0.0.1:http"},
		{value: "127.0.0.1:70000"},
		{value: "http://127.0.0.1:6060"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			clearConfigEnv(t)
			if tc.value != "" {
				t.Setenv("DISCOBOX_PPROF_LISTEN", tc.value)
			}
			cfg, err := Load()
			if !tc.ok {
				if err == nil {
					t.Fatalf("Load() accepted DISCOBOX_PPROF_LISTEN=%q as %q", tc.value, cfg.PprofListen)
				}
				if !strings.Contains(err.Error(), "pprofListen") {
					t.Fatalf("Load() error = %v, want it to name pprofListen", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.PprofListen != tc.want {
				t.Fatalf("PprofListen = %q, want %q", cfg.PprofListen, tc.want)
			}
		})
	}
}

// The token file defaults into the state directory, follows it when it moves,
// and can be named outright. Named empty, it takes the default rather than
// leaving the token nowhere to go.
func TestLoadPprofTokenFile(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_STATE_DIR", "/tmp/discobox/state")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if want := filepath.Join("/tmp/discobox/state", PprofTokenFileName); cfg.PprofTokenFile != want {
		t.Fatalf("PprofTokenFile = %q, want %q", cfg.PprofTokenFile, want)
	}

	clearConfigEnv(t)
	t.Setenv("DISCOBOX_PPROF_TOKEN_FILE", "/tmp/elsewhere/pprof.token")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.PprofTokenFile != "/tmp/elsewhere/pprof.token" {
		t.Fatalf("PprofTokenFile = %q, want the configured file", cfg.PprofTokenFile)
	}

	dir := t.TempDir()
	file := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(file, []byte("stateDir: /tmp/discobox/state\npprofTokenFile: \"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, setEmpty := range []func(){
		func() { t.Setenv("DISCOBOX_PPROF_TOKEN_FILE", " ") },
		func() { t.Setenv(ConfigFileVar, file) },
	} {
		clearConfigEnv(t)
		t.Setenv("DISCOBOX_STATE_DIR", "/tmp/discobox/state")
		setEmpty()
		if cfg, err = Load(); err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if want := filepath.Join("/tmp/discobox/state", PprofTokenFileName); cfg.PprofTokenFile != want {
			t.Fatalf("PprofTokenFile = %q, want the default %q when written empty", cfg.PprofTokenFile, want)
		}
	}
}

// Only the default SQLite file is in the data directory, where the key files
// were; any other DSN, a SQLite file elsewhere included, is not.
func TestDatabaseInDataDir(t *testing.T) {
	dataDir := t.TempDir()
	for _, tc := range []struct {
		dsn  string
		want bool
	}{
		{defaultDatabaseDSN(dataDir), true},
		{"sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"), false},
		{"postgres://discobox@db.internal:5432/discobox", false},
	} {
		cfg := Config{DataDir: dataDir, DatabaseDSN: tc.dsn}
		if got := cfg.DatabaseInDataDir(); got != tc.want {
			t.Errorf("DatabaseInDataDir() with %s = %v, want %v", tc.dsn, got, tc.want)
		}
	}
}

func TestContainerConfiguration(t *testing.T) {
	clearConfigEnv(t)
	path, err := filepath.Abs("../../container/server.yaml")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(ConfigFileVar, path)
	t.Setenv("DATABASE_DSN", testDatabaseDSN)
	t.Setenv("DISCOBOX_ENCRYPTION_GCPKMS_KEY", "projects/test/locations/global/keyRings/test/cryptoKeys/test")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseDriver != gormdb.DriverPostgres || cfg.Encryption.Provider != EncryptionGCPKMS {
		t.Fatal("container must default to PostgreSQL and GCP KMS")
	}
	if cfg.InstallDefaultProvider || !cfg.AuthRequired {
		t.Fatal("container must require authentication and skip local provider installation")
	}
	if !reflect.DeepEqual(cfg.Listen, []string{"unix:///run/discobox/server.sock", "iroh://"}) {
		t.Fatalf("container listeners: %v", cfg.Listen)
	}
	binds, err := cfg.Iroh.BindAddrPorts()
	if err != nil || len(binds) != 1 || binds[0].String() != "0.0.0.0:18081" {
		t.Fatalf("container binds: %v, %v", binds, err)
	}
	t.Setenv("DISCOBOX_INSTALL_DEFAULT_PROVIDER", "true")
	t.Setenv("DISCOBOX_IROH_BIND_ADDRS", "127.0.0.1:18082,[::1]:18083")
	cfg, err = Load()
	if err != nil || !cfg.InstallDefaultProvider {
		t.Fatalf("environment overrides: %v", err)
	}
	binds, err = cfg.Iroh.BindAddrPorts()
	if err != nil || len(binds) != 2 || binds[1].String() != "[::1]:18083" {
		t.Fatalf("environment binds: %v, %v", binds, err)
	}
}
