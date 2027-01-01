package docker

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

func TestDefinitionIncludesWorkerConfig(t *testing.T) {
	def := Definition()
	if def.Name != "Docker" {
		t.Fatalf("name = %q", def.Name)
	}
	keys := map[string]bool{}
	var controlPlaneRequired, controlPlaneAdvanced bool
	for _, field := range def.ConfigFields {
		keys[field.Key] = true
		if field.Key == "controlPlaneUrl" {
			controlPlaneRequired = field.Required
			controlPlaneAdvanced = field.Advanced
		}
	}
	for _, key := range []string{"controlPlaneUrl", "sandboxBaseImage", "privileged"} {
		if !keys[key] {
			t.Fatalf("definition missing config key %q", key)
		}
	}
	if controlPlaneRequired {
		t.Fatalf("controlPlaneUrl is required, want optional")
	}
	if !controlPlaneAdvanced {
		t.Fatalf("controlPlaneUrl advanced = false, want true")
	}
}

func engineConfigFor(t *testing.T, cfg Config) dockerworker.Config {
	t.Helper()
	return engineConfig(cfg, dockerworker.ServerDefaults{})
}

// A pool with no controlPlaneUrl reaches its control plane over the channel
// the server holds to it (ADR 26-12-02-625 §1): the engine is given no URL, so
// the pool's bootstrap names the agent's own socket, and nothing from the host
// is bound for the transport (§2). A bind of the server socket's directory is
// what left a root-owned runtime directory behind after a WSL restart (#1544).
func TestEngineConfigWithoutControlPlaneURLBindsNothingForTransport(t *testing.T) {
	cfg := engineConfigFor(t, Config{})

	if cfg.ControlPlaneURL != "" {
		t.Fatalf("control plane url = %q, want none: the pool is reached over the channel", cfg.ControlPlaneURL)
	}
	if cfg.RelaySocketDir != "" {
		t.Fatalf("relay socket dir = %q, want no host directory bound for the control plane", cfg.RelaySocketDir)
	}
	if len(cfg.ExtraHosts) != 0 {
		t.Fatalf("extra hosts = %#v, want none without a configured URL", cfg.ExtraHosts)
	}
}

func TestEngineConfigPreservesConfiguredControlPlaneURL(t *testing.T) {
	cfg := engineConfigFor(t, Config{ControlPlaneURL: "http://control.example"})

	if cfg.ControlPlaneURL != "http://control.example" {
		t.Fatalf("control plane url = %q", cfg.ControlPlaneURL)
	}
	if cfg.RelaySocketDir != "" {
		t.Fatalf("relay socket dir = %q, want none for a configured URL", cfg.RelaySocketDir)
	}
	if len(cfg.ExtraHosts) != 0 {
		t.Fatalf("extra hosts = %#v, want none for configured URL", cfg.ExtraHosts)
	}
}

// A configured URL through the Docker host gateway needs the alias mapped.
func TestEngineConfigMapsHostGatewayForAConfiguredGatewayURL(t *testing.T) {
	cfg := engineConfigFor(t, Config{ControlPlaneURL: "http://host.docker.internal:9090"})

	if len(cfg.ExtraHosts) != 1 || cfg.ExtraHosts[0] != "host.docker.internal:host-gateway" {
		t.Fatalf("extra hosts = %#v, want host gateway mapping", cfg.ExtraHosts)
	}
}

func TestEngineConfigDoesNotPublishAgentPortPublicly(t *testing.T) {
	cfg := engineConfigFor(t, Config{})
	if cfg.PublicAgentPort {
		t.Fatalf("public harness port = true, want loopback publishing for local workers")
	}
}

// TestProviderConfigFieldsAffectWorkerConfigRevision ensures every persisted
// provider config field either changes the engine config revision (so
// pool-agent containers get recreated) or is explicitly excluded.
func TestProviderConfigFieldsAffectWorkerConfigRevision(t *testing.T) {
	falseValue := false
	base := Config{ControlPlaneURL: "http://control.example", SandboxBaseImage: "worker-image"}
	excludedFields := map[string]string{
		"host":              "Docker daemon connection does not change worker container config",
		"poolSize":          "worker pool sizing does not change worker container config",
		"minWorkers":        "worker pool sizing does not change worker container config",
		"maxWorkers":        "worker pool sizing does not change worker container config",
		"minHealthyWorkers": "worker pool sizing does not change worker container config",
	}
	mutators := map[string]func(*Config){
		"controlPlaneUrl":  func(cfg *Config) { cfg.ControlPlaneURL = "http://other-control.example" },
		"sandboxBaseImage": func(cfg *Config) { cfg.SandboxBaseImage = "other-worker-image" },
		"network":          func(cfg *Config) { cfg.Network = "discobox-net" },
		"agentPort":        func(cfg *Config) { cfg.AgentPort = 3902 },
		"privileged":       func(cfg *Config) { cfg.Privileged = &falseValue },
		"cgroupNsMode":     func(cfg *Config) { cfg.CgroupNSMode = "host" },
		"bindDockerSocket": func(cfg *Config) { cfg.DockerSocket = "/run/user/1000/docker.sock" },
		"hostMounts":       func(cfg *Config) { cfg.HostMounts = []HostMount{{Source: "/home", ReadOnly: true}} },
		// Changing the retention window has to recreate the pool container: the
		// proxy unit reads it from that container's environment at start, so a
		// pool left running would keep sweeping on the old window.
		"proxyAuditRetention": func(cfg *Config) { cfg.ProxyAuditRetention = poolruntime.Duration(96 * time.Hour) },
		// The same for the idle timeout: the pool agent reads it from the
		// container's environment at start and writes it into each sandbox.json
		// it renders, so a pool left running would hand out the old one.
		"sandboxIdleTimeout": func(cfg *Config) { cfg.SandboxIdleTimeout = poolruntime.Duration(2 * time.Minute) },
		// The spool budget too: the proxy unit reads it from the container's
		// environment at start (ADR 26-10-08-698 §5).
		"proxyAuditMaxSize":        func(cfg *Config) { cfg.MaxSize = "20GiB" },
		"proxyAuditMaxPercent":     func(cfg *Config) { cfg.MaxPercent = "10%" },
		"proxyAuditBodyHead":       func(cfg *Config) { cfg.BodyHead = "1MiB" },
		"proxyAuditMaxSandboxSize": func(cfg *Config) { cfg.MaxSandboxSize = "1GiB" },
	}

	for _, field := range configJSONFields(t, reflect.TypeOf(Config{})) {
		if _, excluded := excludedFields[field]; excluded {
			continue
		}
		mutate, ok := mutators[field]
		if !ok {
			t.Fatalf("provider config field %q must affect worker config revision or be explicitly excluded", field)
		}

		cfg := base
		mutate(&cfg)
		if configRevisionFor(t, base) == configRevisionFor(t, cfg) {
			t.Fatalf("provider config field %q did not change worker config revision", field)
		}
	}
}

func configRevisionFor(t *testing.T, cfg Config) string {
	t.Helper()
	engine, err := dockerworker.New(engineConfigFor(t, cfg), &LocalDriver{})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return engine.ConfigRevision()
}

func configJSONFields(t *testing.T, typ reflect.Type) []string {
	t.Helper()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		t.Fatalf("config type kind = %s, want struct", typ.Kind())
	}
	var fields []string
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.Anonymous {
			fields = append(fields, configJSONFields(t, field.Type)...)
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields = append(fields, name)
	}
	return fields
}

// A provider with no controlPlaneUrl is reached over the server's channel, so
// a server that cannot hold one names the setting rather than making pools
// that never register.
func TestFactoryWithoutHubOrControlPlaneURLNamesTheSetting(t *testing.T) {
	_, err := FactoryWithPoolManager(nil, nil, nil, nil, nil, dockerworker.ServerDefaults{})(t.Context(), &model.SandboxProviderInstance{Config: []byte(`{}`)})
	if err == nil || !strings.Contains(err.Error(), "controlPlaneUrl") {
		t.Fatalf("factory error = %v, want it to name controlPlaneUrl", err)
	}
}
