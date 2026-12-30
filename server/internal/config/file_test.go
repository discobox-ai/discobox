package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adrg/xdg"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/controlplane"
	"github.com/discobox-ai/discobox/pkg/endpoint"
)

// writeConfigFile writes a configuration file and points Load at it.
func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	t.Setenv(ConfigFileVar, path)
	return path
}

func TestFileConfiguresTheServer(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, `
port: 9999
dataDir: /srv/discobox
dispatcherPollInterval: 5s
sandboxReconcileJobConcurrency: 9
sandboxPowerReconcileJobConcurrency: 7
iroh:
  relayUrls:
    - https://relay.one.example
    - https://relay.two.example
`)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Port != 9999 {
		t.Fatalf("Port = %d, want 9999", cfg.Port)
	}
	if cfg.DataDir != "/srv/discobox" {
		t.Fatalf("DataDir = %q, want /srv/discobox", cfg.DataDir)
	}
	if cfg.DispatcherPollInterval != 5*time.Second {
		t.Fatalf("DispatcherPollInterval = %s, want 5s", cfg.DispatcherPollInterval)
	}
	if cfg.SandboxReconcileJobConcurrency != 9 {
		t.Fatalf("SandboxReconcileJobConcurrency = %d, want 9", cfg.SandboxReconcileJobConcurrency)
	}
	if cfg.SandboxPowerReconcileJobConcurrency != 7 {
		t.Fatalf("SandboxPowerReconcileJobConcurrency = %d, want 7", cfg.SandboxPowerReconcileJobConcurrency)
	}
	want := []string{"https://relay.one.example", "https://relay.two.example"}
	if !reflect.DeepEqual(cfg.Iroh.RelayURLs, want) {
		t.Fatalf("Iroh.RelayURLs = %v, want %v", cfg.Iroh.RelayURLs, want)
	}
	// A setting the file did not mention still gets its default.
	if cfg.DatabaseDSN != defaultDatabaseDSN("/srv/discobox") {
		t.Fatalf("DatabaseDSN = %q, want the default derived from dataDir", cfg.DatabaseDSN)
	}
}

// The environment wins, which is what keeps an existing container or systemd
// unit configuring the server exactly as it did before (ADR 0096 §4, configuration file).
func TestEnvironmentOverridesTheFile(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "dataDir: /from/file\nport: 1111\n")
	t.Setenv("DISCOBOX_DATA_DIR", "/from/env")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DataDir != "/from/env" {
		t.Fatalf("DataDir = %q, want the environment to win", cfg.DataDir)
	}
	// The file still supplies what the environment did not.
	if cfg.Port != 1111 {
		t.Fatalf("Port = %d, want 1111 from the file", cfg.Port)
	}
}

// The reason the file earns its place over the environment: a key nothing
// defines is a failure that names it, rather than a silent default
// (ADR 0096 §3, configuration file).
func TestUnknownKeyFailsAndNamesItself(t *testing.T) {
	clearConfigEnv(t)
	path := writeConfigFile(t, "dataDirr: /typo\n")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() accepted a key nothing defines")
	}
	if !strings.Contains(err.Error(), "dataDirr") {
		t.Fatalf("error %q does not name the offending key", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("error %q does not name the file", err)
	}
}

// A server that has never seen this file keeps working, which is the whole
// compatibility story.
//
// That is about the *default* path being absent. A path the operator named and
// got wrong is a different thing; see TestNamedConfigFileMustExist.
func TestMissingFileIsNotAnError(t *testing.T) {
	clearConfigEnv(t)
	useTempConfigHome(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v with no file, want the environment alone to configure a server", err)
	}
	if cfg.Port != controlplane.DefaultPort {
		t.Fatalf("Port = %d, want the default", cfg.Port)
	}
}

// A file the operator wrote and this server cannot parse is a failure, not
// something to shrug at: it means their intent is not being applied.
func TestUnparsableFileFails(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "port: [this is not a port\n")

	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a file it could not parse")
	}
}

// A retention set to zero is not the same as a retention nobody set: the first
// purges on sight, the second means the package default stands.
func TestZeroRetentionInTheFileIsRejected(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "archiveRetention: 0s\n")

	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted archiveRetention: 0s")
	}

	clearConfigEnv(t)
	writeConfigFile(t, "dataDir: /srv/discobox\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ArchiveRetention != 0 {
		t.Fatalf("ArchiveRetention = %s, want 0 when nobody set it", cfg.ArchiveRetention)
	}
}

// The settings the packages that use them would otherwise read themselves are
// ordinary fields, which is what makes "all valid configuration is in the file"
// true (ADR 0096 §5, configuration file).
func TestFileCarriesTheSettingsPackagesUsedToReadThemselves(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, `
archiveRetention: 15m
imageRetention: 2h
dockerSandboxBaseImage: base:test
wslcCommand: C:\wslc.exe
devImageSync: false
`)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ArchiveRetention != 15*time.Minute {
		t.Fatalf("ArchiveRetention = %s, want 15m", cfg.ArchiveRetention)
	}
	if cfg.ImageRetention != 2*time.Hour {
		t.Fatalf("ImageRetention = %s, want 2h", cfg.ImageRetention)
	}
	if cfg.DockerSandboxBaseImage != "base:test" {
		t.Fatalf("DockerSandboxBaseImage = %q, want base:test", cfg.DockerSandboxBaseImage)
	}
	if cfg.WSLCCommand != `C:\wslc.exe` {
		t.Fatalf("WSLCCommand = %q", cfg.WSLCCommand)
	}
}

// The OpenTelemetry variables keep their specified spellings — exporter names
// and a count of milliseconds — while the file spells them the way every other
// setting here is spelled.
func TestOpenTelemetrySettingsKeepTheirSpecifiedSpelling(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "otelMetricsEnabled: true\notelMetricExportInterval: 30s\notelTracesEnabled: true\notelLogsEnabled: true\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.OTelMetricsEnabled || cfg.OTelMetricExportInterval != 30*time.Second || !cfg.OTelTracesEnabled || !cfg.OTelLogsEnabled {
		t.Fatalf("from the file: metrics=%v interval=%s traces=%v logs=%v", cfg.OTelMetricsEnabled, cfg.OTelMetricExportInterval, cfg.OTelTracesEnabled, cfg.OTelLogsEnabled)
	}

	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "5000")
	// The environment wins over the file: an exporter other than otlp turns
	// export off.
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_LOGS_EXPORTER", "none")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.OTelMetricsEnabled || cfg.OTelMetricExportInterval != 5*time.Second || cfg.OTelTracesEnabled || cfg.OTelLogsEnabled {
		t.Fatalf("from the environment: metrics=%v interval=%s traces=%v logs=%v", cfg.OTelMetricsEnabled, cfg.OTelMetricExportInterval, cfg.OTelTracesEnabled, cfg.OTelLogsEnabled)
	}
}

// logOutput otlp with log export off would leave the server logging nowhere,
// so it is refused; both, the default, is the console alone then.
func TestLogOutputOTLPNeedsLogExport(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "logOutput: otlp\n")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "otelLogsEnabled") {
		t.Fatalf("logOutput otlp with export off: Load() error = %v, want one naming otelLogsEnabled", err)
	}
	t.Setenv("OTEL_LOGS_EXPORTER", "otlp")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("logOutput otlp with OTEL_LOGS_EXPORTER=otlp: Load() error = %v", err)
	}
	if !cfg.OTelLogsEnabled || cfg.LogOutput != LogOutputOTLP {
		t.Fatalf("logs=%v output=%q, want true otlp", cfg.OTelLogsEnabled, cfg.LogOutput)
	}

	writeConfigFile(t, "logOutput: file\n")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "logOutput") {
		t.Fatalf("logOutput file: Load() error = %v, want one naming logOutput", err)
	}
}

// The port default lives in a struct tag, where a reader of the schema can see
// it. This is what stops it drifting from the constant it is meant to be.
func TestPortDefaultTagMatchesTheConstant(t *testing.T) {
	field, ok := reflect.TypeOf(Config{}).FieldByName("Port")
	if !ok {
		t.Fatal("Config has no Port field")
	}
	if got := field.Tag.Get("default"); got != strconv.Itoa(controlplane.DefaultPort) {
		t.Fatalf("port default tag = %q, want %d", got, controlplane.DefaultPort)
	}
}

// A named path that does not exist is a misconfiguration, not a default.
//
// It is the one setting no schema can check — it is what finds the schema — so
// silently starting on defaults there is exactly the failure ADR 0096 §3 (configuration file) is
// written against. A missing file at the *default* path stays fine: that is
// the ordinary case of a server configured entirely by environment.
func TestNamedConfigFileMustExist(t *testing.T) {
	clearConfigEnv(t)
	missing := filepath.Join(t.TempDir(), "typo.yaml")
	t.Setenv(ConfigFileVar, missing)

	_, err := Load()
	if err == nil {
		t.Fatal("Load() accepted a DISCOBOX_CONFIG_FILE naming a file that does not exist")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("error %q does not name the path", err)
	}

	// The default path being absent is still not an error.
	clearConfigEnv(t)
	useTempConfigHome(t)
	if _, err := Load(); err != nil {
		t.Fatalf("Load() with no file at the default path: %v", err)
	}
}

// useTempConfigHome points the default configuration path at a temp directory,
// and is the only safe way to test what happens when there is no file.
//
// t.Setenv("XDG_CONFIG_HOME", …) alone does nothing: adrg/xdg resolves its
// directories once in init() and caches them, so ConfigFilePath keeps naming
// the developer's real ~/.config/discobox/server.yaml — a test asserting
// "there is no file" would quietly read theirs. CI never sees it, because a
// fresh checkout has no such file. Same pattern as internal/hostid's tests.
func useTempConfigHome(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	os.Unsetenv(ConfigFileVar)
	xdg.Reload()
	t.Cleanup(xdg.Reload)
}

// Load says which file it looked for and whether it read one, which is what
// lets a server print where its configuration comes from.
func TestLoadReportsTheConfigFile(t *testing.T) {
	clearConfigEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigFile != "" || cfg.ConfigFileRead {
		t.Fatalf("with %s empty, ConfigFile = %q read = %v, want nothing looked for", ConfigFileVar, cfg.ConfigFile, cfg.ConfigFileRead)
	}

	path := writeConfigFile(t, "port: 9999\n")
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigFile != path || !cfg.ConfigFileRead {
		t.Fatalf("ConfigFile = %q read = %v, want %q read", cfg.ConfigFile, cfg.ConfigFileRead, path)
	}

	clearConfigEnv(t)
	useTempConfigHome(t)
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigFile != ConfigFilePath() || cfg.ConfigFileRead {
		t.Fatalf("ConfigFile = %q read = %v, want %q not read", cfg.ConfigFile, cfg.ConfigFileRead, ConfigFilePath())
	}
}

// The reference beside a missing file is the current one, whatever an older
// server left there, and it is written into a directory nothing has created
// yet — which on a fresh machine is every time.
func TestRefreshExampleReplacesAStaleReference(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "not-yet", "server.yaml")
	want, err := ExampleYAML()
	if err != nil {
		t.Fatal(err)
	}

	path, err := RefreshExample(configFile)
	if err != nil {
		t.Fatalf("RefreshExample: %v", err)
	}
	if path != filepath.Join(filepath.Dir(configFile), ExampleFileName) {
		t.Fatalf("wrote %s, want %s beside %s", path, ExampleFileName, configFile)
	}
	if err := os.WriteFile(path, []byte("# from an older server\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshExample(configFile); err != nil {
		t.Fatalf("RefreshExample over a stale reference: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("the reference was not replaced with the current one")
	}
	if _, err := os.Stat(configFile); !os.IsNotExist(err) {
		t.Fatalf("RefreshExample created the configuration file itself: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(configFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("directory holds %d entries, want only the reference", len(entries))
	}
}

// OIDC issuers are database records, so config loading defers the admission
// check to server startup.
func TestAuthRequiredCanUseDatabaseOIDCIssuer(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "authRequired: true\n")
	if cfg, err := Load(); err != nil || !cfg.AuthRequired {
		t.Fatalf("Load() = %v, %v; want authRequired on", cfg, err)
	}

	clearConfigEnv(t)
	local, err := endpoint.Parse(endpoint.DefaultEndpoint())
	if err != nil {
		t.Fatalf("Parse(DefaultEndpoint()) error = %v", err)
	}
	writeConfigFile(t, "authRequired: true\nlisten: ['"+local.Scheme+"://', 'iroh://']\n")
	if cfg, err := Load(); err != nil || !cfg.AuthRequired {
		t.Fatalf("Load() with an iroh endpoint = %v, %v; want authRequired on", cfg, err)
	}
}

// server.yaml's defaultSandboxImage and its digest are retired (ADR
// 26-10-16-423 §10): no discobox runs an image of its own any more, so for
// one release a file that sets them still loads, with a warning for each, and
// what they name is never used.
func TestRetiredSandboxImageKeysAreIgnoredWithAWarning(t *testing.T) {
	const image = "ghcr.io/discobox-ai/discobox-sandbox-agent:v0.8.0"
	digest := "sha256:" + strings.Repeat("a", 64)
	clearConfigEnv(t)
	writeConfigFile(t, "defaultSandboxImage: "+image+"\ndefaultSandboxImageDigest: "+digest+"\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.PlatformBundle != harness.PlatformBundleRef() {
		t.Fatalf("PlatformBundle = %q, want this build's: the retired key names a runnable image, never a bundle", cfg.PlatformBundle)
	}
	if len(cfg.Warnings) != 2 || !strings.Contains(cfg.Warnings[0], "defaultSandboxImage is retired") || !strings.Contains(cfg.Warnings[0], "ignored") || !strings.Contains(cfg.Warnings[0], "platformBundle") || !strings.Contains(cfg.Warnings[1], "defaultSandboxImageDigest is retired") {
		t.Fatalf("Warnings = %q, want one for each retired key", cfg.Warnings)
	}
}

// server.yaml's dockerPoolImage is retired (ADR 26-10-24-953 §2): a pool's
// container runs the sandbox base image, so for one release a file that sets
// it still loads, with a warning, and what it names is never used.
func TestRetiredDockerPoolImageIsIgnoredWithAWarning(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "dockerPoolImage: ghcr.io/discobox-ai/discobox-pool-agent:v0.8.0\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DockerSandboxBaseImage != "" {
		t.Fatalf("DockerSandboxBaseImage = %q, want unset: the retired key names a pool-agent image, never the base", cfg.DockerSandboxBaseImage)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "dockerPoolImage is retired") || !strings.Contains(cfg.Warnings[0], "dockerSandboxBaseImage") {
		t.Fatalf("Warnings = %q, want one for the retired key", cfg.Warnings)
	}
}

// server.yaml's discobotPublicKey is retired (ADR 26-12-29-690 §3): nothing
// accepts a Discobot assertion, so for one release a file that sets it still
// loads, with a warning. The value is never parsed, so a malformed key does
// not stop the server, and its old variable is not read at all.
func TestRetiredDiscobotPublicKeyIsIgnoredWithAWarning(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DISCOBOX_DISCOBOT_PUBLIC_KEY", "from the environment")
	writeConfigFile(t, "discobotPublicKey: not a key\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.RetiredDiscobotPublicKey != "not a key" {
		t.Fatalf("RetiredDiscobotPublicKey = %q, want the file's: the variable is not read", cfg.RetiredDiscobotPublicKey)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "discobotPublicKey is retired") || !strings.Contains(cfg.Warnings[0], "authRequired") {
		t.Fatalf("Warnings = %q, want one for the retired key", cfg.Warnings)
	}
}

// server.yaml's overlayDir is retired (ADR 26-11-01-122): no harness is a
// manifest file any more, so for one release a file that sets it still loads,
// with a warning, rather than failing on a key the decoder does not know.
func TestRetiredOverlayDirIsIgnoredWithAWarning(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "overlayDir: /var/cache/discobox/overlays\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "overlayDir is retired") {
		t.Fatalf("Warnings = %q, want one for the retired key", cfg.Warnings)
	}
}

// server.yaml's judging keys are retired (ADR 26-10-27-880): nothing judges
// credential use, so for one release a file that sets them still loads, with
// a warning for each, and none of them means anything.
func TestRetiredJudgeKeysAreIgnoredWithAWarning(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "judgeCommands: true\njudgeCredentials: false\njudgeBackend: jev\njevApiKey: ts-key\njevModel: jev-1.13.0\njevUnsure: refuse\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.Warnings) != 6 {
		t.Fatalf("Warnings = %q, want one for each retired key", cfg.Warnings)
	}
	for i, key := range []string{"judgeCommands", "judgeCredentials", "judgeBackend", "jevApiKey", "jevModel", "jevUnsure"} {
		if !strings.Contains(cfg.Warnings[i], key+" is retired") {
			t.Fatalf("Warnings = %q, want %s retired", cfg.Warnings, key)
		}
	}
}

func TestInstallDefaultProviderCanBeTurnedOff(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, `
installDefaultProvider: false
`)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want installDefaultProvider accepted", err)
	}
	if cfg.InstallDefaultProvider {
		t.Fatal("InstallDefaultProvider = true, want false")
	}
}

// A server configured by neither its file nor its environment installs this
// host's default provider, as every server did before the setting existed;
// the environment turns it off over a file that turns it on.
func TestInstallDefaultProviderDefaultsOnAndTheEnvironmentTurnsItOff(t *testing.T) {
	clearConfigEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.InstallDefaultProvider {
		t.Fatal("InstallDefaultProvider = false with nothing configured, want true")
	}

	writeConfigFile(t, "installDefaultProvider: true\n")
	t.Setenv("DISCOBOX_INSTALL_DEFAULT_PROVIDER", "false")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.InstallDefaultProvider {
		t.Fatal("InstallDefaultProvider = true with DISCOBOX_INSTALL_DEFAULT_PROVIDER=false, want false")
	}
}

// A control plane in a container is reached on the one UDP port its runtime
// publishes, so iroh.bindAddrs names the sockets the endpoint binds exactly,
// and an address iroh could not bind as given is refused when the
// configuration loads rather than when the endpoint starts.
func TestIrohBindAddrsNameTheSocketsToBind(t *testing.T) {
	clearConfigEnv(t)
	writeConfigFile(t, "iroh:\n  bindAddrs: ['0.0.0.0:18081', '[::]:18081']\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := []string{"0.0.0.0:18081", "[::]:18081"}
	if !reflect.DeepEqual(cfg.Iroh.BindAddrs, want) {
		t.Fatalf("Iroh.BindAddrs = %v, want %v", cfg.Iroh.BindAddrs, want)
	}

	clearConfigEnv(t)
	writeConfigFile(t, "")
	t.Setenv("DISCOBOX_IROH_BIND_ADDRS", "0.0.0.0:18081,[::]:18081")
	if cfg, err := Load(); err != nil || !reflect.DeepEqual(cfg.Iroh.BindAddrs, want) {
		t.Fatalf("Load() from the environment = %v, %v; want %v", cfg, err, want)
	}

	for _, bad := range []string{"0.0.0.0:0", "224.0.0.1:18081", "[fe80::1%eth0]:18081", "[fe80::1]:18081", "::1:18081"} {
		clearConfigEnv(t)
		writeConfigFile(t, "iroh:\n  bindAddrs: ['"+bad+"']\n")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "iroh.bindAddrs") {
			t.Errorf("Load() with bindAddrs %q error = %v, want one naming iroh.bindAddrs", bad, err)
		}
	}
}
