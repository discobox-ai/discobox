package poolruntime

import (
	"context"
	"fmt"

	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/pkg/platform"
	poolagent "github.com/discobox-ai/discobox/pool-agent"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
)

// PoolMaker is what a runtime provider makes a pool's box with (ADR
// 26-10-24-953 §§2, 4), as a pool makes a sandbox's: the pool's bootstrap, what
// the box is placed with, the enrollment of the key the box makes, and the
// saving of what the provider records of the box's host before the pass
// settles. The provider supplies the box and the channel into it; nothing here is minted,
// so a drift check that finds a healthy pool may hold one and spend nothing.
type PoolMaker interface {
	// Bootstrap is the pool's bootstrap: which pool it is and which control
	// plane it trusts. It holds no credential. The provider fills in what is
	// its own: the control plane URL as the box reaches it, unless the
	// bootstrap already names the control-plane channel's, and the agent's
	// listener.
	Bootstrap(ctx context.Context) (poolagent.Bootstrap, error)
	// Box is the agent and the pool's bundles to place, the agent's layer for
	// the box's platform among them.
	Box(ctx context.Context, platform imagecache.Platform) (sandbox.PoolBox, error)
	// Enroll records publicKey, which the box made (`discobox-provision
	// identity`), as the pool's identity: what the box fetches its bundles
	// with, and its agent signs with, from then on.
	Enroll(ctx context.Context, publicKey string) error
	// RecordHost saves runtimeState, credential and machineSize, what the provider
	// records of the pool's host, on the pool's row now rather than when the
	// pass settles (PoolManager.RecordPoolHost): the agent the pass starts
	// may ask for what they name before then.
	RecordHost(ctx context.Context, runtimeState model.RawJSON, credential *model.PoolHostCredential, machineSize *model.PoolMachineSize) error
}

// poolMaker is the PoolMaker of one pool, over the control plane.
type poolMaker struct {
	manager PoolManager
	project *model.Project
	pool    *model.Pool
	// channel says the control plane opens a channel to the pool rather than
	// the pool dialing it (ADR 26-10-30-875 §§1–2).
	channel bool
}

func newPoolMaker(manager PoolManager, project *model.Project, pool *model.Pool, channel bool) (*poolMaker, error) {
	switch {
	case manager == nil:
		return nil, fmt.Errorf("pool manager is required")
	case project == nil:
		return nil, fmt.Errorf("project is required")
	case pool == nil:
		return nil, fmt.Errorf("pool is required")
	}
	return &poolMaker{manager: manager, project: project, pool: pool, channel: channel}, nil
}

func (m *poolMaker) Bootstrap(ctx context.Context) (poolagent.Bootstrap, error) {
	controlPlanePublicKey, err := m.manager.EnsureAgentTrustKey(ctx)
	if err != nil {
		return poolagent.Bootstrap{}, err
	}
	bootstrap := poolagent.Bootstrap{
		ProjectID:       m.project.ID,
		PoolID:          m.pool.ID,
		ControlPlaneKey: controlPlanePublicKey,
		// How the pool reaches its sandboxes' agents, which the agent tells
		// each sandbox (ADR 26-10-29-481 §3).
		DisableAgentEndpointTLS: m.pool.DisableAgentEndpointTLS,
		// Whether the pool's processes serve pprof on its loopback (ADR
		// 26-11-24-418 §2).
		Profiling: m.pool.Profiling,
	}
	// The OS the pool named for its sandboxes, which its agent declares on
	// its own architecture (ADR 26-11-11-963 §1). Linux is left unnamed: the
	// agent's own OS is linux, which it declares when the bootstrap names
	// none, and an agent from before the field refuses a bootstrap that names
	// it (its decoder disallows unknown fields), so naming linux would stop
	// every new pool's older agent from starting at all.
	if m.pool.SandboxOS != platform.Linux {
		bootstrap.SandboxOS = m.pool.SandboxOS
	}
	// A pool the control plane opens a channel to reaches it at the socket its
	// agent serves the channel at, which no provider overrides.
	if m.channel {
		bootstrap.ControlPlaneChannel = true
		bootstrap.ControlPlaneURL = poolagent.ControlPlaneChannelURL
	}
	return bootstrap, nil
}

func (m *poolMaker) Box(ctx context.Context, platform imagecache.Platform) (sandbox.PoolBox, error) {
	return m.manager.PoolBox(ctx, platform)
}

func (m *poolMaker) RecordHost(ctx context.Context, runtimeState model.RawJSON, credential *model.PoolHostCredential, machineSize *model.PoolMachineSize) error {
	return m.manager.RecordPoolHost(ctx, m.pool.ID, runtimeState, credential, machineSize)
}

func (m *poolMaker) Enroll(ctx context.Context, publicKey string) error {
	return m.manager.EnrollPool(ctx, m.pool.ID, publicKey)
}
