// Package wslc registers the Windows "wslc" provider type: each pool gets one
// dedicated WSL Containers (wslc) VM with its own dockerd, launched through the
// vendored wslcsession library. The shared dockerworker engine still owns the
// pool-agent container and all Docker behavior; this package owns only the
// per-pool VM lifecycle and the two connection leases into it.
//
// wslc absorbs everything libkrun's Rust launcher has to build by hand — the
// kernel, the network, the disks — so this driver is structurally the local
// docker driver: NewSession for VM lifecycle, DialGuest* for the leases. VMs
// are deliberately non-persistent: they die with the discobox-server process.
// Only each pool's /var/lib/docker survives (a VHD under StorageDir), which is
// sufficient because the guest dockerd keeps all image/layer state there.
package wslc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	relay "github.com/discobox-ai/discobox/server/providers/guestrelay"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
	"github.com/discobox-ai/discobox/server/providers/vmsize"
)

const (
	ProviderType = "wslc"

	defaultAgentPort  = 3002
	defaultMaxStgMiB  = 102400 // 100 GiB, dynamically expanding
	labelProviderType = "discobox.provider_type"
)

// Config is the persisted wslc provider configuration.
type Config struct {
	poolruntime.PoolPolicy

	// ControlPlaneURL is the URL the in-guest pool-agent registers with. It
	// defaults to the Unix socket the guest relay serves, so the Windows server
	// never listens on TCP. Left configurable for tests.
	ControlPlaneURL string `json:"controlPlaneUrl,omitempty"`
	// SandboxBaseImage is the sandbox base image the pool preloads.
	SandboxBaseImage string `json:"sandboxBaseImage,omitempty"`
	// StorageDir is the root under which each pool gets a private VHD-backed
	// /var/lib/docker at <StorageDir>/<poolID>. It defaults to a per-user
	// location rather than to wslc's own default, which is RAM-backed tmpfs:
	// that is far too small to build or hold pool images, and the failure it
	// produces ("no space left on device", part-way through an image build) does
	// not point at storage configuration.
	StorageDir    string `json:"storageDir,omitempty"`
	CPUCount      int    `json:"cpuCount,omitempty"`
	MemoryMiB     int    `json:"memoryMiB,omitempty"`
	MaxStorageMiB int64  `json:"maxStorageMiB,omitempty"`
	AgentPort     int    `json:"agentPort,omitempty"`
}

func Decode(data []byte) (Config, error) {
	return poolruntime.DecodeConfig[Config](data, ProviderType)
}

func Validate(data json.RawMessage, strict bool) error {
	if strict {
		if err := poolruntime.CheckConfigFields[Config](data, ProviderType); err != nil {
			return err
		}
	}
	cfg, err := Decode(data)
	if err != nil {
		return err
	}
	if dir := strings.TrimSpace(cfg.StorageDir); dir != "" && !filepath.IsAbs(dir) {
		return fmt.Errorf("wslc storageDir must be an absolute path")
	}
	if cfg.CPUCount < 0 || cfg.MemoryMiB < 0 || cfg.MaxStorageMiB < 0 {
		return fmt.Errorf("wslc sizing values must not be negative")
	}
	if cfg.AgentPort < 0 || cfg.AgentPort > 65535 {
		return fmt.Errorf("wslc agentPort must be between 0 and 65535")
	}
	return nil
}

// FactoryWithPoolManager builds a wslc provider for an instance.
// wslcCommand is the server's override of the WSL Containers program, which
// the provider check looks for (DriverConfig.WSLCCommand).
func FactoryWithPoolManager(poolManager poolruntime.PoolManager, imageSync *dockerworker.DevelopmentImageSynchronizer, streams StreamSink, serverDefaults dockerworker.ServerDefaults, wslcCommand string) sandbox.ProviderFactory {
	return func(ctx context.Context, instance *model.SandboxProviderInstance) (sandbox.Provider, error) {
		return newFromInstance(ctx, instance, poolManager, imageSync, streams, serverDefaults, wslcCommand)
	}
}

func newFromInstance(_ context.Context, instance *model.SandboxProviderInstance, poolManager poolruntime.PoolManager, imageSync *dockerworker.DevelopmentImageSynchronizer, streams StreamSink, serverDefaults dockerworker.ServerDefaults, wslcCommand string) (sandbox.Provider, error) {
	// Every pool needs the guest relay, which is embedded at build time. Fail
	// here, where the message can name the build task, rather than at pool
	// start with a missing-file error from inside a VM.
	if !relay.Available() {
		return nil, relay.ErrNotBuilt
	}
	cfg, err := Decode(instance.Config)
	if err != nil {
		return nil, err
	}
	driver, err := NewDriver(driverConfig(cfg, streams, wslcCommand))
	if err != nil {
		return nil, err
	}
	engine, err := dockerworker.New(engineConfig(cfg, imageSync, sandbox.PoolProgressReporterFor(poolManager), serverDefaults), driver)
	if err != nil {
		_ = driver.Close()
		return nil, err
	}
	return poolruntime.New(engine, Definition(), poolManager, nil, nil, nil), nil
}

// engineConfig renders the pool engine configuration for one provider instance.
// It is separate from newFromInstance so the invariants below can be asserted
// without a VM, a Docker daemon, or a pool manager.
func engineConfig(cfg Config, imageSync *dockerworker.DevelopmentImageSynchronizer, progress sandbox.PoolProgressReporter, serverDefaults dockerworker.ServerDefaults) dockerworker.Config {
	return dockerworker.Config{
		// The agent reaches the control plane over a Unix socket the guest relay
		// serves, so no host TCP listener — and therefore no Windows firewall
		// prompt — is ever needed. The scheme is the entire configuration.
		ControlPlaneURL: effectiveControlPlaneURL(cfg.ControlPlaneURL),
		RelaySocketDir:  GuestSocketDir,
		// Each pool's own VM runs its daemon, on the one disk it persists,
		// which holds the pool's state too.
		DedicatedDaemon: true,
		// wslc persists only /var/lib/docker, so pool state is placed inside it.
		// The container still sees layout.ContainerRoot; only the daemon-side
		// location moves, which is exactly what HostStateRoot expresses.
		HostStateRoot:    GuestStateRoot,
		SandboxBaseImage: dockerworker.EffectiveSandboxBaseImage(cfg.SandboxBaseImage, serverDefaults),
		ImageRetention:   serverDefaults.ImageRetention,
		ImageCache:       serverDefaults.ImageCache,
		// The agent still listens on the guest's loopback; the control plane
		// reaches it by opening a stream on the same relay session.
		AgentPort: effectiveInt(cfg.AgentPort, defaultAgentPort),
		// Publish that port at its fixed number inside the guest, as every other
		// VM-backed driver does. The relay dials a fixed guest address, so a
		// loopback-ephemeral binding — the local driver's default — leaves
		// nothing listening where the relay connects, and every control-plane
		// request to the agent fails with EOF. This opens no port on Windows:
		// the guest is a private VM whose only inbound path is the relay
		// session itself.
		PublicAgentPort:      true,
		Labels:               map[string]string{labelProviderType: ProviderType},
		DevelopmentImageSync: imageSync,
		ProgressReporter:     progress,
		ProxyAuditRetention:  cfg.ProxyAuditRetention.Value(),
		AuditSpoolBudget:     cfg.AuditSpoolBudget,
		SandboxIdleTimeout:   cfg.SandboxIdleTimeout.Value(),
	}
}

func driverConfig(cfg Config, streams StreamSink, wslcCommand string) DriverConfig {
	return DriverConfig{
		StorageDir:          effectiveStorageDir(cfg.StorageDir),
		CPUCount:            cfg.CPUCount,
		MemoryMiB:           cfg.MemoryMiB,
		MaxStorageMiB:       effectiveInt64(cfg.MaxStorageMiB, defaultMaxStgMiB),
		AgentPort:           effectiveInt(cfg.AgentPort, defaultAgentPort),
		ControlPlaneStreams: streams,
		WSLCCommand:         wslcCommand,
	}
}

// effectiveControlPlaneURL keeps the guest socket as the default. It stays
// configurable so a test can point the agent somewhere reachable without a relay.
func effectiveControlPlaneURL(configured string) string {
	if value := strings.TrimSpace(configured); value != "" {
		return value
	}
	return ControlPlaneURL
}

// effectiveStorageDir keeps every pool on a real VHD by default. wslc's own
// default is ephemeral tmpfs, which cannot hold an image build.
func effectiveStorageDir(configured string) string {
	if value := strings.TrimSpace(configured); value != "" {
		return value
	}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		return filepath.Join(local, "discobox", "wslc")
	}
	return filepath.Join(os.TempDir(), "discobox-wslc")
}

func effectiveInt(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	return value
}

func effectiveInt64(value, fallback int64) int64 {
	if value <= 0 {
		return fallback
	}
	return value
}

// Definition describes the wslc provider for provider catalogs.
func Definition() sandbox.ProviderDefinition {
	return sandbox.ProviderDefinition{
		Name:        "wslc",
		Icon:        "server",
		Description: "Runs one WSL Containers (wslc) VM per pool on Windows, with its own dockerd. Only /var/lib/docker persists; no host TCP port is opened.",
		// Each pool VM is sized from the pool's own size first (see vmsize).
		// Every box of a pool is a container in its VM, so no box is larger
		// than the VM a pool size sets.
		SizeFields:         dockerworker.SizeFields(),
		BoxesInPoolVM:      true,
		PoolVMOnServerHost: true,
		RunsOnServerHost:   true,
		ConfigFields: append([]sandbox.ProviderConfigField{
			{Key: "sandboxBaseImage", Label: "Sandbox Base Image", Type: "string", Placeholder: dockerworker.DefaultSandboxBaseImage, Description: "Sandbox base image that every sandbox runs with its platform delivered, and the pool's own container runs provisioned as a pool.", Advanced: true},
			{Key: "cpuCount", Label: "VM vCPUs", Type: "number", Placeholder: strconv.Itoa(vmsize.Host().VCPUs), Description: "Defaults to every host CPU. A pool's own cpuVcpus overrides it for that pool."},
			{Key: "memoryMiB", Label: "VM Memory (MiB)", Type: "number", Placeholder: strconv.Itoa(vmsize.Host().MemoryMiB), Description: "Defaults to half of host memory. A pool's own memoryBytes overrides it for that pool."},
			{Key: "maxStorageMiB", Label: "Max /var/lib/docker (MiB)", Type: "number", Placeholder: strconv.FormatInt(defaultMaxStgMiB, 10)},
			{Key: "storageDir", Label: "VM Storage Directory", Type: "string", Placeholder: effectiveStorageDir(""), Description: "Root directory holding each pool's persistent /var/lib/docker VHD.", Advanced: true, Immutable: true},
			{Key: "agentPort", Label: "Harness Port", Type: "number", Placeholder: strconv.Itoa(defaultAgentPort), Advanced: true},
		}, poolruntime.PoolPolicyConfigFields()...),
	}
}
