package providers

import (
	"context"

	"github.com/discobox-ai/discobox/pkg/goroutinedump"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport/carrierhub"
	"github.com/discobox-ai/discobox/server/providers/discovm"
	"github.com/discobox-ai/discobox/server/providers/docker"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"github.com/discobox-ai/discobox/server/providers/libkrun"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

type FactoryOptions struct {
	DevelopmentImageSync *dockerworker.DevelopmentImageSynchronizer
	// ControlPlaneStreams receives connections that a pool guest opens toward
	// the control plane, each as its pool's: backends whose transport cannot
	// be dialed inward, and the control-plane channel of a Docker or remote
	// pool with no controlPlaneUrl (ADRs 26-10-30-875, 26-12-02-625). The server serves its ordinary
	// handler over whatever arrives, holding every request to its pool's
	// routes.
	ControlPlaneStreams *carrierhub.Hub
	// Cluster is this server among those sharing the database. A provider
	// that holds a control-plane channel to each pool holds it only while
	// this server holds the pool's channel lease.
	Cluster *cluster.Member
	// StallDumps takes a goroutine dump while a control-plane channel is
	// stalled. Nil takes none.
	StallDumps *goroutinedump.Writer
	// ServerDefaults are the provider settings the server configures rather
	// than any one provider instance.
	ServerDefaults dockerworker.ServerDefaults
	// WSLCCommand overrides the WSL Containers program the Windows host is
	// checked for. Empty looks for the component's own name.
	WSLCCommand string
}

func RegisterBuiltInSandboxProviderFactories(manager *sandbox.ProviderManager, poolManager poolruntime.PoolManager, options FactoryOptions) {
	if manager == nil {
		return
	}
	manager.RegisterProviderDefinition(docker.ProviderType, docker.Definition())
	manager.RegisterFactory(docker.ProviderType, docker.FactoryWithPoolManager(poolManager, options.DevelopmentImageSync, options.ControlPlaneStreams, options.Cluster, options.StallDumps, options.ServerDefaults))
	manager.RegisterProviderConfigValidator(docker.ProviderType, docker.Validate)
	manager.RegisterProviderDefinition(libkrun.ProviderType, libkrun.Definition())
	manager.RegisterFactory(libkrun.ProviderType, libkrun.FactoryWithPoolManager(poolManager, options.DevelopmentImageSync, options.ServerDefaults))
	manager.RegisterProviderConfigValidator(libkrun.ProviderType, libkrun.Validate)
	registerPlatformProviderFactories(manager, poolManager, options)
	// Last, so a disco-vm driver named as a built-in type fails its
	// registration (ADR 26-11-11-080 §1).
	discovm.Register(manager, poolManager, options.ControlPlaneStreams, options.Cluster, options.StallDumps)
}

// EnsurePlatformPrerequisites reports whether this host has what the platform's
// own pool backend needs before anything asks it for a pool.
//
// Only a platform backend can fail this way. The portable providers are
// configured per instance and fail per instance — a Docker daemon that is not
// running is one provider's problem — but the platform backend is the default
// on the host it belongs to (`sandbox.PlatformDefaultProvider`), so a missing
// prerequisite is every pool on the machine, and the server refuses to serve
// rather than making each sandbox create discover it.
func EnsurePlatformPrerequisites(ctx context.Context, options FactoryOptions) error {
	return ensurePlatformPrerequisites(ctx, options)
}
