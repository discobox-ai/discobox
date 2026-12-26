// Package docker registers the "docker" provider type: pools run as
// containers on the local Docker daemon. It provides the local VM driver for
// the shared dockerworker engine — VM CRUD is a no-op because the host is the
// "VM" — plus a runtime drift watcher over the shared daemon.
package docker

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/discobox-ai/discobox/pkg/controlplane"
	"github.com/discobox-ai/discobox/pkg/goroutinedump"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport/carrierhub"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

const (
	ProviderType      = "docker"
	defaultAgentPort  = 3002
	dockerHostGateway = "host.docker.internal"
	dockerSocketPath  = "/var/run/docker.sock"
	labelProviderType = "discobox.provider_type"
)

// DefaultAgentPort returns the default pool-agent port exposed by Docker pools.
func DefaultAgentPort() int { return defaultAgentPort }

// Config is the persisted provider instance configuration.
type Config struct {
	poolruntime.PoolPolicy

	ControlPlaneURL  string                   `json:"controlPlaneUrl,omitempty"`
	Host             string                   `json:"host,omitempty"`
	SandboxBaseImage string                   `json:"sandboxBaseImage,omitempty"`
	Network          string                   `json:"network,omitempty"`
	AgentPort        int                      `json:"agentPort,omitempty"`
	Privileged       *bool                    `json:"privileged,omitempty"`
	CgroupNSMode     string                   `json:"cgroupNsMode,omitempty"`
	DockerSocket     string                   `json:"bindDockerSocket,omitempty"`
	HostMounts       []dockerworker.HostMount `json:"hostMounts,omitempty"`
}

// HostMount aliases the engine host mount type for provider configuration.
type HostMount = dockerworker.HostMount

func Decode(data []byte) (Config, error) {
	return poolruntime.DecodeConfig[Config](data, ProviderType)
}

func Validate(data json.RawMessage, strict bool) error {
	if strict {
		if err := poolruntime.CheckConfigFields[Config](data, ProviderType); err != nil {
			return err
		}
	}
	_, err := Decode(data)
	return err
}

// FactoryWithPoolManager makes the docker provider's instances. hub is the
// server's carrier hub, which a pool with no controlPlaneUrl is reached
// through, whatever its daemon (ADR 26-12-02-625 §1). members leases each
// pool's channel to one of the servers sharing the database.
func FactoryWithPoolManager(poolManager poolruntime.PoolManager, imageSync *dockerworker.DevelopmentImageSynchronizer, hub *carrierhub.Hub, members *cluster.Member, stallDumps *goroutinedump.Writer, serverDefaults dockerworker.ServerDefaults) sandbox.ProviderFactory {
	return func(ctx context.Context, instance *model.SandboxProviderInstance) (sandbox.Provider, error) {
		return newFromInstance(ctx, instance, poolManager, imageSync, hub, members, stallDumps, serverDefaults)
	}
}

func newFromInstance(ctx context.Context, instance *model.SandboxProviderInstance, poolManager poolruntime.PoolManager, imageSync *dockerworker.DevelopmentImageSynchronizer, hub *carrierhub.Hub, members *cluster.Member, stallDumps *goroutinedump.Writer, serverDefaults dockerworker.ServerDefaults) (sandbox.Provider, error) {
	cfg, err := Decode(instance.Config)
	if err != nil {
		return nil, err
	}
	streams, err := poolruntime.ControlPlaneStreams(ProviderType, cfg.ControlPlaneURL, hub)
	if err != nil {
		return nil, err
	}
	driver, err := NewLocalDriver(ctx, cfg.Host, effectiveAgentPort(cfg.AgentPort))
	if err != nil {
		return nil, err
	}
	engineCfg := engineConfig(cfg, serverDefaults)
	engineCfg.DevelopmentImageSync = imageSync
	engineCfg.ProgressReporter = sandbox.PoolProgressReporterFor(poolManager)
	engine, err := dockerworker.New(engineCfg, driver)
	if err != nil {
		_ = driver.Close()
		return nil, err
	}
	if err := startBackgroundWatchers(driver, engine, poolManager, instance); err != nil {
		_ = engine.Close()
		return nil, err
	}
	return poolruntime.New(engine, Definition(), poolManager, streams, members, stallDumps), nil
}

// daemonIsLocal reports whether the Docker daemon at daemonHost runs on this
// machine, which decides whether this process can read the daemon's journal.
//
// Only socket transports qualify. A socket means the daemon is on this machine,
// including Docker Desktop, which shares host paths into its VM transparently.
// ssh:// and remote tcp:// daemons cannot see these files at all, and a
// tcp://localhost daemon may be forwarded anywhere, so none of them qualify.
//
// The rule itself is the engine's, because the image store asks the same
// question of the same hosts (ADR 0113 §4) and two answers would eventually
// disagree.
func daemonIsLocal(daemonHost string) bool {
	return dockerworker.DaemonLocalityForHost(daemonHost) == dockerworker.DaemonOnThisMachine
}

// poolEngineConfig is shared by serving and offline teardown so both
// engines agree on daemon lifetime, image selection and storage layout.
func poolEngineConfig(cfg Config, serverDefaults dockerworker.ServerDefaults) dockerworker.Config {
	return dockerworker.Config{
		ControlPlaneURL:     strings.TrimSpace(cfg.ControlPlaneURL),
		SandboxBaseImage:    dockerworker.EffectiveSandboxBaseImage(cfg.SandboxBaseImage, serverDefaults),
		ImageRetention:      serverDefaults.ImageRetention,
		ImageCache:          serverDefaults.ImageCache,
		Network:             cfg.Network,
		AgentPort:           effectiveAgentPort(cfg.AgentPort),
		Privileged:          cfg.Privileged,
		CgroupNSMode:        cfg.CgroupNSMode,
		DockerSocket:        cfg.DockerSocket,
		HostMounts:          cfg.HostMounts,
		Labels:              map[string]string{labelProviderType: ProviderType},
		ProxyAuditRetention: cfg.ProxyAuditRetention.Value(),
		AuditSpoolBudget:    cfg.AuditSpoolBudget,
		SandboxIdleTimeout:  cfg.SandboxIdleTimeout.Value(),
	}
}

// engineConfig maps the docker provider configuration to the shared engine
// configuration. A pool with no controlPlaneUrl reaches its control plane over
// the channel the server holds to it (ADR 26-12-02-625 §1), so the engine is
// given no URL and the pool's bootstrap names the agent's own socket; nothing
// from the host is bound for that transport (§2).
func engineConfig(cfg Config, serverDefaults dockerworker.ServerDefaults) dockerworker.Config {
	engineCfg := poolEngineConfig(cfg, serverDefaults)
	if controlPlaneURLUsesHostGateway(engineCfg.ControlPlaneURL) {
		engineCfg.ExtraHosts = []string{dockerHostGateway + ":host-gateway"}
	}
	return engineCfg
}

func effectiveAgentPort(agentPort int) int {
	if agentPort <= 0 {
		return defaultAgentPort
	}
	return agentPort
}

func controlPlaneURLUsesHostGateway(value string) bool {
	return strings.Contains(value, "://"+dockerHostGateway) || strings.HasPrefix(value, dockerHostGateway+":")
}

// Definition describes the Docker provider for provider catalogs.
func Definition() sandbox.ProviderDefinition {
	return sandbox.ProviderDefinition{
		Name:        "Docker",
		Icon:        "docker",
		Description: "Runs each pool as a VM-style Docker container with systemd as PID 1.",
		// Each box is a container its pool agent limits to its size.
		SizeFields:       dockerworker.SizeFields(),
		RunsOnServerHost: true,
		ConfigFields: append([]sandbox.ProviderConfigField{
			{Key: "controlPlaneUrl", Label: "Control Plane URL", Type: "string", Placeholder: controlplane.DefaultURL(dockerHostGateway, controlplane.DefaultPort), Advanced: true},
			{Key: "host", Label: "Docker Host", Type: "string", Advanced: true},
			{Key: "sandboxBaseImage", Label: "Sandbox Base Image", Type: "string", Placeholder: dockerworker.DefaultSandboxBaseImage, Description: "Sandbox base image that every sandbox runs with its platform delivered, and the pool's own container runs provisioned as a pool.", Advanced: true},
			{Key: "network", Label: "Docker Network", Type: "string", Advanced: true},
			{Key: "privileged", Label: "Privileged", Type: "boolean", Advanced: true},
			{Key: "cgroupNsMode", Label: "Cgroup Namespace", Type: "string", Advanced: true},
			{Key: "bindDockerSocket", Label: "Bind Docker Socket", Type: "string", Placeholder: dockerSocketPath, Advanced: true},
			{Key: "agentPort", Label: "Harness Port", Type: "number", Placeholder: strconv.Itoa(defaultAgentPort), Advanced: true},
		}, poolruntime.PoolPolicyConfigFields()...),
	}
}
