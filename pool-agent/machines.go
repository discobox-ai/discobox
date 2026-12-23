package poolagent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/bundle"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// openMachineEngine is a machine pool's own disco-vm engine (ADR 26-10-23-551
// §3): its driver, configured as its provider's (ADR 26-11-11-080 §6), in the
// pool's disco-vm scope, calling as its machine where its configuration turns
// the driver's in-machine auth on, or else with the provisioning key its
// maker placed, read again on every call: a key, or a sentinel for one, which
// the pool's proxy swaps (Bootstrap.KeySentinel), through sentinel, which is
// nil for a key.
//
// With host, it is opened in the disco-vm pool of the pool's own machine
// instead, for a warm build's listener credential (sandboxruntime.WarmEdge).
func openMachineEngine(root layout.Root, bootstrap Bootstrap, keyFile string, sentinel *proxyagent.EngineSentinel, host *bundle.MachineHost) (*engine.Engine, error) {
	auth, inMachine, err := inMachineAuth(bootstrap)
	if err != nil {
		return nil, err
	}
	config := machine.Config{
		Pool:         bootstrap.MachinePool,
		Base:         bootstrap.MachineBase,
		Dir:          root.PoolMachines(bootstrap.ProjectID, bootstrap.PoolID),
		Keys:         provisioningKeys(keyFile, bootstrap.Driver),
		DriverConfig: bootstrap.DriverConfig,
	}
	if host != nil {
		config.Pool = host.Pool
	}
	if inMachine {
		// A machine that authenticates as itself is given no key: its
		// driver calls with the credential the machine has (ADR
		// 26-11-11-080 §9).
		config.Keys = nil
	}
	if auth != nil {
		// The one way past the rule set that keeps the credential's
		// endpoints from the rest of the pool (fenceInMachine).
		config.Dial = engineDial()
	}
	if sentinel != nil {
		if inMachine {
			return nil, fmt.Errorf("the %s driver of this machine pool authenticates as its machine, and its bootstrap also names a key sentinel", bootstrap.Driver)
		}
		// The key file holds a sentinel: the engine calls where its driver
		// sends the key through the pool's proxy, which swaps it (ADR
		// 26-11-11-080 §9).
		config.Dial, config.RootCAs = sentinel.Dial, sentinel.RootCAs
		config.Keys = sentinel.Keys(config.Keys)
	}
	driver, err := machine.New(bootstrap.Driver, config)
	if err != nil {
		return nil, fmt.Errorf("the %s driver of this machine pool: %w", bootstrap.Driver, err)
	}
	return engine.Open(driver, config.Pool)
}

// provisioningKeys is the provisioning key at path, read on every call: a key
// the provider renews is a new file, used from the next call (ADR
// 26-10-23-551 §4). Nothing of the file is put in an error, and the key
// prints without its secret.
func provisioningKeys(path, driver string) machine.KeySource {
	return func(context.Context) (machine.Key, error) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return machine.Key{}, fmt.Errorf("this machine pool has no provisioning key at %s, which its provider places", path)
		}
		if err != nil {
			return machine.Key{}, fmt.Errorf("read the provisioning key: %w", err)
		}
		var key machine.Key
		if json.Unmarshal(data, &key) != nil {
			return machine.Key{}, fmt.Errorf("the provisioning key at %s is not a disco-vm key", path)
		}
		switch {
		case key.Driver != driver:
			return machine.Key{}, fmt.Errorf("the provisioning key at %s is for the %q driver, and this pool's is %q", path, key.Driver, driver)
		case key.Secret == "":
			return machine.Key{}, fmt.Errorf("the provisioning key at %s holds no secret", path)
		}
		return key, nil
	}
}

// newMachineSandboxRuntime is a machine pool's runtime: sandboxes as machines
// of its own engine, each made isolated as its driver fences a pool, on the
// pool's network or at its provider's edge on none, and fenced to what its hop
// reaches (ADR 26-10-29-481 §4, ADR 26-11-16-619 §1).
//
// poolEdge is the edge its sandboxes are handed (sandboxPoolEdge), nil where
// they dial theirs by name.
func newMachineSandboxRuntime(root layout.Root, bootstrap Bootstrap, hop poolHop, e *engine.Engine, warmEdge *sandboxruntime.WarmEdge, poolEdge *poolEdge, identityKey ed25519.PrivateKey, assets *assetcache.Cache, client *HTTPClient, audit sandboxruntime.AuditPurger, gitCache *gitcache.Store) (*sandboxruntime.MachineSandboxRuntime, error) {
	idleTimeout, err := sandboxruntime.ConfiguredSandboxIdleTimeout()
	if err != nil {
		return nil, err
	}
	var edge func() *sandboxconfig.RuntimeEdge
	if poolEdge != nil {
		edge = poolEdge.edge
	}
	return sandboxruntime.NewMachineSandboxRuntime(sandboxruntime.MachineSandboxRuntimeConfig{
		GetRuntimeIntent: func(ctx context.Context, id string, known int64) (sandboxconfig.PublishedSandboxRuntime, error) {
			return client.GetRuntimeIntent(ctx, bootstrap.ProjectID, bootstrap.PoolID, identityKey, id, known)
		},
		CompleteSuspend: func(ctx context.Context, id, requestID string, epoch int64) error {
			return client.CompleteSuspend(ctx, bootstrap.ProjectID, bootstrap.PoolID, identityKey, id, requestID, epoch)
		},
		AuthorizeStart: func(ctx context.Context, id string, epoch int64) error {
			return client.AuthorizeStart(ctx, bootstrap.ProjectID, bootstrap.PoolID, identityKey, id, epoch)
		},
		ProjectID:             bootstrap.ProjectID,
		PoolID:                bootstrap.PoolID,
		ControlPlanePublicKey: bootstrap.ControlPlaneKey,
		Root:                  root,
		Engine:                e,
		Base:                  bootstrap.MachineBase,
		HoldToPool:            true,
		Network:               bootstrap.MachineNetwork,
		Egress:                hop.egress,
		SandboxIdleTimeout:    idleTimeout,
		PoolEndpoints:         hop.endpoints,
		PoolEdge:              edge,
		WarmEdge:              warmEdge,
		AgentTLS:              hop.agentTLS,
		IdentityKey:           identityKey,
		Platform:              bootstrap.HostedPlatform(),
		AgentLayers:           assets,
		Audit:                 audit,
		GitCache:              gitCache,
	})
}

// sandboxPoolEdge is the edge a machine pool's sandboxes are handed, or nil.
// Through an edge that answers only a credential (archil), each sandbox is
// given the one the server placed for the pool's sandboxes, and the pool's
// host's address to dial, since its fence closes DNS (ADR 26-11-16-619
// §§2–3); and the agent probes the edge with that credential (ADR
// 26-12-01-339 §3). An edge without one keeps its sandboxes dialing it by
// name, with nothing to probe.
func sandboxPoolEdge(hop poolHop, caps machine.Capabilities) *poolEdge {
	if hop.form != hopEdge || !caps.URLs.Credential {
		return nil
	}
	return newPoolEdge(hop.edgeHost, hop.edgeURL+"/healthz", bundle.SandboxEdgeCredentialFile)
}

// machinePoolStatus is what a machine pool says of itself: it runs images
// of its driver's kind (ADR 26-10-09-106 §4), and its capacity is the
// driver's, which runs its sandboxes, not the pool's own machine's. Its
// runtime condition names the driver, its limits, and how its sandboxes reach
// it. It schedules: an agent whose driver cannot fence a sandbox's machine to
// its pool refused to start (sandboxruntime.PoolFencing). maxMachines is the
// provider's cap on the machines of the pool's sandbox OS that may exist, as
// the server read it at the driver's Check (ADR 26-11-15-831 §3): the agent's
// own driver does not run Check, and its credential may not read the cap.
// Zero is none, and the condition then has no maxMachines.
func machinePoolStatus(driver string, caps machine.Capabilities, fencing sandboxruntime.Fencing, hop string, maxMachines int) poolStatus {
	status := poolStatus{
		schedulable: true,
		imageKind:   platform.VM(driver),
		runtime: map[string]any{
			"kind":       string(RuntimeMachine),
			"driver":     driver,
			"status":     "ready",
			"hop":        hop,
			"maxRunning": caps.MaxRunning,
			// How the driver holds a sandbox's machine to the pool: on a
			// network of the pool's, or at its provider's edge
			// (sandboxruntime.PoolFencing).
			"fencing": string(fencing),
			// Whether it fences a machine to a list of hosts, as the pool
			// fences its sandboxes'.
			"egress": slices.Contains(caps.Egress, machine.EgressAllow),
			// Whether it commits, so the pool snapshots its plans (ADR
			// 26-11-03-986 §2).
			"commit": caps.Commit,
		},
	}
	if maxMachines > 0 {
		status.runtime["maxMachines"] = maxMachines
	}
	return status
}
