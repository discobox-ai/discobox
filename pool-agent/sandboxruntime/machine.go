package sandboxruntime

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/x/id"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/provisioner"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// A machine pool's sandboxes are disco-vm machines on the pool's own engine
// (ADR 26-10-23-551 §3), one per sandbox, named by its ID so that a create
// that was lost is found by name. A sandbox's machine is made fresh from the
// driver's base, or, where the driver commits, from its plan's snapshot
// (machinesnapshot.go), and every start places the platform bundle's agent layer, its units, its pins
// and sandbox.json through disco-vm's copy, then runs the agent's
// `discobox-provision apply` through its exec (ADR 26-10-24-953 §2). The
// sandbox agent listens where the driver's service says, and the pool reaches
// it at the instance's one URL.
//
// The machine's disk is the sandbox: nothing of it is on the pool. What the
// pool keeps is its records, in the sandbox's tree as a container's are
// (sandboxCore), and its proxy material.

// MachineSandboxRuntimeConfig is what a machine pool's runtime is made with.
type MachineSandboxRuntimeConfig struct {
	GetRuntimeIntent      func(context.Context, string, int64) (sandboxconfig.PublishedSandboxRuntime, error)
	CompleteSuspend       func(context.Context, string, string, int64) error
	AuthorizeStart        func(context.Context, string, int64) error
	ProjectID             string
	PoolID                string
	ControlPlanePublicKey string
	// AgentTLS has every sandbox serve its agent's API over TLS, the pool's
	// setting, which a machine takes at its next start (ADR 26-10-29-481
	// §3).
	AgentTLS bool
	// Root is where the runtime reads and writes pool state.
	Root layout.Root
	// Engine is the pool's own disco-vm engine, in the pool's disco-vm pool.
	Engine *engine.Engine
	// Base is the driver's base as its configuration names it
	// (machine.Config.Base): what a fresh machine starts from, which the
	// driver is made with. The runtime only keys snapshots by it, so a base
	// moved is a snapshot built again.
	Base string
	// HoldToPool holds every sandbox's machine to its pool the way its
	// driver carries a pool (PoolFencing; ADR 26-10-23-551 §4, ADR
	// 26-11-16-619 §1): on Network alone on a driver that fences on
	// networks; on no network, with Egress closing DNS, on one that fences at
	// its edge. Only a driver that is not Bare already, a stripping one, is
	// asked to strip a machine (619 §1's Isolate, kept as the runtime's
	// bare). A driver that carries no pool is refused for it.
	HoldToPool bool
	// Network is the provider's network the pool's machine and its sandboxes'
	// machines share, and no other machine of the provider's. It is empty on
	// a driver that fences at its edge, which has none.
	Network string
	// Egress fences what every sandbox's machine reaches beyond Network, set
	// and read back by the driver before a create returns (ADR 26-10-29-481
	// §4). Nil leaves the driver's default, which only a test runtime does; a
	// driver that cannot fence is refused for it.
	Egress *machine.Egress
	// SandboxIdleTimeout is how long a sandbox runs idle before it powers
	// itself off (ADR 0108). Zero leaves the sandbox-agent's default.
	SandboxIdleTimeout time.Duration
	// PoolEndpoints is where the pool serves its sandboxes, as their
	// bootstraps name it (proxyagent.PoolEndpoints).
	PoolEndpoints sandboxconfig.PoolEndpoints
	// PoolEdge is how each sandbox reaches the edge the pool sits behind, as
	// it is when a sandbox's runtime-config document is decided: the
	// address it dials in place of the edge's name and the pool listener's
	// credential (ADR 26-11-16-619 §§2–3). Nil for a pool its sandboxes reach
	// directly.
	PoolEdge func() *sandboxconfig.RuntimeEdge
	// IdentityKey is the pool's identity key, which signs the runtime-config
	// documents the pool delivers its sandboxes (ADR 26-10-08-127 §3).
	IdentityKey ed25519.PrivateKey
	// Platform is the one platform the pool hosts (ADR 0145 §1).
	Platform platform.Platform
	// AgentLayers is the pool's asset cache, which a sandbox's agent layer is
	// read from.
	AgentLayers AgentLayers
	// Audit is the pool proxy's audit, which a purge takes the sandbox's
	// trail from. It is required: a purge that could not take it would
	// report the sandbox's data gone while its recorded traffic is not.
	Audit AuditPurger
	// GitCache is the pool's Git cache. It is required, and is the one the
	// agent's status report reads its gitCache health condition from: a
	// cache's locks are held in process, so the pool has one Store.
	GitCache *gitcache.Store
}

// MachineSandboxRuntime runs a pool's sandboxes as disco-vm machines.
type MachineSandboxRuntime struct {
	sandboxCore
	engine  *engine.Engine
	base    string
	bare    bool
	network string
	egress  *machine.Egress
	// observed is each sandbox's power state as the runtime last saw it,
	// which answers what the driver cannot say for now (an unreachable
	// service).
	observed sync.Map
	// stateUnread holds each sandbox whose state reads are failing, so one
	// outage is logged once rather than at every poll.
	stateUnread sync.Map // sandbox ID → struct{}
	// endpoints caches each running sandbox's pool endpoint until a dial
	// fails, the machine changes state, or its edge credential needs renewal.
	endpoints sync.Map // sandbox ID → *machineEndpointCache
	// resuming holds each sandbox the state poll is resuming from its
	// provider's pause, so a slow resume is not begun again.
	resuming sync.Map // sandbox ID → struct{}
	// resumeFailed is when the state poll's last resume of each sandbox
	// failed, which holds its next off for resumeRetryInterval.
	resumeFailed sync.Map // sandbox ID → time.Time
	// abandoned holds each machine's driver call whose caller stopped
	// waiting for it, until the call returns (machinedriver.go).
	abandoned sync.Map // machine name → *abandonedCall
}

var _ Runtime = (*MachineSandboxRuntime)(nil)

// NewMachineSandboxRuntime is a machine pool's runtime over its engine.
func NewMachineSandboxRuntime(cfg MachineSandboxRuntimeConfig) (*MachineSandboxRuntime, error) {
	if cfg.Engine == nil {
		return nil, errors.New("a machine runtime needs its engine")
	}
	if cfg.Audit == nil {
		return nil, errors.New("a machine runtime needs the pool proxy's audit, which a purge takes a sandbox's trail from")
	}
	if cfg.GitCache == nil {
		return nil, errors.New("a machine runtime needs the pool's Git cache")
	}
	var bare bool
	var network string
	if cfg.HoldToPool {
		caps := cfg.Engine.Driver.Capabilities()
		fencing, err := PoolFencing(cfg.Engine.Driver.Name(), caps)
		if err != nil {
			return nil, err
		}
		network = strings.TrimSpace(cfg.Network)
		switch {
		case fencing == FencedOnNetwork && network == "":
			return nil, errors.New("an isolated sandbox machine needs the pool's network, or it reaches nothing")
		case fencing == FencedAtEdge && network != "":
			return nil, fmt.Errorf("the %s driver fences a sandbox's machine at its provider's edge, on no network, and was given the network %s", cfg.Engine.Driver.Name(), network)
		case fencing == FencedAtEdge && (cfg.Egress == nil || len(cfg.Egress.Allow) == 0 || !cfg.Egress.CloseDNS):
			return nil, fmt.Errorf("the %s driver fences a sandbox's machine at its provider's edge, which needs its egress fenced to the pool's host with DNS closed", cfg.Engine.Driver.Name())
		}
		// Only a driver that gives a machine something of the account is
		// asked to strip it: one that gives nothing is Bare already.
		bare = caps.Bare == machine.BareStrip
	}
	if cfg.Egress != nil && !cfg.Engine.Driver.Capabilities().Fences(cfg.Egress) {
		return nil, fmt.Errorf("the %s driver cannot fence a sandbox's machine's egress to its pool (ADR 26-10-29-481 §4)", cfg.Engine.Driver.Name())
	}
	r := &MachineSandboxRuntime{
		sandboxCore: sandboxCore{
			paths:                 sandboxpath.For(cfg.Platform),
			projectID:             cfg.ProjectID,
			poolID:                cfg.PoolID,
			controlPlanePublicKey: cfg.ControlPlanePublicKey,
			placedTreeOwners:      provisioner.MaxTreeOwners,
			authorizeStart:        cfg.AuthorizeStart,
			getRuntimeIntent:      cfg.GetRuntimeIntent,
			completeSuspend:       cfg.CompleteSuspend,
			agentTLS:              cfg.AgentTLS,
			sandboxIdleTimeout:    cfg.SandboxIdleTimeout,
			poolEndpoints:         cfg.PoolEndpoints,
			poolEdge:              cfg.PoolEdge,
			identityKey:           cfg.IdentityKey,
			root:                  cfg.Root,
			gitCache:              cfg.GitCache,
			agentLayers:           cfg.AgentLayers,
			audit:                 cfg.Audit,
		},
		engine:  cfg.Engine,
		base:    strings.TrimSpace(cfg.Base),
		bare:    bare,
		network: network,
		egress:  cfg.Egress,
	}
	r.boxes = r
	return r, nil
}

// Capabilities is what the pool's driver can do, which the pool reports as
// its capacity: a machine pool's sandboxes run on its driver, not on the
// pool's own machine.
func (r *MachineSandboxRuntime) Capabilities() machine.Capabilities {
	return r.engine.Driver.Capabilities()
}

// Driver names the pool's disco-vm driver.
func (r *MachineSandboxRuntime) Driver() string { return r.engine.Driver.Name() }

// machineName is the name of a sandbox's machine: its ID, in the lower-case
// letters, digits and single hyphens a disco-vm name is spelled in.
func machineName(sandboxID string) (string, error) {
	name := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(sandboxID)), "_", "-")
	if err := machine.ValidateName(name); err != nil {
		return "", fmt.Errorf("sandbox %s has no machine name: %w", sandboxID, err)
	}
	return name, nil
}

// machineRecordName is the pool's record of a sandbox's machine, in the
// sandbox's tree.
const machineRecordName = "machine.json"

// machineRecord is what the pool made a sandbox's machine with. The bootstrap
// is kept whole, so a machine is made again in place from it when its
// project layer moves with no create request in hand (rebuildForProjectLayer).
type machineRecord struct {
	// Instance is the machine's ID, as its driver keeps it.
	Instance        string `json:"instance"`
	SpecFingerprint string `json:"specFingerprint,omitempty"`
	// Env is the sandbox user's environment, which names who owns what the
	// pool serves the sandbox (GitOriginPath).
	Env map[string]string `json:"env,omitempty"`
	// Bootstrap is what sandbox.json is rendered from.
	Bootstrap sandboxconfig.Document `json:"bootstrap"`
	// Started reports a machine started since it was made: one that was not
	// is created, not stopped.
	Started bool `json:"started,omitempty"`
	// Snapshot is the key of the snapshot the machine's root was made from at
	// its create; empty is a root made fresh. A machine made from one whose
	// agent never answers on its first start drops the snapshot and is made
	// again fresh (ADR 26-11-03-986 §6, remakeFresh).
	Snapshot string `json:"snapshot,omitempty"`
	// StartedReason is, of a root made fresh, why a machine its own egress
	// restricts was not made from its plan's snapshot (awaitSnapshot); empty
	// for any other.
	StartedReason string `json:"startedReason,omitempty"`
	// Frozen is that the pool froze the machine (freezeLocked): written,
	// under the power lock, before the driver is asked, and cleared if the
	// freeze fails, once a thaw's after-thaw steps have run (thawedLocked),
	// or once the machine is seen stopped. Only a paused machine this says
	// the pool froze is suspended; any other paused machine is one its
	// provider paused (ADR 26-11-21-395 §4).
	Frozen bool `json:"frozen,omitempty"`
	// PoweredDown is that the pool powered the machine down on its
	// sandbox's own confirmed request (PowerDownSandbox; an unconfirmed one
	// has no agent to hand anything): written, under the power lock, before
	// the freeze or the stop is asked, and cleared by the next
	// start that finishes, once it has handed the sandbox its wakes, by one
	// that boots the machine however it ends, or by a thaw's after-thaw
	// steps (thawedLocked), or by the power-down that wrote it failing with
	// the machine reading running, which never froze as far as the pool can
	// tell. Unlike Frozen, a stop leaves
	// it: a freeze that timed out and a stop the driver reported done may
	// both leave the guest in the boot it slept in, which its next start then
	// finds running (#2518). While it stands, that start is the sandbox's
	// wake whatever it finds, so one that finds the machine running tells its
	// agent it resumed, as a thaw does. The one start that leaves it is the state
	// poll's resume of the machine paused, with no freeze recorded and no
	// restart, which nobody asked for: it tells the agent nothing, and the
	// wake's start hands the wake over (pausedSleep).
	PoweredDown bool `json:"poweredDown,omitempty"`
	// GuestRepairNeeded records a classified init failure until archive or repair.
	GuestRepairNeeded bool `json:"guestRepairNeeded,omitempty"`
	// RootLost records a start the driver failed with
	// machine.ErrGuestInitMissing (recordRootLost): the machine's root no
	// longer holds the service its create set up there to run its init, as
	// when its provider lost the disk and booted a blank one (#2613), or
	// something in the guest removed the service. Every start refuses it with
	// ErrRootLost without asking the driver, until an archive, and so a
	// repair, clears it and starts the same root again.
	RootLost bool `json:"rootLost,omitempty"`
	// TreePlaced is the instance an imported tree's staged `data` and
	// `sources` were placed in (placeImportedTree), written once the copy
	// is synced to its disk. While it is set the machine holds the tree,
	// across every start and rebuild, and nothing places it again; the
	// pool's staged copy is removed once a start finds the machine's agent
	// answering or the machine running on its placement
	// (settleImportedTree). It is cleared only with what holds the tree: a
	// machine made again with nothing of the old one's (remakeMachine, or a
	// create that makes one), which a copy still staged is placed into. A
	// machine found under another instance ID keeps it: it is the same
	// machine, which a driver may give another ID (ADR 26-12-08-382 §2).
	TreePlaced string `json:"treePlaced,omitempty"`
}

// snapshotProvenName marks, in a sandbox's tree, that the agent of its
// machine made from a snapshot has answered: from then on the machine holds
// the sandbox's work, and nothing blames the snapshot or makes the machine
// again. It is written where the answer is seen (waitForSandboxAgent), on
// its own, so no caller going away or record written beside it loses it.
const snapshotProvenName = "snapshot-proven"

func (r *MachineSandboxRuntime) snapshotProvenPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), snapshotProvenName)
}

// snapshotProven reports whether the sandbox's machine's agent has answered
// since it was made from a snapshot.
func (r *MachineSandboxRuntime) snapshotProven(sandboxID string) bool {
	_, err := os.Stat(r.snapshotProvenPath(sandboxID))
	return err == nil
}

// agentUnseenName marks, in a sandbox's tree, that the last wait for its
// machine's agent ended without knowing whether the agent came up: it did not
// ask the agent, because the provider did not answer for the machine or refused
// to, or its caller's context ended it. The machine may read as running with no agent
// in it, so a create or a start that finds it running waits for its agent
// before it answers (awaitUnseenAgent). waitForSandboxAgent writes the mark,
// and removes it when a wait ends knowing whether the agent came up, so a box
// whose agent is dead is waited for once and not on every request. A stop
// whose result is the machine down, a stop asked for (StopSandbox) or a
// power-down's, removes it too: a create retried after it leaves the machine
// stopped. A stop the pool makes on its way to a start, or after a start that
// failed, keeps it, and a create that finds the machine stopped while the mark
// stands starts it (resumeCreate). It is a file, so a pool agent that
// takes over still sees it.
const agentUnseenName = "agent-unseen"

func (r *MachineSandboxRuntime) agentUnseenPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), agentUnseenName)
}

// agentUnseen reports whether the sandbox's mark (agentUnseenName) stands.
func (r *MachineSandboxRuntime) agentUnseen(sandboxID string) (bool, error) {
	_, err := os.Stat(r.agentUnseenPath(sandboxID))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// awaitUnseenAgent waits for the agent of a running machine that an earlier
// wait ended without asking (agentUnseenName), and delivers it the sandbox's
// runtime-config document. It does nothing for any other machine. The machine
// is not booted here, so no run is recorded as started (markBooting) and the
// agent is told of no wake (ADR 26-12-05-903 §3). The caller holds the
// sandbox's power lock.
func (r *MachineSandboxRuntime) awaitUnseenAgent(ctx context.Context, sandboxID string) error {
	unseen, err := r.agentUnseen(sandboxID)
	if err != nil || !unseen {
		return err
	}
	r.publishSandboxPhase(ctx, sandboxID, PhaseWaitingForAgent)
	return r.finishBoot(ctx, sandboxID, r.markBooting(sandboxID), time.Time{})
}

// createBegunName marks, in a sandbox's tree, that a create of its machine
// was begun and the machine record does not yet name one it returned (ADR
// 26-12-09-772 §1). It is written,
// durably, before the driver is asked to create, and removed only once the
// machine record names the machine a create returned (endCreate). A machine found by name while it stands is
// what a create cut short left — a pool agent killed mid-create, or a driver
// whose undo did not run — which its driver may not tell from a finished
// one (Archil's sandbox has its name before it is made), so it is destroyed
// and made again rather than taken over (§2).
const createBegunName = "machine-create-begun"

func (r *MachineSandboxRuntime) createBegunPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), createBegunName)
}

// beginCreate records that a create of the sandbox's machine is begun.
func (r *MachineSandboxRuntime) beginCreate(sandboxID string) error {
	path := r.createBegunPath(sandboxID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsdurable.WriteFile(path, nil, 0o600)
}

// createBegun reports whether a create of the sandbox's machine was begun
// and the machine record does not yet name one it returned. A mark that cannot be read is an error, never
// standing: standing removes a machine, and nothing removes one on a look
// that did not answer (REVIEW.md, Removing a machine).
func (r *MachineSandboxRuntime) createBegun(sandboxID string) (bool, error) {
	_, err := os.Stat(r.createBegunPath(sandboxID))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	}
	return false, fmt.Errorf("read sandbox %s's machine create mark: %w", sandboxID, err)
}

// settleCutShortCreate makes again, before a create or start reads the
// sandbox's machine, what a create cut short left by its name (ADR
// 26-12-09-772 §3): with a machine record, the machine is made again and the
// record pointed at it (remakeMachine); with none (a first create cut short),
// it is removed, for the create to make. The caller holds the sandbox's
// power lock.
func (r *MachineSandboxRuntime) settleCutShortCreate(ctx context.Context, sandboxID string) error {
	begun, err := r.createBegun(sandboxID)
	if err != nil || !begun {
		return err
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if ok {
		// The machine the record names is one a create returned: the
		// record is written only then, and the mark cleared after it. A
		// mark standing beside it is one a pool agent stopped between the
		// two left, or one an older pool agent, which ignores marks, left
		// behind it (§3).
		inst, err := r.instance(ctx, sandboxID)
		switch {
		case err == nil && inst.ID == record.Instance:
			return r.endCreate(sandboxID)
		case err != nil && !errors.Is(err, ErrNotFound):
			return err
		}
	}
	slog.WarnContext(ctx, "a create of a sandbox's machine was cut short; making the machine again", "sandboxId", sandboxID)
	if !ok {
		return r.removeMachine(ctx, sandboxID)
	}
	return r.remakeMachine(ctx, sandboxID)
}

// endCreate records that the sandbox's machine record names the machine a
// create returned. It is cleared only then, and before anything is placed on
// the machine: cleared as soon as the driver returned, a pool agent stopped
// before the record was written would leave a record naming the machine
// replaced, and no mark (ADR 26-12-09-772 §1).
func (r *MachineSandboxRuntime) endCreate(sandboxID string) error {
	if err := fsdurable.Remove(r.createBegunPath(sandboxID)); err != nil {
		return fmt.Errorf("clear sandbox %s's machine create mark: %w", sandboxID, err)
	}
	return nil
}

func (r *MachineSandboxRuntime) machineRecordPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), machineRecordName)
}

// startedFrom is what the recorded machine was made from. A record always says:
// one with no snapshot is of a machine made fresh, as is one written before
// snapshots were.
func (m machineRecord) startedFrom() *StartedFrom {
	return &StartedFrom{Snapshot: m.Snapshot, Reason: m.StartedReason}
}

func (r *MachineSandboxRuntime) readMachineRecord(sandboxID string) (machineRecord, bool, error) {
	data, err := os.ReadFile(r.machineRecordPath(sandboxID))
	if errors.Is(err, os.ErrNotExist) {
		return machineRecord{}, false, nil
	}
	if err != nil {
		return machineRecord{}, false, err
	}
	var record machineRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return machineRecord{}, false, fmt.Errorf("decode %s: %w", machineRecordName, err)
	}
	return record, true, nil
}

func (r *MachineSandboxRuntime) writeMachineRecord(sandboxID string, record machineRecord) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	path := r.machineRecordPath(sandboxID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsdurable.WriteFile(path, data, 0o600)
}

// instance is the sandbox's machine, by its name alone, and ErrNotFound when
// its driver has none.
func (r *MachineSandboxRuntime) instance(ctx context.Context, sandboxID string) (machine.Instance, error) {
	name, err := machineName(sandboxID)
	if err != nil {
		return machine.Instance{}, err
	}
	inst, err := r.engine.Driver.Instance(ctx, name)
	if errors.Is(err, machine.ErrNotFound) {
		return machine.Instance{}, ErrNotFound
	}
	return inst, err
}

// observe records and returns a sandbox's power state.
func (r *MachineSandboxRuntime) observe(sandboxID string, status Status) Status {
	r.observed.Store(sandboxID, status)
	return status
}

func (r *MachineSandboxRuntime) lastObserved(sandboxID string) (Status, bool) {
	value, ok := r.observed.Load(sandboxID)
	if !ok {
		return "", false
	}
	status, ok := value.(Status)
	return status, ok
}

// status is the machine's power state as its engine reads it. A driver that
// cannot be asked is no stop (ADR 26-10-09-106 §2): the state last seen
// stands, and a machine never seen is an error rather than a guess.
//
// A paused machine (disco-vm ADR 26-11-21-438) is StatusSuspended where the
// pool's record says the pool froze it (ADR 26-11-21-395 §4). Any other is one
// its provider paused (Archil at a sandbox's session limit): StatusPaused,
// held, with its memory, running nothing, and resumed by a start
// (engine.Start). The pool froze nothing, so it is not StatusSuspended (ADR
// 26-11-16-619 §5), but it is reported as a pause, not as running
// (stateFromStatus). Reading either resumes nothing, and its endpoint goes,
// since a paused machine dials nothing.
//
// read is whether the driver answered, rather than the state last seen
// standing in for its answer. An answer that comes once ctx has ended is no
// answer: a driver may give a canceled read what it last knew, or stopped,
// and recording that would make it the state last seen.
func (r *MachineSandboxRuntime) status(ctx context.Context, sandboxID string, inst machine.Instance, record machineRecord) (status Status, read bool, err error) {
	state := r.engine.State(ctx, inst)
	if ctx.Err() != nil {
		state = engine.Unknown
	}
	if state != engine.Unknown {
		if _, failed := r.stateUnread.LoadAndDelete(sandboxID); failed {
			slog.InfoContext(ctx, "a sandbox machine's state is read again", "sandboxId", sandboxID, "state", state)
		}
	}
	switch state {
	case engine.Running:
		return r.observe(sandboxID, StatusRunning), true, nil
	case engine.Paused:
		r.endpoints.Delete(sandboxID)
		if record.Frozen {
			return r.observe(sandboxID, StatusSuspended), true, nil
		}
		return r.observe(sandboxID, StatusPaused), true, nil
	case engine.Stopped:
		r.endpoints.Delete(sandboxID)
		if !record.Started {
			return r.observe(sandboxID, StatusCreated), true, nil
		}
		return r.observe(sandboxID, StatusStopped), true, nil
	}
	if last, ok := r.lastObserved(sandboxID); ok {
		// A canceled caller says nothing of the driver; a read that ran out
		// its time does.
		if !errors.Is(ctx.Err(), context.Canceled) {
			if _, failed := r.stateUnread.LoadOrStore(sandboxID, struct{}{}); !failed {
				slog.WarnContext(ctx, "a sandbox machine's state could not be read; keeping the last state seen", "sandboxId", sandboxID, "lastState", last)
			}
		}
		return last, false, nil
	}
	return "", false, outcomeUnknown(fmt.Errorf("sandbox %s's machine: the %s driver cannot be asked for its state", sandboxID, r.engine.Driver.Name()))
}

// sandbox is the runtime view of a sandbox's machine.
func (r *MachineSandboxRuntime) sandbox(ctx context.Context, sandboxID string, inst machine.Instance, record machineRecord) (*Sandbox, error) {
	status, read, err := r.status(ctx, sandboxID, inst, record)
	if err != nil {
		return nil, err
	}
	sb := r.sandboxView(sandboxID, inst.ID, status, record)
	sb.CreatedAt = inst.Created
	sb.stateHeld = !read
	return sb, nil
}

// sandboxView is a sandbox's machine of ID instance as the runtime reports it.
func (r *MachineSandboxRuntime) sandboxView(sandboxID, instance string, status Status, record machineRecord) *Sandbox {
	return &Sandbox{
		ID:          instance,
		SandboxID:   sandboxID,
		Status:      status,
		Image:       r.snapshotBase(),
		Metadata:    map[string]string{"driver": r.engine.Driver.Name(), "instance": instance},
		Env:         copyMap(record.Env),
		StartedFrom: record.startedFrom(),
	}
}

// GetSandbox is the sandbox's machine. An archived sandbox keeps its machine,
// whose disk is what archiving keeps, but has no box to use until it is
// created again, as a container's has none (powerTarget).
func (r *MachineSandboxRuntime) GetSandbox(ctx context.Context, sandboxID string) (*Sandbox, error) {
	record, err := r.hostedRecord(sandboxID)
	if err != nil {
		return nil, err
	}
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	return r.sandbox(ctx, sandboxID, inst, record)
}

// recordedSandbox is the sandbox's machine as the pool's record has it, with
// no call to the driver, which may not answer while it starts, thaws or
// freezes a machine. A removal drops the record once the machine is gone,
// before the proxy record (removeSandbox). Its status is the one last seen,
// or what the record says where none was: it answers a push, and nothing acts
// on it. It has no creation time, which only the driver knows.
func (r *MachineSandboxRuntime) recordedSandbox(_ context.Context, sandboxID string) (*Sandbox, error) {
	record, err := r.hostedRecord(sandboxID)
	if err != nil {
		return nil, err
	}
	status, seen := r.lastObserved(sandboxID)
	switch {
	case record.Frozen:
		status = StatusSuspended
	case seen:
	case record.Started:
		status = StatusStopped
	default:
		status = StatusCreated
	}
	sb := r.sandboxView(sandboxID, record.Instance, status, record)
	// Never asked of the driver: the status is the one last seen, or the
	// record's.
	sb.stateHeld = true
	return sb, nil
}

// hostedRecord is the machine record of a sandbox of this pool that is not
// archived, and ErrNotFound for any other.
func (r *MachineSandboxRuntime) hostedRecord(sandboxID string) (machineRecord, error) {
	if !r.hostsSandbox(sandboxID) || r.isArchived(sandboxID) {
		return machineRecord{}, ErrNotFound
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err == nil && !ok {
		err = ErrNotFound
	}
	return record, err
}

// ListSandboxes is every sandbox of this pool with a machine, archived ones
// aside. A machine of the pool's disco-vm pool that no sandbox's record names is
// an orphan, which the volume reaper removes (WatchSandboxVolumes).
//
// A machine whose state cannot be read fails the list rather than leaving it
// out: what reads the list takes absence as no machine.
func (r *MachineSandboxRuntime) ListSandboxes(ctx context.Context) ([]*Sandbox, error) {
	sandboxes, _, err := r.readSandboxes(ctx, true)
	return sandboxes, err
}

// unreadSandbox is a sandbox the pool holds, with a record and a machine,
// whose state could not be read, and why.
type unreadSandbox struct {
	sandboxID string
	err       error
}

// Reading every machine of a pool (readSandboxes). Variables so tests can
// shorten them.
var (
	// machineListTimeout bounds the driver's own list of the pool's machines,
	// which comes before the state reads. A caller with a deadline gets a
	// shorter limit (listLimit).
	//
	// The 3 minutes are temporary. The Archil driver's list makes one request
	// per machine, one after another, to read the machine's network policy. A
	// list that runs out of time fails, and the pool then reports no states.
	// If each request takes 300 milliseconds, 3 minutes covers about 600
	// machines. The cost is that one request that never answers holds up the
	// state poll and the status poll for up to 3 minutes. Lower the limit once
	// discobox carries the disco-vm version with discobox-ai/vm#417, whose
	// list does not read network policies.
	machineListTimeout = 3 * time.Minute
	// machineListReadTimeout bounds each machine's state read. A read that
	// times out is the state unknown, as any failed read is (status). It is
	// shorter than machineStateReadTimeout because the resource report lists
	// the pool inside resourceReportTimeout, 30 seconds for the whole report.
	machineListReadTimeout = 5 * time.Second
	// machineListReads is how many of the reads run at once in one listing,
	// so a large pool does not send its provider a request for every machine
	// together. It is not a cap for the pool: the agent's loops each list on
	// their own timer, so several listings can overlap. With 96 machines that
	// do not answer, one listing's reads take three rounds, 15 seconds.
	machineListReads = 32
)

// readSandboxes is ListSandboxes with the sandboxes it holds and could not
// read set apart rather than failing it, for the state channel, which says
// so (ADR 26-12-05-569 §3). It fails when the pool cannot be listed at all.
// With failUnread it also fails on the first sandbox it cannot read, and
// ends the other reads, for a caller that fails on one anyway.
//
// The driver has listLimit to list the pool. A list that times out is
// an error, never an empty list, which would report every machine gone. The
// machines' states are then read in parallel, each
// for machineListReadTimeout at most, so one whose state read gets no answer
// does not hold up the others.
func (r *MachineSandboxRuntime) readSandboxes(ctx context.Context, failUnread bool) ([]*Sandbox, []unreadSandbox, error) {
	ids, err := r.StoredSandboxIDs(ctx)
	if err != nil {
		return nil, nil, err
	}
	limit := listLimit(ctx)
	listCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	instances, err := r.engine.List(listCtx)
	if err != nil {
		if listCtx.Err() != nil && ctx.Err() == nil {
			return nil, nil, fmt.Errorf("the %s driver did not list the pool's machines within %s: %w", r.engine.Driver.Name(), limit.Round(100*time.Millisecond), err)
		}
		return nil, nil, err
	}
	byName := make(map[string]machine.Instance, len(instances))
	for _, inst := range instances {
		byName[inst.Name] = inst
	}
	// Each read fills its own element, so the result keeps the order of ids.
	// One with neither a sandbox nor an error has no record.
	type read struct {
		sandbox *Sandbox
		err     error
	}
	reads := make([]read, len(ids))
	group, readCtx := errgroup.WithContext(ctx)
	group.SetLimit(machineListReads)
	for i, sandboxID := range ids {
		if r.isArchived(sandboxID) {
			continue
		}
		name, err := machineName(sandboxID)
		if err != nil {
			continue
		}
		inst, ok := byName[name]
		if !ok {
			continue
		}
		group.Go(func() error {
			sb, err := r.readSandbox(readCtx, sandboxID, inst)
			reads[i] = read{sandbox: sb, err: err}
			if failUnread {
				return err
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, nil, err
	}
	out := make([]*Sandbox, 0, len(ids))
	var unread []unreadSandbox
	for i, read := range reads {
		switch {
		case read.err != nil:
			unread = append(unread, unreadSandbox{sandboxID: ids[i], err: read.err})
		case read.sandbox != nil:
			out = append(out, read.sandbox)
		}
	}
	return out, unread, nil
}

// listLimit is how long the driver may take to list the pool for ctx's caller:
// machineListTimeout, or half of the time the caller has left if that is
// shorter. The other half is for the state reads and for what the caller does
// with the result. The resource report has 30 seconds (resourceReportTimeout),
// so its list gets 15. The state poll and the status poll have no deadline.
func listLimit(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return min(machineListTimeout, time.Until(deadline)/2)
	}
	return machineListTimeout
}

// readSandbox is one sandbox of readSandboxes: nil when the pool has no
// record of its machine.
func (r *MachineSandboxRuntime) readSandbox(ctx context.Context, sandboxID string, inst machine.Instance) (*Sandbox, error) {
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, machineListReadTimeout)
	defer cancel()
	return r.sandbox(ctx, sandboxID, inst, record)
}

// CreateSandbox makes the sandbox's machine, or makes it again: a spec that
// moved, or a project layer its primary source declares that it was not made
// with, places a new bootstrap in the same machine and restarts it, keeping
// its disk (rebuildInPlace). A create that finds the machine as it is settles
// it and starts it when asked, as a container's does.
func (r *MachineSandboxRuntime) CreateSandbox(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) (*Sandbox, error) {
	sandboxID := ""
	if req != nil {
		sandboxID = strings.TrimSpace(req.SandboxId)
	}
	if sandboxID == "" {
		return nil, errors.New("sandbox ID is required")
	}
	if err := validateCreateRequest(sandboxID, req); err != nil {
		return nil, err
	}
	if _, err := machineName(sandboxID); err != nil {
		return nil, err
	}
	// A machine boots a driver base, which knows nothing of discobox: the
	// agent is what the pool places on it, so a sandbox pinned to no agent
	// has nothing to run.
	if !delivery(req).PlacesAgent() {
		return nil, fmt.Errorf("sandbox %s: %w", sandboxID, ErrUndelivered)
	}
	// A create is an operation the agent owns once it accepts it (ADR
	// 26-12-12-825 §1): a server restart that ends the request does not cut
	// it, and the control plane's next create of the same admission joins it
	// or reads its outcome. It is accepted once it holds the sandbox's power
	// lock and its plan's snapshot, if it waits for one, is built; the steps
	// that follow, settling a create cut short among them, run on the agent's
	// own context.
	return runOp(ctx, &r.sandboxCore, opRun[*Sandbox]{
		id: sandboxID, kind: opCreate, admission: createAdmission(req),
		lock: func(ctx context.Context) (func(), error) { return r.lockPower(ctx, sandboxID, "create") },
		fence: func(ctx context.Context) error {
			if err := r.harnessCreateAllowed(sandboxID, req.HarnessChangeId.Or("")); err != nil {
				return err
			}
			if err := r.authorizeCreateStart(ctx, sandboxID, req); err != nil {
				return err
			}
			// A box its own egress restricts waits for its plan's snapshot
			// before anything is written, so a waiting create changes
			// nothing: its bundle record, which every start reads its pins
			// from, and the archive marker stay as they were, and each retry
			// costs nothing.
			if ownRestricted(req) {
				normalizeSandboxConfig(r.paths, &req.Config)
				return r.awaitRestrictedSnapshot(ctx, sandboxID, req)
			}
			return nil
		},
		joinFence: func(ctx context.Context) error { return r.authorizeCreateStart(ctx, sandboxID, req) },
		stands: func(ctx context.Context) bool {
			_, err := r.GetSandbox(ctx, sandboxID)
			return err == nil
		},
		body: func(ctx context.Context) (*Sandbox, error) {
			return withSourcePull(ctx, func(ctx context.Context) (*Sandbox, error) { return r.createAccepted(ctx, sandboxID, req) })
		},
	})
}

// createAccepted is a create from the point it was accepted, run on the
// agent's own context with the sandbox's power lock held.
func (r *MachineSandboxRuntime) createAccepted(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest) (result *Sandbox, resultErr error) {
	// Before anything reads the machine by its name (GetSandbox, below).
	if err := r.settleCutShortCreate(ctx, sandboxID); err != nil {
		return nil, err
	}
	if err := r.finishSuspend(ctx, sandboxID); err != nil {
		return nil, err
	}
	defer func() {
		if resultErr == nil {
			resultErr = r.finishHarnessChange(sandboxID, req.HarnessChangeId.Or(""))
		}
	}()
	// A create of an archived sandbox is its unarchive: its machine, which
	// archiving kept, is made again from this create as a container would be
	// built, its disk as it stands (ADR 0022 §6).
	unarchive := r.isArchived(sandboxID)
	var existing *Sandbox
	if !unarchive {
		var err error
		if existing, err = r.GetSandbox(ctx, sandboxID); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	if err := assetcache.WriteRecord(r.sandboxRoot(sandboxID), delivery(req)); err != nil {
		return nil, fmt.Errorf("record sandbox %s's bundles: %w", sandboxID, err)
	}
	if err := clearSandboxArchiveMarker(r.sandboxRoot(sandboxID)); err != nil {
		return nil, fmt.Errorf("clear sandbox archive marker: %w", err)
	}
	if existing != nil {
		record, _, err := r.readMachineRecord(sandboxID)
		if err != nil {
			return nil, err
		}
		if record.SpecFingerprint == strings.TrimSpace(optString(req.Config.SpecFingerprint)) {
			sb, done, err := r.resumeCreate(ctx, existing, record, req)
			if err != nil || done {
				return sb, err
			}
			slog.InfoContext(ctx, "making a sandbox machine again in place", "sandboxId", sandboxID,
				"reason", "the project configuration its delivered source declares")
		} else {
			slog.InfoContext(ctx, "making a sandbox machine again in place", "sandboxId", sandboxID,
				"reason", "a spec change", "running", existing.Status == StatusRunning || existing.Status == StatusSuspended)
		}
	}
	// A machine is made at most twice per create, as a container is built:
	// once on the project layer recorded so far, and once more when settling
	// reads a different one from the sandbox's primary source.
	for builds := 0; ; builds++ {
		sb, rebuild, err := r.buildMachine(ctx, sandboxID, req, existing)
		if err != nil || !rebuild {
			return sb, err
		}
		if builds > 0 {
			return nil, fmt.Errorf("sandbox %s: its project layer changed again after its machine was made again for it", sandboxID)
		}
		slog.InfoContext(ctx, "making a sandbox machine again in place", "sandboxId", sandboxID,
			"reason", "the project configuration its delivered source declares")
		existing = sb
	}
}

// resumeCreate is a create that finds the sandbox's machine made from its
// spec: it settles the sources a client delivered since, restarts a running
// machine whose pins moved, and starts one with no start recorded as having
// placed its agent. It reports done unless the machine has to be made again
// for the project layer settling read.
//
// A running machine whose last wait for its agent ended without asking it
// (agentUnseenName) may hold no agent, and only an agent can settle sources.
// So its agent is waited for first, by the restart when its pins moved. A
// create that succeeds says the box came up (ADR 26-12-12-853 §4).
func (r *MachineSandboxRuntime) resumeCreate(ctx context.Context, existing *Sandbox, record machineRecord, req *workerapimodel.PoolSandboxCreateRequest) (*Sandbox, bool, error) {
	sandboxID := existing.SandboxID
	// A lost root, or a guest whose init is recorded lost, runs no agent to
	// wait for or to settle sources with: refused as every start refuses it
	// (startRefusal), whether or not this create asks for a start. An
	// archive clears both, and an unarchive's create does not come here.
	if err := startRefusal(sandboxID, record); err != nil {
		return nil, false, err
	}
	moved, err := r.pinsMoved(sandboxID, existing.ID)
	if err != nil {
		return nil, false, err
	}
	unseen, err := r.agentUnseen(sandboxID)
	if err != nil {
		return nil, false, err
	}
	if unseen && existing.Status == StatusRunning {
		if moved {
			err = r.restartMoved(ctx, sandboxID)
		} else {
			err = r.awaitUnseenAgent(ctx, sandboxID)
		}
		if err != nil {
			return nil, false, err
		}
		moved = false
		if existing, err = r.GetSandbox(ctx, sandboxID); err != nil {
			return nil, false, err
		}
	}
	rebuild, err := r.settleSources(ctx, existing, req)
	if err != nil || rebuild {
		return nil, false, err
	}
	placed, ok, err := r.readPlaced(sandboxID)
	if err != nil {
		return nil, false, err
	}
	// unplaced is a machine no start is recorded as having placed an agent in.
	// A driver may give the same machine another instance ID, and then the
	// placement record names the old one. The machine record names the old one
	// too, so only a machine it names under its current ID is judged here.
	unplaced := record.Instance == existing.ID && (!ok || placed.Container != existing.ID)
	switch {
	case moved && (existing.Status == StatusRunning || existing.Status == StatusSuspended):
		if err := r.restartMoved(ctx, sandboxID); err != nil {
			return nil, false, err
		}
	case createStarts(req) && (existing.Status == StatusCreated || unplaced || unseen):
		// An earlier create made this machine, and its request was lost
		// before the start, or its start failed and stopped the machine, or
		// its wait for the agent ended without asking it and the machine was
		// stopped since, its placement recorded (agentUnseenName). The
		// second one reads stopped, as a sandbox someone stopped does,
		// because machineRecord.Started is set as soon as the machine boots.
		// A machine whose placement is recorded has run. It stays stopped
		// until something uses the sandbox (ADR 26-10-12-711), though the
		// server asks for a start on every create while the sandbox waits
		// for its source.
		if err := r.startLocked(ctx, sandboxID, time.Time{}, false); err != nil {
			return nil, false, err
		}
		sb, err := r.GetSandbox(ctx, sandboxID)
		if err != nil {
			return nil, false, err
		}
		if rebuild, err := r.settleSources(ctx, sb, req); err != nil || rebuild {
			return nil, false, err
		}
	}
	sb, err := r.observedSandbox(ctx, sandboxID)
	return sb, true, err
}

// restartMoved restarts a machine into the bundles its pins moved to, as a
// container is (ADR 26-10-24-953 §1), a frozen one too, as a frozen container
// is replaced. A stopped machine boots on them at its next start.
func (r *MachineSandboxRuntime) restartMoved(ctx context.Context, sandboxID string) error {
	slog.InfoContext(ctx, "restarting sandbox into its moved bundles", "sandboxId", sandboxID)
	if err := r.stopLocked(ctx, sandboxID); err != nil {
		return err
	}
	return r.startLocked(ctx, sandboxID, time.Time{}, false)
}

// pinsMoved reports whether what the sandbox is delivered differs from what
// the pool last placed in its machine, instance.
func (r *MachineSandboxRuntime) pinsMoved(sandboxID, instance string) (bool, error) {
	pins, ok, err := r.deliveredPins(sandboxID)
	if err != nil || !ok {
		return false, err
	}
	placed, ok, err := r.readPlaced(sandboxID)
	if err != nil {
		return false, err
	}
	return !ok || placed.Container != instance || !samePins(placed.Pins, pins), nil
}

// AwaitSnapshot answers where CreateSandbox would wait (awaitRestrictedSnapshot)
// and nil where it would not.
func (r *MachineSandboxRuntime) AwaitSnapshot(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) error {
	if req == nil || !ownRestricted(req) {
		return nil
	}
	return r.awaitRestrictedSnapshot(ctx, strings.TrimSpace(req.SandboxId), req)
}

// awaitRestrictedSnapshot answers a SnapshotPendingError when this create of
// a box its own egress restricts will make its machine from the plan's
// snapshot and that snapshot is not built. A machine it finds is made again
// in place on the root it has (rebuildInPlace), so nothing waits for it.
func (r *MachineSandboxRuntime) awaitRestrictedSnapshot(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest) error {
	if _, err := r.instance(ctx, sandboxID); !errors.Is(err, ErrNotFound) {
		// A machine to make again in place, or an unreadable one the create
		// reports.
		return nil //nolint:nilerr // see above
	}
	// No machine, whether the sandbox is new or its machine was lost:
	// ensureInstance makes one from the snapshot.
	_, _, _, release, err := r.snapshotFor(ctx, req)
	release()
	return err
}

// buildMachine makes the sandbox's machine when it has none, records the
// bootstrap it is placed with, and starts it when the create asks or the
// machine was running. A machine it finds is made again in place: a new
// bootstrap, the same disk, and a restart if it ran (rebuildInPlace). It
// reports a rebuild when the project layer settling read is not the one the
// bootstrap was made with.
func (r *MachineSandboxRuntime) buildMachine(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest, existing *Sandbox) (_ *Sandbox, _ bool, resultErr error) {
	normalizeSandboxConfig(r.paths, &req.Config)
	project, err := r.readProjectLayerRecord(sandboxID)
	if err != nil {
		return nil, false, err
	}
	primary := ""
	if _, hasPrimary := req.Config.Source.Get(); hasPrimary {
		primary = sandboxSources(r.paths, req)[0].slug
	} else {
		project.Project = nil
	}
	project.Source = &primary
	if err := r.writeProjectLayerRecord(sandboxID, project); err != nil {
		return nil, false, err
	}
	r.publishSandboxPhase(ctx, sandboxID, PhasePreparingVolumes)
	proxyEnv, err := r.stageSandbox(ctx, sandboxID, req)
	if err != nil {
		return nil, false, err
	}
	record, _, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return nil, false, err
	}
	r.publishSandboxPhase(ctx, sandboxID, PhaseCreatingContainer)
	// madeRunning is a create of a new sandbox that starts it, decided once:
	// its machine is made running, and started below. Its start finds it up
	// with nothing placed, and places it without starting it again.
	madeRunning := existing == nil && req.Config.Start.Or(true)
	// A machine made running is booting from its create until its start
	// takes it over, as a start's is from before engine.Start ("Running is
	// not ready", REVIEW.md): nothing reads it as ready while it runs with
	// nothing placed. A create that fails before its start has begun its own
	// boot stops it, detached, as a start that fails does: a machine left
	// running with no agent would answer nothing until it was deleted. Once
	// the start has begun its boot (startLocked's beginBoot replaced this
	// one), what fails is the start's to handle: its fail stops the machine,
	// and a caller gone mid-wait leaves the boot going on, detached.
	var madeBoot *sandboxBoot
	stopMade := false
	if madeRunning {
		madeBoot = r.beginBoot(sandboxID)
		defer func() {
			if madeBoot == nil {
				return
			}
			current, booting := r.booting.Load(sandboxID)
			if resultErr != nil && stopMade && booting && current == madeBoot {
				stopCtx, cancel := context.WithTimeout(detach(ctx), machineStopTimeout+time.Minute)
				if err := r.stopMachine(stopCtx, sandboxID); err != nil {
					slog.WarnContext(stopCtx, "stop a sandbox machine made running whose create failed", "sandboxId", sandboxID, "error", err)
				}
				cancel()
			}
			r.endBoot(sandboxID, madeBoot, resultErr)
		}()
	}
	inst, snapshot, startedReason, err := r.ensureInstance(ctx, sandboxID, req, madeRunning)
	if err != nil {
		return nil, false, err
	}
	stopMade = madeRunning
	if record.Instance != inst.ID {
		// Made just now, or found by name after a create that was lost: this
		// machine has not been started by this record.
		made, err := r.createBegun(sandboxID)
		if err != nil {
			return nil, false, err
		}
		kept := machineRecord{Instance: inst.ID, Snapshot: snapshot, StartedReason: startedReason}
		// A machine found under another ID is the same machine, which keeps
		// the imported tree on it; one made just now (its create still marked
		// begun) has nothing of the old one's.
		if !made {
			kept.TreePlaced = record.TreePlaced
		}
		record = kept
	}
	listen, err := r.agentListenAddress(ctx, inst)
	if err != nil {
		return nil, false, err
	}
	doc, err := buildSandboxDocument(r.paths, r.projectID, sandboxID, r.poolID, r.controlPlanePublicKey, r.poolPublicKey(), r.snapshotBase(), r.poolEndpoints, req, proxyEnv, project.Project)
	if err != nil {
		return nil, false, err
	}
	doc.Runtime.AgentRuntime.ListenAddress = listen
	doc.Runtime.AgentRuntime.TLS = r.agentTLS
	user := resolveSandboxUser(r.paths, req)
	record.SpecFingerprint = strings.TrimSpace(optString(req.Config.SpecFingerprint))
	record.Env = envWithSandboxUser(nil, user)
	record.Bootstrap = doc
	if err := r.writeMachineRecord(sandboxID, record); err != nil {
		return nil, false, err
	}
	if err := r.endCreate(sandboxID); err != nil {
		return nil, false, err
	}
	// A frozen machine is restarted on its new bootstrap as a running one
	// is, as a frozen container is replaced running.
	running := existing != nil && (existing.Status == StatusRunning || existing.Status == StatusSuspended)
	if running {
		if err := r.rebuildInPlace(ctx, sandboxID); err != nil {
			return nil, false, err
		}
	} else if !madeRunning {
		// A machine that was down stays down and boots on its new bootstrap
		// at its next start; a create not asked to start leaves it made.
		if !createStarts(req) {
			sb, err := r.observedSandbox(ctx, sandboxID)
			return sb, false, err
		}
		if err := r.startLocked(ctx, sandboxID, time.Time{}, false); err != nil {
			return nil, false, err
		}
	} else {
		if err := r.startLocked(ctx, sandboxID, time.Time{}, false); err != nil {
			return nil, false, err
		}
		if madeBoot != nil {
			// Its start's boot replaced this one, and is what the sandbox
			// is booting on now.
			r.endBoot(sandboxID, madeBoot, nil)
			madeBoot = nil
		}
	}
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil {
		return nil, false, err
	}
	rebuild, err := r.settleSources(ctx, sb, req)
	if err != nil || rebuild {
		return sb, rebuild, err
	}
	sb, err = r.observedSandbox(ctx, sandboxID)
	return sb, false, err
}

// rebuildInPlace makes a running sandbox's machine again on the bootstrap
// now recorded for it: it is stopped and started, and its start places again
// on the root it has — sandbox.json, the agent, its units and pins — so its
// agent boots on what was placed. The caller holds the sandbox's power lock.
func (r *MachineSandboxRuntime) rebuildInPlace(ctx context.Context, sandboxID string) error {
	if err := r.stopLocked(ctx, sandboxID); err != nil {
		return err
	}
	return r.startLocked(ctx, sandboxID, time.Time{}, false)
}

// remakeMachine destroys the sandbox's machine and makes a new one, fresh
// from the driver's base, and records it as made and never started: its
// bootstrap names where the new machine's agent listens. The caller holds
// the sandbox's power lock.
func (r *MachineSandboxRuntime) remakeMachine(ctx context.Context, sandboxID string) error {
	if err := r.removeMachine(ctx, sandboxID); err != nil {
		return err
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoContainer
	}
	inst, _, _, err := r.ensureInstance(ctx, sandboxID, nil, false)
	if err != nil {
		return err
	}
	listen, err := r.agentListenAddress(ctx, inst)
	if err != nil {
		return err
	}
	if err := os.Remove(r.snapshotProvenPath(sandboxID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	record.Instance, record.Started, record.Snapshot, record.StartedReason = inst.ID, false, "", ""
	// A new machine: nothing of the old one's root is left, an imported
	// tree it held included, which a copy still staged places again.
	record.TreePlaced = ""
	record.Bootstrap.Runtime.AgentRuntime.ListenAddress = listen
	if err := r.writeMachineRecord(sandboxID, record); err != nil {
		return err
	}
	return r.endCreate(sandboxID)
}

// rebuildForProjectLayer makes a running sandbox's machine again on the
// project layer now recorded for it, with no create request in hand: the
// bootstrap the pool kept is placed with that layer in it.
func (r *MachineSandboxRuntime) rebuildForProjectLayer(ctx context.Context, sb *Sandbox) error {
	record, ok, err := r.readMachineRecord(sb.SandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	layer, err := r.readProjectLayerRecord(sb.SandboxID)
	if err != nil {
		return err
	}
	record.Bootstrap.Project = layer.Project
	if err := r.writeMachineRecord(sb.SandboxID, record); err != nil {
		return err
	}
	slog.InfoContext(ctx, "making a sandbox machine again in place", "sandboxId", sb.SandboxID,
		"reason", "the project configuration its delivered source declares")
	return r.rebuildInPlace(ctx, sb.SandboxID)
}

// builtProjectLayer is the project layer the machine's recorded bootstrap
// carries.
func (r *MachineSandboxRuntime) builtProjectLayer(_ context.Context, sb *Sandbox) (string, error) {
	record, ok, err := r.readMachineRecord(sb.SandboxID)
	if err != nil || !ok {
		return "", err
	}
	return projectLayerDigest(record.Bootstrap.Project), nil
}

// takesRuntimeConfig is true of every machine: its bootstrap is always made
// naming this pool's key.
func (r *MachineSandboxRuntime) takesRuntimeConfig(_ context.Context, sandboxID string) (bool, error) {
	if !r.hostsSandbox(sandboxID) {
		return false, ErrNotFound
	}
	return true, nil
}

// ensureInstance is the sandbox's machine, made when it has none: from its
// plan's snapshot where there is one (snapshotFor), and otherwise fresh from
// the driver's base, which a nil req always is. It is made at the size req
// sends, which is recorded for a machine made again with no request in hand,
// or else at the size recorded (ADR 26-11-23-445 §§2, 5). It returns the key
// of the snapshot it was made from, empty for none. A create whose answer was
// lost made one already, which is found by its name.
//
// With start, a machine it makes is made running, as a start leaves it
// (engine.CreateOptions.Start, disco-vm ADR 26-11-23-458): the start that follows
// finds it up, with nothing placed, and places it without starting it again
// (startLocked). A create asked to start that fails leaves no machine. A
// machine it finds is returned as it is, running or not.
//
// A create is marked begun before the driver is asked (beginCreate), and
// the mark stands until the caller's machine record names the machine a
// create returned (endCreate). A machine found by
// name while the mark stands is what a create cut short left, finished or
// not: it is destroyed, and made again (ADR 26-12-09-772 §2), and one that
// takes the name during the create (machine.ErrExists) is removed and fails
// the create. One found with no mark (made by a pool agent from before the
// mark) is taken over, as before.
func (r *MachineSandboxRuntime) ensureInstance(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxCreateRequest, start bool) (machine.Instance, string, string, error) {
	size := requestedSize(req)
	if req != nil {
		if err := r.recordBoxSize(sandboxID, size); err != nil {
			return machine.Instance{}, "", "", err
		}
	} else {
		recorded, err := r.recordedBoxSize(sandboxID)
		if err != nil {
			return machine.Instance{}, "", "", err
		}
		size = recorded
	}
	if err := r.awaitSandboxMachine(ctx, sandboxID); err != nil {
		return machine.Instance{}, "", "", err
	}
	if begun, err := r.createBegun(sandboxID); err != nil {
		return machine.Instance{}, "", "", err
	} else if begun {
		if err := r.removeMachine(ctx, sandboxID); err != nil {
			return machine.Instance{}, "", "", err
		}
	}
	inst, err := r.instance(ctx, sandboxID)
	if err == nil {
		return inst, "", "", r.fenced(inst)
	}
	if !errors.Is(err, ErrNotFound) {
		return inst, "", "", err
	}
	name, err := machineName(sandboxID)
	if err != nil {
		return machine.Instance{}, "", "", err
	}
	opts := r.createOptions(name, size.machine())
	if start {
		opts.Start = &engine.StartOptions{Timeout: machineStartTimeout}
	}
	from, snapshot, reason, release, err := r.snapshotFor(ctx, req)
	if err != nil {
		return machine.Instance{}, "", "", err
	}
	defer release()
	if err := r.beginCreate(sandboxID); err != nil {
		return machine.Instance{}, "", "", fmt.Errorf("mark sandbox %s's machine create begun: %w", sandboxID, err)
	}
	if from != "" {
		opts.From = from
		inst, err = r.engine.Create(ctx, opts)
		switch {
		case errors.Is(err, engine.ErrNotFound) || errors.Is(err, machine.ErrNotFound):
			// The snapshot went between its lookup and this create.
			slog.WarnContext(ctx, "a snapshot is gone; making the sandbox's machine fresh", "snapshot", from, "sandboxId", sandboxID)
			opts.From, snapshot, reason = "", "", freshReason(req, "its plan's snapshot was gone when the machine was made")
		case errors.Is(err, machine.ErrUnsupported):
			// The driver will not copy it as asked: a copy keeps its
			// source's size on archil, and the snapshot is not at this
			// box's. Its key holds the size, so this is not expected; a
			// fresh machine at the asked size keeps the box from failing
			// on the driver's refusal (ADR 26-11-23-445 §5).
			slog.WarnContext(ctx, "the driver refuses to make the sandbox's machine from a snapshot; making it fresh", "snapshot", from, "sandboxId", sandboxID, "error", err)
			opts.From, snapshot, reason = "", "", freshReason(req, "the driver refused to copy its plan's snapshot: "+err.Error())
		}
	}
	if opts.From == "" {
		inst, err = r.engine.Create(ctx, opts)
	}
	if errors.Is(err, machine.ErrExists) {
		// The name was free when looked up above, and the power lock is
		// held: what took it during this create (something outside this
		// pool agent, or a create of its own that it lost track of and that
		// finished late) is not known to be finished, and is not taken
		// over (ADR 26-12-09-772 §2). It is
		// removed, the mark stands, and the create fails, for the next
		// create to make the machine.
		if rmErr := r.removeMachine(ctx, sandboxID); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
		return machine.Instance{}, "", "", fmt.Errorf("create sandbox %s's machine: a machine took its name during the create: %w", sandboxID, err)
	}
	if err != nil {
		// A create past the provider's quota fails here, and says so (ADR
		// 26-10-09-106 §4). The mark stands: a driver whose undo did not
		// run left a machine by the name, which the next create or start
		// removes.
		return machine.Instance{}, "", "", fmt.Errorf("create sandbox %s's machine: %w", sandboxID, err)
	}
	// The mark stands until the caller's record names this machine
	// (endCreate): until then the record still names what it replaces.
	return inst, snapshot, reason, nil
}

// createOptions is how every machine of the pool is made, a sandbox's or a
// snapshot build's: isolated as its driver fences a pool (on the pool's
// network, or on none at an edge; PoolFencing), fenced to its hop, with
// its pool URL on and its ingress URL off, both asked strictly, so a driver
// that cannot give the one or withhold the other refuses the machine (ADR
// 26-10-23-551 §4, ADR 26-10-29-481 §4, disco-vm ADR 26-11-14-610). The pool,
// its peer, reaches it at its pool URL alone; an ingress URL would be an
// inbound path from outside the pool that the guest's root answers and the
// pool's fence never sees. It is made at size, each zero field the driver's
// default (ADR 26-11-23-445 §5).
func (r *MachineSandboxRuntime) createOptions(name string, size MachineSize) engine.CreateOptions {
	opts := engine.CreateOptions{Name: name, Egress: r.egress, CPUs: size.CPUs, Memory: size.MemoryBytes}
	opts.URLs.Ingress = machine.URLRequest{Mode: machine.URLOff, Strict: true}
	opts.URLs.Pool = machine.URLRequest{Mode: machine.URLOn, Strict: true}
	opts.Bare = r.bare
	if r.network != "" {
		opts.Networks = []string{r.network}
	}
	return opts
}

// fenced refuses a machine found by name whose egress its driver does not
// report as the runtime's fence: one made before the fence, or by hand,
// would let its sandbox reach around the pool's proxy (ADR 26-10-29-481 §4).
// A machine the runtime makes is fenced by its create, which reads the fence
// back before it returns. An archil machine with its data disk mounted also
// reaches the two hosts Archil adds for the mount, which its driver leaves out
// of the fence it reports; discobox cannot take them away, so they are
// accepted (ADR 26-11-28-634 §1).
func (r *MachineSandboxRuntime) fenced(inst machine.Instance) error {
	if r.egress == nil || sameEgress(inst.Egress, r.egress) {
		return nil
	}
	return fmt.Errorf("sandbox machine %s is not fenced to its pool as this pool fences its sandboxes; delete the sandbox's machine so it is made again", inst.Name)
}

// sameEgress reports whether a machine's fence, as its driver reports it, is
// want: nil is no fence, DNS is closed in both or neither (an empty list
// closes it whatever CloseDNS says, as machine.Egress does), and the allowed
// hosts compare as a set.
func sameEgress(got, want *machine.Egress) bool {
	if got == nil || want == nil {
		return got == want
	}
	closesDNS := func(e *machine.Egress) bool { return e.CloseDNS || len(e.Allow) == 0 }
	if closesDNS(got) != closesDNS(want) {
		return false
	}
	allowed := make(map[string]bool, len(got.Allow))
	for _, host := range got.Allow {
		allowed[strings.ToLower(host)] = true
	}
	for _, host := range want.Allow {
		if !allowed[strings.ToLower(host)] {
			return false
		}
	}
	return len(allowed) == len(want.Allow)
}

// agentListenAddress is where the sandbox agent listens in the machine: the
// address the driver gives the instance's one service, which its URL reaches.
// The driver picks it, the same for every boot of the instance, so it is
// placed in the bootstrap once (disco-vm ADR 0005).
func (r *MachineSandboxRuntime) agentListenAddress(ctx context.Context, inst machine.Instance) (string, error) {
	listen, err := r.engine.Driver.Listen(ctx, inst)
	if err != nil {
		return "", fmt.Errorf("the service address of sandbox machine %s: %w", inst.Name, err)
	}
	address, ok := strings.CutPrefix(listen, "tcp:")
	if !ok || address == "" {
		return "", fmt.Errorf("the %s driver gives machine %s's service %q, and the sandbox agent listens on TCP alone", r.engine.Driver.Name(), inst.Name, listen)
	}
	return address, nil
}

// place puts in the running machine what its agent boots on — sandbox.json,
// and the agent layer when it is not there yet, its units and its pins — and
// runs `discobox-provision apply`, which wires the running machine in place
// and starts the agent (ADR 26-11-23-458). Where it was placed before with
// the same, apply mounts nothing and starts the agent its boot did not. Where
// it was never placed in this instance, or was placed with something else, it
// asks the agent it placed whether that agent wires a machine in place, and
// applies with the agent restarted onto what was placed (§4): the machine is
// started once, and provisioned while it runs. The agent its earlier
// placement left running is stopped before anything is copied, so it applies
// nothing beside the copy (ADR 26-11-28-686).
//
// An agent too old to wire in place (§6) would mount the machine's volumes
// under the services already running on those paths, which only
// discobox-wire.service at a boot, before them, may mount (ADR 26-11-02-023
// §3). For it place reports moved, and then applies nothing and records
// nothing, and the caller restarts the machine onto it.
//
// after is how the machine came to boot on this. Restarted, it is the
// placement after that restart: the machine booted on what was placed, its
// agent started by its own units as a container's does, so it is placed
// again, applies nothing either, and is recorded. A pool agent gone between
// the two leaves the old record, and the next start restarts the machine
// again rather than take it as placed. A restart whose stop was forced may
// have lost what was copied before it, and a record would have every later
// start skip the layer: that placement is returned, for the caller to record
// once the agent has answered.
//
// A guest whose init is not running when it is reached
// (machine.ErrGuestNotRunning) is placed again once its init answers, for as
// long as guestInitWait allows each time: on archil the guest's supervisor
// runs systemd again within seconds of its ending, which every halt before a
// stop does, and a placement that reached the guest in that gap ran nothing
// there (#2276). Only an init that stays gone is recorded as lost
// (recordGuestInitFailure), which every later start refuses until a repair
// (ADR 26-12-07-469).
func (r *MachineSandboxRuntime) place(ctx context.Context, sandboxID string, inst machine.Instance, record machineRecord, after placeAfter) (bool, *placedRecord, error) {
	for attempt := 1; ; attempt++ {
		moved, pending, err := r.placeOnce(ctx, sandboxID, inst, record, after)
		var lost *guestInitLostError
		// A step placeStep cut short has had its whole bound: placed again,
		// it would hold the power lock that long once more.
		var cut *placeStepCut
		if err == nil || !errors.Is(err, machine.ErrGuestNotRunning) || errors.As(err, &lost) || errors.As(err, &cut) {
			return moved, pending, err
		}
		if attempt == guestInitPlacements {
			return false, nil, r.recordGuestInitFailure(ctx, sandboxID, err)
		}
		slog.WarnContext(ctx, "a sandbox machine's guest init was not running as it was placed; waiting for it to run again", "sandboxId", sandboxID, "attempt", attempt, "error", err)
		if waitErr := r.awaitGuestInit(ctx, inst); waitErr != nil {
			// A caller gone says nothing of the guest.
			if ctx.Err() != nil {
				return false, nil, errors.Join(err, waitErr)
			}
			// Only a guest that kept answering that its init is not
			// running has lost it. One that stopped answering is a
			// stalled outcome, and no verdict that needs a person is
			// recorded from one (ADR 26-12-12-853 §1).
			if !errors.Is(waitErr, machine.ErrGuestNotRunning) {
				return false, nil, outcomeUnknown(errors.Join(err, waitErr))
			}
			return false, nil, r.recordGuestInitFailure(ctx, sandboxID, errors.Join(err, waitErr))
		}
		slog.InfoContext(ctx, "a sandbox machine's guest init runs again; placing it again", "sandboxId", sandboxID)
	}
}

// guestInitPlacements is how many times place tries a guest whose init is
// not running before it records it lost.
const guestInitPlacements = 3

// guestInitWait bounds each wait for a guest's init to run again: disco-vm's
// own wait for systemd to be launched at a start (archil launchLimit). A
// variable so tests can shorten it.
var guestInitWait = time.Minute

// awaitGuestInit waits, for guestInitWait at most, until a command runs in
// the machine's guest, asking once a second.
func (r *MachineSandboxRuntime) awaitGuestInit(ctx context.Context, inst machine.Instance) error {
	ctx, cancel := context.WithTimeout(ctx, guestInitWait)
	defer cancel()
	for {
		err := guestAnswers(ctx, r.engine, inst)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the guest's init did not run again within %s (last: %w): %w", guestInitWait, err, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// guestAnswers runs true in the machine's guest.
func guestAnswers(ctx context.Context, e *engine.Engine, inst machine.Instance) error {
	guest, err := e.Guest(ctx, inst)
	if err != nil {
		return err
	}
	code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	if err == nil && code != 0 {
		err = fmt.Errorf("true exited %d", code)
	}
	return err
}

// placeOnce is one placement, as place describes.
func (r *MachineSandboxRuntime) placeOnce(ctx context.Context, sandboxID string, inst machine.Instance, record machineRecord, after placeAfter) (bool, *placedRecord, error) {
	restarted := after != notRestarted
	pins, ok, err := r.deliveredPins(sandboxID)
	if err != nil {
		return false, nil, err
	}
	if !ok {
		return false, nil, fmt.Errorf("sandbox %s: %w", sandboxID, ErrUndelivered)
	}
	agent, ok, err := r.sandboxAgent(ctx, sandboxID)
	if err != nil {
		return false, nil, fmt.Errorf("the agent of sandbox %s's pins %v: %w", sandboxID, pins, err)
	}
	if !ok {
		return false, nil, fmt.Errorf("sandbox %s is pinned to %v, and this pool has no asset cache to place its agent from", sandboxID, pins)
	}
	// A machine takes the pool's setting at every start, since its bootstrap
	// is placed again: a bootstrap that moved with it restarts the machine
	// onto it below (ADR 26-10-29-481 §3).
	if record.Bootstrap.Runtime.AgentRuntime.TLS != r.agentTLS {
		record.Bootstrap.Runtime.AgentRuntime.TLS = r.agentTLS
		// Onto the record as it is now, not the caller's copy, which may be
		// older than what an earlier placement of this start wrote (an
		// imported tree recorded placed).
		current, ok, err := r.readMachineRecord(sandboxID)
		if err != nil {
			return false, nil, err
		}
		if !ok {
			return false, nil, ErrNoContainer
		}
		current.Bootstrap.Runtime.AgentRuntime.TLS = r.agentTLS
		if err := r.writeMachineRecord(sandboxID, current); err != nil {
			return false, nil, err
		}
	}
	bootstrap, version, bootstrapDigest, err := r.renderBootstrap(ctx, sandboxID, record)
	if err != nil {
		return false, nil, err
	}
	// The keypair the agent serves its API over TLS with goes beside it, the
	// one the pool holds now, so a start places one due for renewal anew. It
	// is no part of the bootstrap's digest: a renewed keypair moves nothing
	// the machine must restart for.
	var keypair *sandboxconfig.AgentTLS
	if r.agentTLS {
		material, err := proxyagent.EnsureSandboxMaterial(r.root, r.projectID, r.poolID, sandboxID)
		if err != nil {
			return false, nil, err
		}
		keypair = &material.Agent
	}
	placed, had, err := r.readPlaced(sandboxID)
	if err != nil {
		return false, nil, err
	}
	had = had && placed.Container == inst.ID
	var guest machine.Guest
	if err := placeStep(ctx, sandboxID, "reach the guest", placeStepTimeout, nil, func(ctx context.Context) error {
		guest, err = r.engine.Guest(ctx, inst)
		return err
	}); err != nil {
		return false, nil, err
	}
	// A machine first placed on is refused when its base carries no systemd,
	// which every unit placed below runs under (ADR 26-11-16-619 §4).
	if !had {
		if err := placeStep(ctx, sandboxID, "check the guest for systemd", placeStepTimeout, nil, func(ctx context.Context) error {
			return provisioner.RequireSystemd(ctx, guest)
		}); err != nil {
			return false, nil, fmt.Errorf("sandbox %s's machine: %w", sandboxID, err)
		}
	}
	moved := !restarted && (!had || placed.Layer != agent.Digest || !samePins(placed.Pins, pins) || placed.Bootstrap != bootstrapDigest)
	// The agent already on the machine's disk, started by its units at the
	// boot or by the bootstrap copied below, applies the pins it booted
	// with, and its store's sweep would remove the new layer while it is
	// copied: a placement that moved stops it first (ADR 26-11-28-686 §1).
	if moved {
		if err := placeStep(ctx, sandboxID, "stop the agent placed before", stopAgentTimeout, nil, func(ctx context.Context) error {
			return stopPlacedAgent(ctx, guest)
		}); err != nil {
			return false, nil, fmt.Errorf("stop the agent on sandbox %s's machine before placing: %w", sandboxID, err)
		}
	}
	// An imported tree goes in at the first placement in an instance, with
	// its agent stopped and before apply wires the data root it lands on
	// (ADR 26-12-08-382 §2). The placement after a restart is no first: the
	// one before the restart placed it.
	if !had && !restarted {
		if err := r.placeImportedTree(ctx, sandboxID, inst, guest, record.Bootstrap.Runtime.Sources); err != nil {
			return false, nil, err
		}
	}
	if err := placeStep(ctx, sandboxID, "copy the bootstrap", placeStepTimeout, nil, func(ctx context.Context) error {
		return provisioner.Place(ctx, guest, "/", bootstrapTree(bootstrap, keypair), "", nil)
	}); err != nil {
		return false, nil, fmt.Errorf("place sandbox %s's bootstrap: %w", sandboxID, err)
	}
	if err := r.recordSandboxConfig(sandboxID, version); err != nil {
		return false, nil, err
	}
	reader, writer := io.Pipe()
	go func() {
		// The placement after a restart finds the layer the one before it
		// placed, and its agent running from it: it is not written again.
		writer.CloseWithError(agentlayer.Archive(writer, agent, restarted || had && placed.Layer == agent.Digest, pins, agentlayer.MachineUnits))
	}()
	defer reader.Close()
	var result provisioner.Result
	switch {
	case moved || restarted:
		if err := placeStep(ctx, sandboxID, "copy the agent layer", placeStepTimeout, nil, func(ctx context.Context) error {
			return provisioner.Place(ctx, guest, "/", reader, "", nil)
		}); err != nil {
			return false, nil, fmt.Errorf("place sandbox %s's agent: %w", sandboxID, err)
		}
		if restarted {
			break
		}
		var inPlace bool
		if err := placeStep(ctx, sandboxID, "ask whether the agent wires in place", placeStepTimeout, nil, func(ctx context.Context) error {
			inPlace, err = mountsInPlace(ctx, guest)
			return err
		}); err != nil {
			return false, nil, fmt.Errorf("ask sandbox %s's agent whether it wires its machine in place: %w", sandboxID, err)
		}
		if !inPlace {
			// The unit mounts at the boot the restart makes, and the
			// placement after it applies.
			slog.InfoContext(ctx, "the agent placed in a sandbox machine cannot wire it in place; restarting the machine onto it", "sandboxId", sandboxID)
			return true, nil, nil
		}
		heard := newApplyActivity(agent.Heartbeats)
		err = placeStep(ctx, sandboxID, "apply in place", placeApplyTimeout, heard, func(ctx context.Context) error {
			var runErr error
			result, runErr = provisioner.Run(ctx, guest, machine.ExecRequest{Argv: applyInPlaceCommand}, nil, nil, heard)
			return runErr
		})
	default:
		// The units are copied as every tree is, under the step's bound; the
		// apply after them under the apply's.
		if err := placeStep(ctx, sandboxID, "copy the agent's units", placeStepTimeout, nil, func(ctx context.Context) error {
			return provisioner.Place(ctx, guest, "/", reader, "", nil)
		}); err != nil {
			return false, nil, fmt.Errorf("place sandbox %s's agent: %w", sandboxID, err)
		}
		heard := newApplyActivity(agent.Heartbeats)
		err = placeStep(ctx, sandboxID, "apply", placeApplyTimeout, heard, func(ctx context.Context) error {
			var runErr error
			result, runErr = provisioner.Run(ctx, guest, machine.ExecRequest{Argv: applyCommand}, nil, nil, heard)
			return runErr
		})
	}
	if err != nil {
		tail := strings.TrimSpace(string(result.Stderr))
		if tail != "" {
			err = fmt.Errorf("%w: %s", err, tail)
		}
		// A bus refused after apply's own wait for it is an init that runs
		// and does not answer: lost, not a gap to wait out.
		if !errors.Is(err, machine.ErrGuestNotRunning) && strings.Contains(tail, "Failed to connect to system scope bus via local transport: Connection refused") {
			return false, nil, r.recordGuestInitFailure(ctx, sandboxID, err)
		}
		return false, nil, fmt.Errorf("provision sandbox %s's machine: %w", sandboxID, err)
	}
	placement := placedRecord{Container: inst.ID, Layer: agent.Digest, Pins: pins, Bootstrap: bootstrapDigest}
	// How the pool reaches the agent is what the bootstrap just placed says.
	if err := r.recordAgentTLS(sandboxID, record.Bootstrap.Runtime.AgentRuntime.TLS); err != nil {
		return false, nil, err
	}
	if after == restartedForced {
		// Recorded once its agent answers naming this layer, or naming none
		// where the instance held no other (recordForcedPlacement): were
		// this layer's copy lost, an older agent would answer, naming its
		// own.
		return false, &placement, nil
	}
	return false, nil, r.writePlaced(sandboxID, placement)
}

// placeStepTimeout bounds each step of a placement but its apply: a copy
// into the guest (the bootstrap, the agent layer) or a quick command there.
// Nothing else ends a guest call that never answers, as an archil guest's
// process API can, before the start's request does: the server gives a
// start thirty minutes (poolruntime's defaultPoolAgentStartDeadline), and a
// create, which restarts a machine whose bundles moved, no bound at all
// (callbudget.Tell). The sandbox's power lock, and every exec, update,
// status read and archive of the box queued behind it, would wait on the
// guest that long (#2319). A variable so tests can shorten it.
var placeStepTimeout = 5 * time.Minute

// placeApplySilence is how long a placement's apply may go without writing
// anything before it is cut short, when the agent it runs writes the
// heartbeat (agentlayer.ApplyHeartbeat): from its start, since such an agent
// writes the heartbeat at once, so an exec that never starts or never relays
// a byte is cut here too. An apply that
// heartbeats is cut for running long only at placeApplyCeiling: an apply in place on a machine
// first wired moves the box's data onto its volume, an entry at a time,
// which can take as long as the data is large, and an entry cut short is
// copied again from the start. Its silence is the guest that stopped
// answering. A variable so tests can shorten it.
var placeApplySilence = 5 * time.Minute

// placeApplyCeiling bounds an apply that heartbeats, whatever it writes. The
// guest's binaries are the box's, which can write the heartbeat itself: on a
// create, which has no call budget, nothing else would end an apply a box
// keeps talking through, and it would hold its own power lock, so no secret
// update could revoke its credentials and no archive or delete could run.
// Long enough for a move of any one entry of a box's data a disk copies in
// that time. A variable so tests can shorten it.
var placeApplyCeiling = 2 * time.Hour

// placeApplyTimeout bounds an apply of an agent from before the heartbeat
// (agentlayer.Heartbeats), whose silence says nothing, until it writes one. It is well under the
// server's start budget, or it would never fire on a start. A variable so
// tests can shorten it.
var placeApplyTimeout = 25 * time.Minute

// placeFlushTimeout bounds the flush of an imported tree to the guest's
// disk (placeImportedTree). What it writes back is what the copy left
// dirty, which the guest kernel's dirty-page limit holds to a share of its
// memory however large the tree, so it is sized for a whole guest's dirty
// memory onto a slow disk; it says nothing as it goes, so a guest that
// stops answering in it is cut here, a create having no call budget. A
// variable so tests can shorten it.
var placeFlushTimeout = 25 * time.Minute

// placeStepLogEvery is how often a step of a placement still running is
// logged, with how long it has run. A variable so tests can shorten it.
var placeStepLogEvery = time.Minute

// placeStepCheckEvery is how often placeStep judges whether a step has run
// out its bound. A variable so tests can shorten it.
var placeStepCheckEvery = time.Second

// placeStepCut is why placeStep cut a step short.
type placeStepCut struct{ reason string }

func (c *placeStepCut) Error() string { return c.reason }

// placeStep runs step, one call of a placement into a sandbox machine's
// guest, and cuts it short once it has run for bound; or, for a step that
// may run as long as the data it moves is large (heard, its activity: an
// apply's output, or a copy's progress), once its activity can be judged,
// after placeApplySilence without any, or at placeApplyCeiling, which
// nothing the guest does extends. While it runs past placeStepLogEvery it is
// logged with how long it has run, and what an apply last wrote, and once it
// ends, how it ended: the log says what a slow start waits on. A step cut
// short fails with an error that says so, which fails the start
// (startLocked's fail stops the machine, so the next start places it again).
func placeStep(ctx context.Context, sandboxID, step string, bound time.Duration, heard *stepActivity, run func(context.Context) error) error {
	stepCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	began := time.Now()
	done := make(chan struct{})
	logged := make(chan bool, 1)
	go func() {
		slow := false
		defer func() { logged <- slow }()
		check := time.NewTicker(placeStepCheckEvery)
		defer check.Stop()
		nextLog := began.Add(placeStepLogEvery)
		for {
			select {
			case <-done:
				return
			case now := <-check.C:
				var said activitySeen
				if heard != nil {
					said = heard.seen()
				}
				switch {
				case said.judged && now.Sub(began) >= placeApplyCeiling:
					cancel(&placeStepCut{heard.ceilingReason(step)})
				case said.judged && now.Sub(said.last) >= placeApplySilence:
					cancel(&placeStepCut{heard.silenceReason(step, said)})
				case !said.judged && now.Sub(began) >= bound:
					cancel(&placeStepCut{fmt.Sprintf("%s did not finish within %s", step, bound)})
				}
				if now.Before(nextLog) {
					continue
				}
				nextLog = now.Add(placeStepLogEvery)
				slow = true
				attrs := []any{"sandboxId", sandboxID, "step", step, "runningFor", now.Sub(began).Round(time.Second)}
				if said.judged {
					attrs = append(attrs, "silentFor", now.Sub(said.last).Round(time.Second))
					if said.line != "" {
						attrs = append(attrs, "lastSaid", said.line)
					}
				} else {
					attrs = append(attrs, "bound", bound)
				}
				slog.WarnContext(ctx, "a step of a sandbox machine's placement is still running", attrs...)
			}
		}
	}()
	err := run(stepCtx)
	close(done)
	var cut *placeStepCut
	if err != nil && ctx.Err() == nil && errors.As(context.Cause(stepCtx), &cut) {
		err = fmt.Errorf("%w: %w", cut, err)
	}
	if <-logged {
		slog.InfoContext(ctx, "a slow step of a sandbox machine's placement ended", "sandboxId", sandboxID, "step", step, "took", time.Since(began).Round(time.Second), "error", err)
	}
	return err
}

// applyOutputLineLimit bounds the line of an apply's output placeStep keeps
// to log: the guest's binaries are the box's (pool-agent/REVIEW.md, "What
// the pool reads from a guest is bounded").
const applyOutputLineLimit = 256

// stepActivity is what a step of a placement that may run long does, as
// placeStep judges it: when it last did anything, and whether its silence
// can be judged yet. Two kinds feed it:
//   - an apply's output (newApplyActivity), written by both its streams at
//     once: judged from the start when its agent writes the heartbeat,
//     and otherwise once it has written one, since an agent from before it
//     says nothing as it works; it keeps the last line, for the log.
//   - a copy's progress (newCopyProgress), the bytes the guest takes of a
//     tree the pool streams it: judged from the start. It keeps nothing of
//     them, since the tree is the box's own files.
type stepActivity struct {
	mu    sync.Mutex
	lines bool
	said  activitySeen
	// beat is whether an apply has written the heartbeat.
	beat bool
	// carry is the end of what was written last, so a heartbeat split
	// across two writes is still seen.
	carry []byte
	// partial is the line being written.
	partial []byte
}

// activitySeen is a step's activity as of a moment.
type activitySeen struct {
	judged bool
	last   time.Time
	line   string
}

// newApplyActivity is an apply's output, its agent one that writes the
// heartbeat or not (agentlayer.Agent.Heartbeats).
func newApplyActivity(heartbeats bool) *stepActivity {
	return &stepActivity{lines: true, said: activitySeen{judged: heartbeats, last: time.Now()}}
}

func newCopyProgress() *stepActivity {
	return &stepActivity{said: activitySeen{judged: true, last: time.Now()}}
}

func (o *stepActivity) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	o.said.last = time.Now()
	if !o.lines {
		return len(p), nil
	}
	if !o.beat {
		seen := append(slices.Clip(o.carry), p...)
		o.beat = bytes.Contains(seen, []byte(agentlayer.ApplyHeartbeat))
		o.said.judged = o.said.judged || o.beat
		o.carry = bytes.Clone(seen[max(0, len(seen)-len(agentlayer.ApplyHeartbeat)+1):])
	}
	for _, b := range p {
		if b == '\n' {
			if line := strings.TrimSpace(string(o.partial)); line != "" {
				o.said.line = line
			}
			o.partial = o.partial[:0]
			continue
		}
		if len(o.partial) < applyOutputLineLimit {
			o.partial = append(o.partial, b)
		}
	}
	return len(p), nil
}

func (o *stepActivity) seen() activitySeen {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.said
}

func (o *stepActivity) silenceReason(step string, said activitySeen) string {
	o.mu.Lock()
	beat := o.beat
	o.mu.Unlock()
	switch {
	case o.lines && beat:
		return fmt.Sprintf("%s wrote nothing for %s after its heartbeat (last: %q)", step, placeApplySilence, said.line)
	case o.lines && said.line != "":
		return fmt.Sprintf("%s wrote nothing for %s, and never its agent's heartbeat (last: %q)", step, placeApplySilence, said.line)
	case o.lines:
		return fmt.Sprintf("%s wrote nothing for %s, not even its agent's heartbeat, which it writes as it starts", step, placeApplySilence)
	}
	return fmt.Sprintf("%s moved nothing for %s", step, placeApplySilence)
}

func (o *stepActivity) ceilingReason(step string) string {
	if o.lines {
		return fmt.Sprintf("%s did not finish within %s, heartbeat or not", step, placeApplyCeiling)
	}
	return fmt.Sprintf("%s did not finish within %s", step, placeApplyCeiling)
}

// recordGuestInitFailure records that the sandbox's guest init is gone, so
// every start refuses it until a repair, and logs why: the flag alone says
// nothing of the cause. It is called under the sandbox's power lock.
func (r *MachineSandboxRuntime) recordGuestInitFailure(ctx context.Context, sandboxID string, cause error) error {
	slog.ErrorContext(ctx, "a sandbox machine's guest init is unavailable; it needs a repair", "sandboxId", sandboxID, "error", cause)
	record, ok, err := r.readMachineRecord(sandboxID)
	if err == nil && ok {
		record.GuestRepairNeeded = true
		err = r.writeMachineRecord(sandboxID, record)
	}
	return &guestInitLostError{err: fmt.Errorf("%w: %w", &GuestRepairError{SandboxID: sandboxID}, errors.Join(cause, err))}
}

// guestInitLostError is a guest's init recorded lost (recordGuestInitFailure),
// which place does not try again.
type guestInitLostError struct{ err error }

func (e *guestInitLostError) Error() string { return e.err.Error() }
func (e *guestInitLostError) Unwrap() error { return e.err }

// GuestRepairError refuses a connection to, a start of, or a restart of a
// sandbox whose guest init is recorded lost (machineRecord.GuestRepairNeeded). A guest with no init can
// fail a dial with a plain transport error, an EOF through archil's edge,
// which says nothing of the repair it needs (#2610).
type GuestRepairError struct{ SandboxID string }

func (e *GuestRepairError) Error() string { return guestRepairMessage(e.SandboxID) }
func (e *GuestRepairError) Unwrap() error { return machine.ErrGuestNotRunning }

func guestRepairMessage(sandboxID string) string {
	return fmt.Sprintf("sandbox %s's guest init is unavailable. Run discobox admin box repair %s", sandboxID, sandboxID)
}

// ErrRootLost is a start refused, or failed, because the sandbox's machine
// boots without the service its create set up on its root to run its init
// (machine.ErrGuestInitMissing, recordRootLost). The pool's API carries it as
// a type of its own, so no layer above the pool adds repair advice to it: a
// repair starts the same root.
var ErrRootLost = errors.New("the sandbox machine's root has no service to run its init")

// rootLostError is ErrRootLost with the person's account of it, and the
// driver's error it came from.
type rootLostError struct{ err error }

func (e *rootLostError) Error() string        { return e.err.Error() }
func (e *rootLostError) Unwrap() error        { return e.err }
func (e *rootLostError) Is(target error) bool { return target == ErrRootLost }

// recordRootLost records that the sandbox's machine has lost the service
// that runs its init (machineRecord.RootLost), so every start refuses it with
// rootLostMessage, and logs why. It is called under the sandbox's power lock,
// with a start's error that wraps machine.ErrGuestInitMissing: only that,
// from a start of a machine its create finished, is the driver's settled
// answer. The driver cannot tell a disk its provider lost from a service
// removed in the guest, and neither says the box's work is gone, so the
// message names both causes and leaves the root alone.
//
// A machine the pool froze whose resume found the root lost is frozen no
// longer: the resume ran the driver's check, which leaves it stopped or, on
// archil, running. Left Frozen, the state poll would settle a running one as
// thawed outside the pool and run its after-thaw steps into a guest with no
// init (settleFrozen).
func (r *MachineSandboxRuntime) recordRootLost(ctx context.Context, sandboxID string, cause error) error {
	slog.ErrorContext(ctx, "a sandbox machine boots without the service that runs its init; its provider may have lost its disk", "sandboxId", sandboxID, "error", cause)
	record, ok, err := r.readMachineRecord(sandboxID)
	if err == nil && ok {
		record.RootLost, record.Frozen = true, false
		err = r.writeMachineRecord(sandboxID, record)
	}
	return &rootLostError{err: fmt.Errorf("%s: %w", rootLostMessage(sandboxID), errors.Join(cause, err))}
}

// machineStartFailed is what a start of the sandbox's machine that failed
// with err returns: the root recorded lost where the driver says the guest
// has no service to run its init (recordRootLost), and err otherwise.
func (r *MachineSandboxRuntime) machineStartFailed(ctx context.Context, sandboxID string, err error) error {
	if errors.Is(err, machine.ErrGuestInitMissing) {
		return r.recordRootLost(ctx, sandboxID, err)
	}
	return err
}

// rootLostMessage is what a person is told of a lost root. It names no
// repair, which starts the same disk.
func rootLostMessage(sandboxID string) string {
	return fmt.Sprintf("sandbox %s's machine boots without the service that runs its init, which was set up on its disk when the box was made, so it cannot start. Its provider may have lost the disk, or something in the box removed the service. A repair starts the same disk again, so it cannot put the service back", sandboxID)
}

// startRefusal is why a start of a sandbox whose machine record is record is
// refused before it asks the driver anything, or nil.
func startRefusal(sandboxID string, record machineRecord) error {
	switch {
	case record.RootLost:
		return &rootLostError{err: errors.New(rootLostMessage(sandboxID))}
	case record.GuestRepairNeeded:
		return &GuestRepairError{SandboxID: sandboxID}
	}
	return nil
}

// applyCommand is `discobox-provision apply` on a machine placed before with
// what it is placed now: it mounts nothing, and starts the agent its boot
// did not.
var applyCommand = []string{agentlayer.AgentPath, "provision", "apply"}

// applyInPlaceCommand is apply on a machine whose placement moved: it wires
// the running machine in place, and restarts an agent running on what was
// placed before onto what was placed now (ADR 26-11-23-458 §§2, 4).
var applyInPlaceCommand = []string{agentlayer.AgentPath, "provision", "apply", "--restart-agent"}

// stopAgentCommand stops the agent's units in a machine, the two apply's
// --restart-agent stops (ADR 26-11-28-686 §1). It is the guest's systemd's,
// so it stops the agent whatever version the disk carries. It runs straight
// after a start, which may land mid-boot, so it first waits until systemd's
// bus answers, as awaitSystemdBus does in apply (pool-agent/REVIEW.md, "What
// runs in a machine straight after engine.Start"). systemctl exits 5 where a
// unit it was asked to stop is not loaded, and still stops the others: a
// machine holding neither unit has nothing to stop.
var stopAgentCommand = []string{"/bin/sh", "-c", `i=0
until state=$(systemctl is-system-running 2>/dev/null); [ -n "$state" ] && [ "$state" != offline ]; do
  i=$((i + 1)); [ "$i" -le 240 ] || { echo "systemd did not come up in the machine" >&2; exit 1; }
  sleep 0.25
done
systemctl stop "$@"; code=$?
[ "$code" -eq 5 ] && exit 0
exit "$code"`, "sh", agentlayer.AgentStartUnit, agentlayer.AgentServiceUnit}

// stopAgentTimeout bounds stopAgentCommand (placeOnce's step): a minute for systemd's bus, and
// more than the agent service's stop timeout, systemd's default of 90s, so
// systemd's own kill ends a stop that hangs before the pool gives up on it.
const stopAgentTimeout = 3 * time.Minute

// stopAgentStderrLimit bounds what the pool keeps of the stop's stderr: the
// guest's binaries are the box's (pool-agent/REVIEW.md, "What the pool reads
// from a guest is bounded").
const stopAgentStderrLimit = 4 * 1024

// stopPlacedAgent stops the agent placed in guest before, and the path unit
// that would start it again once a bootstrap lands.
func stopPlacedAgent(ctx context.Context, guest machine.Guest) error {
	stderr := &tailBuffer{limit: stopAgentStderrLimit}
	code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: stopAgentCommand}, nil, io.Discard, stderr)
	switch {
	case err != nil:
		return err
	case code != 0:
		return fmt.Errorf("systemctl stop %s %s: exit %d: %s", agentlayer.AgentStartUnit, agentlayer.AgentServiceUnit, code, stderr.message())
	}
	return nil
}

// mountsInPlaceCommand asks the placed agent whether its apply wires a
// running machine in place (ADR 26-11-23-458 §6): it exits 0 where it does,
// and an agent from before answers its usage, a failure.
var mountsInPlaceCommand = []string{agentlayer.AgentPath, "provision", "can-mount-in-place"}

// mountsInPlace asks the agent placed in guest whether it wires a running
// machine in place. Any exit but 0 is no; only a command that could not be
// run is an error.
func mountsInPlace(ctx context.Context, guest machine.Guest) (bool, error) {
	code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: mountsInPlaceCommand}, nil, io.Discard, io.Discard)
	if err != nil {
		return false, err
	}
	return code == 0, nil
}

// placeAfter is how a machine came to boot on what place puts in it.
type placeAfter int

const (
	// notRestarted is a machine running before the placement.
	notRestarted placeAfter = iota
	// restartedInOrder is a machine restarted onto the placement, stopped in
	// order: what was copied before the restart is on its disk.
	restartedInOrder
	// restartedForced is one whose stop was forced off after its timeout.
	restartedForced
)

// renderBootstrap is sandbox.json as record's bootstrap renders it for the
// sandbox's pinned agent, the version it was rendered as, and its digest,
// which the placement record keeps. A machine is rendered at every placement,
// so the version follows the agent's pin, and a pin that moves it moves the
// digest too (ADR 26-11-24-519 §2).
func (r *MachineSandboxRuntime) renderBootstrap(ctx context.Context, sandboxID string, record machineRecord) ([]byte, sandboxConfigRecord, string, error) {
	version, err := r.sandboxConfigFor(ctx, sandboxID)
	if err != nil {
		return nil, sandboxConfigRecord{}, "", err
	}
	data, err := marshalSandboxDocument(record.Bootstrap, version.APIVersion)
	if err != nil {
		return nil, sandboxConfigRecord{}, "", err
	}
	sum := sha256.Sum256(data)
	return data, version, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// placementCurrent reports whether the pool's record says the machine
// instance holds what the sandbox boots on now: its agent layer, its pins and
// its bootstrap. It reads the pool's own records alone, and asks the machine
// nothing.
func (r *MachineSandboxRuntime) placementCurrent(ctx context.Context, sandboxID, instance string) (bool, error) {
	placed, ok, err := r.readPlaced(sandboxID)
	if err != nil || !ok || placed.Container != instance {
		return false, err
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok {
		return false, err
	}
	_, _, digest, err := r.renderBootstrap(ctx, sandboxID, record)
	if err != nil {
		return false, err
	}
	pins, ok, err := r.deliveredPins(sandboxID)
	if err != nil || !ok || r.agentLayers == nil {
		return false, err
	}
	layer, ok, err := r.agentLayers.AgentLayer(ctx, sandboxID)
	if err != nil || !ok {
		return false, err
	}
	return placed.Layer == layer && samePins(placed.Pins, pins) && placed.Bootstrap == digest, nil
}

// bootstrapTree is sandbox.json where the agent reads it, as a tar placed at
// the machine's root: public, since the sandbox user reads it, and holding no
// secret (its runtime-config document is what carries them). Beside it is the
// keypair the agent serves its API over TLS with, where it does, its key
// root's alone.
func bootstrapTree(data []byte, keypair *sandboxconfig.AgentTLS) io.Reader {
	var buf bytes.Buffer
	tw := configTree(&buf)
	writeTreeFile(tw, "etc/discobox/"+sandboxDocumentName, 0o644, data)
	if keypair != nil {
		agentTLSDir := "etc/discobox/" + sandboxconfig.AgentTLSDirName + "/"
		_ = tw.WriteHeader(&tar.Header{Name: agentTLSDir, Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Unix(0, 0)})
		for _, file := range agentTLSFiles(*keypair) {
			writeTreeFile(tw, agentTLSDir+file.name, int64(file.mode), file.data)
		}
	}
	_ = tw.Close()
	return &buf
}

// configTree starts a tar, placed at a machine's root, of what goes in
// /etc/discobox: its directories, public, as the machine's own are.
func configTree(w io.Writer) *tar.Writer {
	tw := tar.NewWriter(w)
	for _, dir := range []string{"etc/", "etc/discobox/"} {
		_ = tw.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Unix(0, 0)})
	}
	return tw
}

// writeTreeFile adds the regular file name, of mode, to a tree. A tree is
// written to memory, so it never fails.
func writeTreeFile(tw *tar.Writer, name string, mode int64, data []byte) {
	_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(data)), ModTime: time.Unix(0, 0)})
	_, _ = tw.Write(data)
}

// SandboxDialer reaches the sandbox agent at its machine's pool URL, where
// its pool's machine, its peer, reaches it (ADR 26-10-29-481 §1, disco-vm ADR
// 26-11-14-610), over TLS where its
// bootstrap told it to serve TLS (§3). A machine has one service, which is
// the agent's, so no other port in it is reached this way. A sandbox whose
// guest is recorded lost is refused with a GuestRepairError.
func (r *MachineSandboxRuntime) SandboxDialer(ctx context.Context, sandboxID string, port int) (*Dialer, error) {
	if port != SandboxAgentPort {
		return nil, fmt.Errorf("%w: a machine sandbox is reached at its agent alone, not at port %d", ErrUnsupported, port)
	}
	resolve := func(ctx context.Context) (*Dialer, error) {
		record, recorded, err := r.readMachineRecord(sandboxID)
		if err != nil {
			return nil, err
		}
		if recorded && record.GuestRepairNeeded {
			return nil, &GuestRepairError{SandboxID: sandboxID}
		}
		value, ok := r.endpoints.Load(sandboxID)
		if !ok {
			if !r.hostsSandbox(sandboxID) {
				return nil, ErrNotFound
			}
			value, _ = r.endpoints.LoadOrStore(sandboxID, &machineEndpointCache{})
		}
		cache, _ := value.(*machineEndpointCache)
		endpoint, err := r.agentEndpoint(ctx, sandboxID, cache)
		if err != nil {
			return nil, err
		}
		dial, err := urlDialer(*endpoint)
		if err != nil {
			return nil, err
		}
		if dial, err = r.agentDialer(sandboxID, dial); err != nil {
			return nil, err
		}
		connect := dial.DialContext
		dial.DialContext = func(ctx context.Context) (net.Conn, error) {
			conn, err := connect(ctx)
			if err != nil {
				cache.endpoint.CompareAndSwap(endpoint, nil)
				// A machine its provider paused since the last poll still
				// reads as running here, and its URL may still resolve:
				// the dial is what finds it. Forgotten, the next use takes
				// the power lock and reads its state, which resumes it
				// (answersRunning).
				if ctx.Err() == nil {
					r.observed.Delete(sandboxID)
				}
			}
			return conn, err
		}
		return dial, nil
	}
	dial, err := resolve(ctx)
	if err != nil || dial.credential == nil {
		return dial, err
	}
	return &Dialer{resolve: resolve}, nil
}

// A lifecycle change drops this cache entry. Lookups still in flight may
// finish against it without publishing an endpoint for the next boot.
type machineEndpointCache struct {
	endpoint atomic.Pointer[machine.Endpoint]
	lookup   singleflight.Group
}

// agentEndpoint returns the pool URL of a running sandbox machine and any
// edge credential, refreshing it in the 30 seconds before it expires.
func (r *MachineSandboxRuntime) agentEndpoint(ctx context.Context, sandboxID string, cache *machineEndpointCache) (*machine.Endpoint, error) {
	if endpoint := cache.endpoint.Load(); endpoint != nil &&
		(endpoint.Credential == nil || time.Until(endpoint.Credential.Expires) > 30*time.Second) {
		return endpoint, nil
	}
	result := cache.lookup.DoChan("", func() (any, error) {
		if endpoint := cache.endpoint.Load(); endpoint != nil {
			if endpoint.Credential == nil || time.Until(endpoint.Credential.Expires) > 30*time.Second {
				return endpoint, nil
			}
		}
		if !r.hostsSandbox(sandboxID) {
			return nil, ErrNotFound
		}
		// Waiters have independent deadlines. Bound the shared provider lookup
		// separately so one caller leaving cannot abort the refresh for others.
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		inst, err := r.instance(lookupCtx, sandboxID)
		if err != nil {
			return nil, err
		}
		endpoint, err := r.engine.URL(lookupCtx, inst, machine.URLPool)
		if err != nil {
			return nil, err
		}
		if r.engine.Driver.Capabilities().URLs.Credential && endpoint.Credential == nil {
			return nil, errors.New("the driver gave the sandbox's pool URL without its edge credential")
		}
		cache.endpoint.Store(&endpoint)
		return &endpoint, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-result:
		if result.Err != nil {
			return nil, result.Err
		}
		endpoint, _ := result.Val.(*machine.Endpoint)
		return endpoint, nil
	}
}

// urlDialer opens a connection to a machine's pool URL. The dial negotiates
// TLS at an HTTPS endpoint, and the transport speaks HTTP/1.1 over it.
func urlDialer(endpoint machine.Endpoint) (*Dialer, error) {
	u, err := url.Parse(endpoint.URL)
	if err != nil {
		return nil, err
	}
	if credential := endpoint.Credential; credential != nil {
		if u.Scheme != "https" || u.Hostname() == "" {
			return nil, errors.New("a sandbox's credentialed pool URL must use HTTPS")
		}
		if err := sandboxconfig.ValidateEdgeCredential(credential.Header, credential.Token); err != nil {
			return nil, fmt.Errorf("the sandbox's pool URL has an invalid edge credential: %w", err)
		}
		if !time.Now().Before(credential.Expires) {
			return nil, errors.New("the sandbox's pool URL has an expired edge credential")
		}
	}
	host := u.Hostname()
	port := u.Port()
	switch u.Scheme {
	case "http":
		if port == "" {
			port = "80"
		}
	case "https":
		if port == "" {
			port = "443"
		}
	default:
		return nil, fmt.Errorf("a machine's URL %q is neither http nor https", endpoint.URL)
	}
	address := net.JoinHostPort(host, port)
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if u.Scheme == "http" {
		return &Dialer{DialContext: func(ctx context.Context) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", address)
		}}, nil
	}
	tlsDialer := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
	return &Dialer{
		DialContext: func(ctx context.Context) (net.Conn, error) {
			return tlsDialer.DialContext(ctx, "tcp", address)
		},
		edgeHost:   u.Host,
		credential: endpoint.Credential,
	}, nil
}

// machineAgentPollInterval paces that wait: every pass is a request over the
// network to the machine's URL.
const machineAgentPollInterval = 250 * time.Millisecond

// errAgentNeverUp is a box's agent that never answered: its machine stopped
// first, or the wait ran out while the pool could still see the box (a
// machine's provider, or a container's daemon, answered for it). PowerOutcome
// reads it as failed, whatever error the last health check left with it (ADR
// 26-12-12-853 §1). Until a machine made from a snapshot has answered once it
// blames the snapshot (ADR 26-11-03-986 §6); nothing else of a start does, a
// failed placement included, which the pool or a moment of the box's may
// cause.
var errAgentNeverUp = errors.New("the sandbox agent did not come up")

// waitForSandboxAgent waits for the agent of a machine just started to answer
// at its URL, or for the machine to stop.
//
// A wait that runs out is errAgentNeverUp only if its last pass asked the
// agent while the provider answered for the machine. Otherwise the pool does
// not know whether the agent came up. The error is then what stopped the pool
// from asking, and PowerOutcome classifies it: a provider that did not answer
// is stalled, and one that refused is failed (ADR 26-12-12-853 §1). Neither
// blames a snapshot. A wait that its caller's context ended is not marked
// either, and its outcome is unknown whatever its last pass found: it says
// nothing of the agent.
func (r *MachineSandboxRuntime) waitForSandboxAgent(callerCtx context.Context, sandboxID string) error {
	ctx, cancel := context.WithTimeout(callerCtx, r.agentReadyBound())
	defer cancel()
	var lastErr error
	// asked is whether the last pass asked the agent while the provider
	// answered for the machine.
	asked := false
	// notAsked records a pass that did not. One cut by the end of the wait says
	// nothing of the provider, so what the pass before it found stands.
	notAsked := func(err error) {
		if ctx.Err() == nil {
			asked = false
		}
		if !asked {
			lastErr = err
		}
	}
	// neverUp ends the wait knowing that the agent did not come up.
	neverUp := func(err error) error {
		if removeErr := fsdurable.Remove(r.agentUnseenPath(sandboxID)); removeErr != nil {
			slog.WarnContext(ctx, "remove the mark that a sandbox's agent was not asked", "sandboxId", sandboxID, "error", removeErr)
		}
		return fmt.Errorf("%w: %w", errAgentNeverUp, err)
	}
	for {
		sb, err := r.readForAgentWait(ctx, sandboxID)
		if errors.Is(err, ErrNotFound) {
			// Deleted or archived under the boot: its agent is never coming,
			// and spinning on it would hold the boot mark for minutes.
			return err
		}
		if err != nil {
			notAsked(err)
		} else if err := sandboxAgentTerminalStateError(sb); err != nil {
			return neverUp(err)
		} else if dial, err := r.SandboxDialer(ctx, sandboxID, SandboxAgentPort); err != nil {
			notAsked(err)
		} else if err := agentHealthForWait(ctx, dial); err == nil {
			return r.markAgentAnswered(sandboxID)
		} else if ctx.Err() != nil {
			// The end of the wait cut the check, so the agent was not heard,
			// and the provider may have gone while it ran.
			notAsked(outcomeUnknown(fmt.Errorf("the wait ended during a health check of the sandbox agent: %w", err)))
		} else if sb.stateHeld {
			// The agent did not answer, and nor did the provider when asked
			// for the machine's state: the machine may not be running.
			notAsked(outcomeUnknown(fmt.Errorf("the %s driver cannot be asked for the machine's state: %w", r.engine.Driver.Name(), err)))
		} else {
			asked, lastErr = true, err
		}
		select {
		case <-ctx.Done():
			if asked && callerCtx.Err() == nil {
				return fmt.Errorf("wait for sandbox-agent: %w", neverUp(lastErr))
			}
			if err := fsdurable.WriteFile(r.agentUnseenPath(sandboxID), nil, 0o600); err != nil {
				lastErr = errors.Join(lastErr, fmt.Errorf("mark that the agent was not asked: %w", err))
			}
			if callerCtx.Err() != nil {
				lastErr = outcomeUnknown(lastErr)
			}
			return fmt.Errorf("wait for sandbox-agent: %w", lastErr)
		case <-time.After(machineAgentPollInterval):
		}
	}
}

// readForAgentWait is one pass's read of the machine in waitForSandboxAgent.
// It has a bound of its own, so a provider that hangs is seen as one that does
// not answer before the wait ends.
func (r *MachineSandboxRuntime) readForAgentWait(ctx context.Context, sandboxID string) (*Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, machineStateReadTimeout)
	defer cancel()
	return r.GetSandbox(ctx, sandboxID)
}

// markAgentAnswered records that the agent of a sandbox's machine has
// answered: the mark that it was never asked goes (agentUnseenName), and one
// made from a snapshot is marked proven (snapshotProvenName), once.
func (r *MachineSandboxRuntime) markAgentAnswered(sandboxID string) error {
	if err := fsdurable.Remove(r.agentUnseenPath(sandboxID)); err != nil {
		return err
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok || record.Snapshot == "" || r.snapshotProven(sandboxID) {
		return err
	}
	return fsdurable.WriteFile(r.snapshotProvenPath(sandboxID), nil, 0o600)
}

// stopRefusedSandbox stops a machine whose agent refused the pool's
// runtime-config delivery outright.
func (r *MachineSandboxRuntime) stopRefusedSandbox(ctx context.Context, sandboxID string, refusal error) {
	slog.WarnContext(ctx, "stopping a sandbox that refuses the pool's runtime config", "sandboxId", sandboxID, "error", refusal)
	if err := r.stopMachine(ctx, sandboxID); err != nil {
		slog.WarnContext(ctx, "stop a sandbox that refuses the pool's runtime config", "sandboxId", sandboxID, "error", err)
	}
}

// observedSandbox reads the sandbox back and reports what it sees.
func (r *MachineSandboxRuntime) observedSandbox(ctx context.Context, sandboxID string) (*Sandbox, error) {
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	r.publishSandboxState(ctx, sandboxID, stateFromStatus(sb.Status), sb.StartedFrom)
	return sb, nil
}

// ArchiveSandbox stops the sandbox's machine and keeps it: its disk is the
// durable tree archiving keeps (ADR 0022 §6). What goes is the proxy
// material, which the unarchiving create stages again.
func (r *MachineSandboxRuntime) ArchiveSandbox(ctx context.Context, sandboxID string) error {
	unlock, err := r.lockPowerOp(ctx, sandboxID, "archive")
	if err != nil {
		return err
	}
	defer unlock()
	root := r.sandboxRoot(sandboxID)
	if _, err := os.Stat(root); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("archive sandbox %s: %w", sandboxID, err)
		}
		// The tree is the pool's record, on its own machine's disk, and a
		// pool machine made again has none of what the one before it made.
		// The sandbox's machine is found by its name all the same, and is
		// what archiving has to stop: not found is only for a sandbox with
		// neither, which the control plane takes as nothing to tear down.
		if _, err := r.instance(ctx, sandboxID); err != nil {
			return fmt.Errorf("archive sandbox %s: %w", sandboxID, err)
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			return fmt.Errorf("archive sandbox %s: %w", sandboxID, err)
		}
	}
	// Marked before the machine stops, so nothing starts it in between.
	if err := writeSandboxArchiveMarker(root, time.Now()); err != nil {
		return fmt.Errorf("archive sandbox %s: %w", sandboxID, err)
	}
	if err := os.Remove(r.harnessFencePath(sandboxID)); err != nil && !os.IsNotExist(err) {
		return err
	}
	r.publishSandboxState(ctx, sandboxID, StateStopping, nil)
	if err := r.stopMachine(ctx, sandboxID); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if ok && (record.GuestRepairNeeded || record.RootLost) {
		record.GuestRepairNeeded, record.RootLost = false, false
		if err := r.writeMachineRecord(sandboxID, record); err != nil {
			return err
		}
	}
	return r.removeProxyRecord(ctx, sandboxID)
}

// DeleteSandbox removes the sandbox's machine, its audit trail in the pool
// proxy (ADR 26-11-14-896 §5), its proxy material and its tree, and returns
// only once the machine is gone: the control plane's delete is confirmed
// rather than accepted (ADR 0022 §3).
func (r *MachineSandboxRuntime) DeleteSandbox(ctx context.Context, sandboxID string) error {
	return r.removeSandbox(ctx, sandboxID, true)
}

// reapSandbox removes what a delete does but the sandbox's audit trail, for
// the reapers, as the Docker runtime's does (ADR 26-11-14-896 §5).
func (r *MachineSandboxRuntime) reapSandbox(ctx context.Context, sandboxID string) error {
	return r.removeSandbox(ctx, sandboxID, false)
}

func (r *MachineSandboxRuntime) removeSandbox(ctx context.Context, sandboxID string, purge bool) (resultErr error) {
	unlock, err := r.lockPowerOp(ctx, sandboxID, "removal")
	if err != nil {
		return err
	}
	defer unlock()
	// Before the lock is let go of, and only once the sandbox is gone: a
	// removal that failed leaves it, and a boot of it, to be seen by
	// another process of the pool.
	defer func() {
		if resultErr == nil {
			r.forgetLocks(sandboxID)
		}
	}()
	if err := r.removeMachine(ctx, sandboxID); err != nil {
		return err
	}
	// Once the machine is gone, and before the tree, as the Docker
	// runtime's.
	if purge {
		if err := r.purgeAudit(ctx, sandboxID); err != nil {
			return err
		}
	}
	r.observed.Delete(sandboxID)
	r.stateUnread.Delete(sandboxID)
	r.endpoints.Delete(sandboxID)
	// Before the proxy record: a push looks for this one and not the driver
	// (recordedSandbox).
	if err := fsdurable.Remove(r.machineRecordPath(sandboxID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove sandbox %s's machine record: %w", sandboxID, err)
	}
	if err := r.removeProxyRecord(ctx, sandboxID); err != nil {
		return err
	}
	// A machine pool's sandboxes build on it like any pool's (ADR
	// 26-10-27-767), so a purge takes their images with them here too.
	if err := r.removePublishedImages(sandboxID); err != nil {
		return err
	}
	if err := os.RemoveAll(r.sandboxRoot(sandboxID)); err != nil {
		return fmt.Errorf("remove sandbox data for %s: %w", sandboxID, err)
	}
	return nil
}

// removeMachine destroys the sandbox's machine and confirms it is gone.
func (r *MachineSandboxRuntime) removeMachine(ctx context.Context, sandboxID string) error {
	name, err := machineName(sandboxID)
	if err != nil {
		return err
	}
	if err := r.destroyMachine(ctx, name); err != nil {
		return fmt.Errorf("sandbox %s: %w", sandboxID, err)
	}
	return nil
}

// destroyMachine destroys the pool's machine named name, a sandbox's or a
// snapshot's, and confirms its driver no longer has it. One already gone is
// not an error. The driver's removal is abandoned if ctx ends first, and waits
// for one abandoned before it (driveDown, ADR 26-12-02-430 §2).
func (r *MachineSandboxRuntime) destroyMachine(ctx context.Context, name string) error {
	inst, err := r.engine.Driver.Instance(ctx, name)
	if errors.Is(err, machine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up machine %s: %w", name, err)
	}
	err = r.driveDown(ctx, name, "removal", func(ctx context.Context) error {
		return r.engine.Remove(ctx, inst, true)
	})
	if err != nil {
		return fmt.Errorf("remove machine %s: %w", name, err)
	}
	if _, err := r.engine.Driver.Instance(ctx, name); !errors.Is(err, machine.ErrNotFound) {
		if err == nil {
			err = errors.New("its driver still has it")
		}
		return fmt.Errorf("confirm machine %s is removed: %w", name, err)
	}
	return nil
}

// ExportTree is refused: a machine's tree is its disk, which this pool does
// not read out (deferred, ADR 26-12-08-382 §7). Its import is sandboxCore's,
// shared with a container pool: a container's tree, staged until the create
// places it (placeImportedTree).
func (r *MachineSandboxRuntime) ExportTree(context.Context, string, assetcache.Delivery) (io.ReadCloser, error) {
	return nil, fmt.Errorf("%w: a machine sandbox's tree is its machine's disk, which a machine pool does not export yet", ErrUnsupported)
}

// SyncKnownPools reaps nothing: a machine pool shares no host with another
// pool.
func (r *MachineSandboxRuntime) SyncKnownPools(context.Context, []string, time.Time) error {
	return nil
}

// ClearCache empties the caches of this pool: its proxy's response cache,
// each running sandbox's own, which is on that sandbox's disk and which its
// agent empties in place (sandbox agent's cache/clear), and its snapshots. Nothing is shared
// between machines, so no sandbox is stopped; a stopped one keeps its cache.
func (r *MachineSandboxRuntime) ClearCache(ctx context.Context) ([]string, error) {
	var errs []error
	if err := emptyDir(r.root.ProxyCache(r.projectID, r.poolID)); err != nil {
		errs = append(errs, fmt.Errorf("clear proxy response cache: %w", err))
	}
	sandboxes, err := r.ListSandboxes(ctx)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	for _, sb := range sandboxes {
		if sb.Status != StatusRunning {
			continue
		}
		if err := r.clearSandboxCache(ctx, sb.SandboxID); err != nil {
			errs = append(errs, fmt.Errorf("clear sandbox %s's caches: %w", sb.SandboxID, err))
		}
	}
	if err := r.clearSnapshots(ctx); err != nil {
		errs = append(errs, fmt.Errorf("drop the pool's snapshots: %w", err))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	// Stopped none: the answer's list is required, and empty.
	return []string{}, nil
}

// clearSandboxCache asks the sandbox's agent to empty its caches, with a
// token the pool signs for that alone.
func (r *MachineSandboxRuntime) clearSandboxCache(ctx context.Context, sandboxID string) error {
	ctx, cancel := context.WithTimeout(ctx, runtimeConfigCallTimeout)
	defer cancel()
	token, err := r.poolToken(sandboxID, sandboxconfig.CacheClearScope)
	if err != nil {
		return err
	}
	dial, err := r.SandboxDialer(ctx, sandboxID, SandboxAgentPort)
	if err != nil {
		return err
	}
	target := HTTPURL(SandboxAgentPort, fmt.Sprintf("/api/projects/%s/sandboxes/%s/cache/clear", r.projectID, sandboxID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Transport: dial.Transport()}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

// WatchSandboxVolumes reaps the trees of sandboxes the control plane no
// longer holds, with their machines, and the pool's Git caches, as a
// container pool does (ADR 26-10-01-876), removes the machines of the pool's
// project that no sandbox of this pool names: orphans of a pool whose
// records were lost (ADR 26-10-23-551 §1), and sweeps its snapshots (ADR
// 26-11-03-986 §5). Its first pass is at the agent's start.
func (r *MachineSandboxRuntime) WatchSandboxVolumes(ctx context.Context, logger *slog.Logger, held HeldSandboxes) {
	if logger == nil {
		logger = slog.Default()
	}
	ticker := time.NewTicker(sandboxVolumeReapInterval)
	defer ticker.Stop()
	for {
		// An unheld sandbox goes the way a delete takes it: its machine,
		// proxy material and published images with its tree.
		reapUnheldSandboxVolumes(ctx, r.sandboxesRoot(), held, sandboxVolumeRetention, time.Now(), logger, r.reapSandbox)
		r.reapOrphanMachines(ctx, logger, held, time.Now())
		r.sweepSnapshots(ctx, logger, time.Now())
		r.gitCache.SweepIfDue(ctx, gitCacheSweepInterval, gitcache.Held(held), gitcache.SweepOptions{
			NamespaceRetention: sandboxVolumeRetention,
			CacheRetention:     gitCacheRetention,
		}, time.Now(), logger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// orphanMarkersName is the directory, in the pool's durable state, that
// holds when each orphan machine was first seen, by name.
const orphanMarkersName = "machine-orphans"

// reapOrphanMachines removes the machines of the pool's disco-vm pool that look
// like a sandbox's and that neither a tree of this pool nor a sandbox the
// control plane holds names (reapOrphans). Only a name a generated sandbox ID
// spells is considered (`sbx-` and its whole random part, id.IsGenerated): a
// machine of any other name in the project is nothing this runtime
// made, and is left alone however it got there. One the control
// plane holds is kept: its create finds it by name.
func (r *MachineSandboxRuntime) reapOrphanMachines(ctx context.Context, logger *slog.Logger, held HeldSandboxes, now time.Time) {
	instances, err := r.engine.List(ctx)
	if err != nil {
		logger.Warn("list the pool's machines", "error", err)
		return
	}
	stored, err := r.StoredSandboxIDs(ctx)
	if err != nil {
		logger.Warn("list the pool's sandbox trees", "error", err)
		return
	}
	var found []string
	for _, inst := range instances {
		// Only a name a generated sandbox ID spells back is one: the machine
		// goes through DeleteSandbox under that ID, so a name merely beginning
		// `sbx-`, or one id.Canonical reads as a short ID (`sbx-test`), is no
		// sandbox's and is left alone.
		if sandboxID := id.Canonical(id.PrefixSandbox, inst.Name); sandboxID != inst.Name && id.IsGenerated(sandboxID) {
			found = append(found, inst.Name)
		}
	}
	reapOrphans(ctx, logger, held, stored, now, orphanSweep{
		kind:    "sandbox machine",
		markers: filepath.Join(r.root.PoolData(r.projectID, r.poolID), orphanMarkersName),
		found:   found,
		nameOf: func(sandboxID string) (string, bool) {
			name, err := machineName(sandboxID)
			return name, err == nil
		},
		// The machine goes as a delete takes its sandbox, with what else the
		// pool keeps for it.
		remove: func(ctx context.Context, name string) error {
			return r.reapSandbox(ctx, id.Canonical(id.PrefixSandbox, name))
		},
	})
}

// WatchProxyMaterial reclaims the proxy material of sandboxes with no
// machine, on an interval: there is no event stream to watch.
func (r *MachineSandboxRuntime) WatchProxyMaterial(ctx context.Context, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	ticker := time.NewTicker(proxyMaterialBackstopInterval)
	defer ticker.Stop()
	for {
		r.reconcileSandboxMaterial(ctx, logger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// resumeInBackground resumes a sandbox its provider paused, unless a resume
// of it is already under way: the state poll's reconcile of a pause the pool
// did not make (ADR 26-11-16-619 §5), which can take as long as a start.
//
// One whose resume failed is not tried again by the poll for
// resumeRetryInterval: a provider that refuses it, or pauses it again at once,
// would otherwise be asked every poll. A use still resumes it at once
// (EnsureSandboxRunning).
func (r *MachineSandboxRuntime) resumeInBackground(ctx context.Context, logger *slog.Logger, sandboxID string) {
	if value, ok := r.resumeFailed.Load(sandboxID); ok {
		if failed, ok := value.(time.Time); ok && time.Since(failed) < resumeRetryInterval {
			return
		}
	}
	if _, busy := r.resuming.LoadOrStore(sandboxID, struct{}{}); busy {
		return
	}
	go func() {
		defer r.resuming.Delete(sandboxID)
		if err := r.resumePaused(ctx, sandboxID); err != nil {
			r.resumeFailed.Store(sandboxID, time.Now())
			if ctx.Err() == nil {
				logger.Warn("resume a sandbox machine its provider paused", "sandboxId", sandboxID, "error", err, "retryIn", resumeRetryInterval)
			}
			return
		}
		r.resumeFailed.Delete(sandboxID)
	}()
}

// resumeRetryInterval is how long the state poll waits to resume again a
// sandbox whose resume failed.
const resumeRetryInterval = 5 * time.Minute

// resumePaused starts a sandbox whose machine its provider paused, which
// resumes it with what it held (engine.Start), and places what its agent
// boots on as any start does. Under the power lock it starts only one still
// paused: one stopped since the poll saw it stays stopped.
func (r *MachineSandboxRuntime) resumePaused(ctx context.Context, sandboxID string) error {
	unlock, err := r.lockPower(ctx, sandboxID, "resume")
	if err != nil {
		return err
	}
	defer unlock()
	sb, err := r.powerTarget(ctx, sandboxID)
	if err != nil || sb.Status != StatusPaused {
		return err
	}
	slog.InfoContext(ctx, "resuming a sandbox machine its provider paused", "sandboxId", sandboxID)
	return r.startLocked(ctx, sandboxID, time.Time{}, true)
}

// machineStatePollInterval paces the state channel's look at the pool's
// machines: the driver has no event stream, so a transition nothing here
// made — a machine that powered itself off — is seen by looking. A variable so
// tests can shorten it.
var machineStatePollInterval = 10 * time.Second

// stillStarting reports a read that is no news about a sandbox whose baseline
// is `starting`: its machine is not running yet.
func stillStarting(baseline, read string) bool {
	return baseline == StateStarting && (read == StateStopped || read == StateSuspended)
}

// WatchSandboxStates runs the state channel until ctx ends: each poll
// publishes what changed since the last, and every sandboxStateSyncInterval
// a complete sync. A machine whose state cannot be read is named unread in
// a complete sync, never left out of it, which would report it gone, and a
// delta says nothing of it (ADR 26-12-05-569 §3): the rest of the pool is
// still reported. A poll that cannot list the pool at all publishes nothing.
//
// A complete sync also names unread a sandbox whose create is still running
// and that the poll read no state for (ADR 26-12-23-199 §1).
//
// A sandbox that published a state while a poll was reading is treated as
// unread, since what the poll read of it may be older (stateOrder). The next
// delta compares what it reads with what the sandbox published, and the next
// complete sync reports what it reads.
func (r *MachineSandboxRuntime) WatchSandboxStates(ctx context.Context, logger *slog.Logger, publish func(context.Context, SandboxStateBatch) error) {
	if logger == nil {
		logger = slog.Default()
	}
	if publish == nil {
		return
	}
	r.statePublisher.Store(publish)
	defer r.statePublisher.Store((func(context.Context, SandboxStateBatch) error)(nil))
	ticker := time.NewTicker(machineStatePollInterval)
	defer ticker.Stop()
	last := map[string]string{}
	var synced time.Time
	for {
		r.stateOrder.beginRead()
		sandboxes, unread, err := r.readSandboxes(ctx, false)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("list sandbox machines for the state channel", "error", err)
			}
		} else {
			now := time.Now()
			complete := now.Sub(synced) >= sandboxStateSyncInterval
			sequence, newer, creating := r.stateOrder.endRead(r.runningCreates)
			batch := SandboxStateBatch{Sequence: sequence, Complete: complete, ReportedAt: now.UTC()}
			seen := make(map[string]string, len(sandboxes)+len(unread))
			// An unread sandbox keeps the state last published for it, so a
			// delta neither reports it gone now nor restates it when it
			// reads again unchanged.
			for _, u := range unread {
				if ctx.Err() == nil {
					logger.Warn("read a sandbox machine for the state channel", "sandboxId", u.sandboxID, "error", u.err)
				}
				if state, ok := last[u.sandboxID]; ok {
					seen[u.sandboxID] = state
				}
				if _, published := newer[u.sandboxID]; complete && !published {
					batch.Unread = append(batch.Unread, u.sandboxID)
				}
			}
			var paused, settle []string
			read := make(map[string]string, len(sandboxes))
			for _, sb := range sandboxes {
				switch sb.Status {
				case StatusPaused:
					paused = append(paused, sb.SandboxID)
				case StatusSuspended:
				default:
					settle = append(settle, sb.SandboxID)
				}
				state := stateFromStatus(sb.Status)
				seen[sb.SandboxID], read[sb.SandboxID] = state, state
				if _, published := newer[sb.SandboxID]; published {
					continue
				}
				if !complete && stillStarting(last[sb.SandboxID], state) {
					seen[sb.SandboxID] = StateStarting
					continue
				}
				transition := last[sb.SandboxID] != state && !stillStarting(last[sb.SandboxID], state)
				if complete || transition {
					batch.States = append(batch.States, SandboxStateObservation{SandboxID: sb.SandboxID, State: state, Transition: transition, StartedFrom: sb.StartedFrom})
				}
			}
			// What the next delta compares a sandbox that published during
			// the read with: the latest state it published, which is what it
			// was last reported as, so an older one the poll sent would
			// restate a later start as stopped. A `starting` baseline is kept
			// until the box reads running: a starting box can read stopped or
			// paused, and the poll cannot tell a read taken before the start
			// from one taken after. So a box that booted during the read and
			// powered off before the next poll waits for the next complete
			// sync, as a publish that failed to send does. While it is
			// stopping, what was just read is the baseline.
			for sandboxID, published := range newer {
				got, isRead := read[sandboxID]
				switch {
				case published != StateStopping:
					seen[sandboxID] = published
				case isRead:
					seen[sandboxID] = got
				default:
					if state, ok := last[sandboxID]; ok {
						seen[sandboxID] = state
					}
				}
				if complete {
					batch.Unread = append(batch.Unread, sandboxID)
				}
			}
			// A box whose create is still running may have no machine yet, and
			// publishes no state until it starts one. A sync that read none
			// for it names it, so that it is not reported gone (ADR
			// 26-12-23-199 §1). A delta treats it as any other box.
			for _, sandboxID := range creating {
				if _, isRead := read[sandboxID]; complete && !isRead && !slices.Contains(batch.Unread, sandboxID) {
					batch.Unread = append(batch.Unread, sandboxID)
				}
			}
			for sandboxID, state := range last {
				if _, ok := seen[sandboxID]; !ok && !complete {
					if state == StateStarting {
						seen[sandboxID] = state
						continue
					}
					batch.States = append(batch.States, SandboxStateObservation{SandboxID: sandboxID, State: StateStopped})
				}
			}
			sent := true
			if complete || len(batch.States) > 0 {
				if err := publish(ctx, batch); err != nil {
					sent = false
					if ctx.Err() == nil {
						logger.Warn("publish sandbox machine states", "error", err)
					}
				} else if complete {
					synced = now
				}
			}
			// Kept with nothing to send too: it holds what was read of a
			// sandbox left out above that no poll had sent.
			if sent {
				last = seen
			} else {
				// What a sandbox published stands whether or not this
				// batch got through.
				for sandboxID := range newer {
					if state, ok := seen[sandboxID]; ok {
						last[sandboxID] = state
					}
				}
			}
			// Resumed only once the batch that reports the pause is out: a
			// resume publishes its own states, reported after this batch's
			// time, and the control plane drops a report older than one it
			// holds, so a pause published after them would never be seen.
			for _, sandboxID := range paused {
				r.resumeInBackground(ctx, logger, sandboxID)
			}
			// A machine the pool froze that no longer reads paused is
			// settled after the batch too, for the same reason.
			for _, sandboxID := range settle {
				r.settleFrozenInBackground(ctx, logger, sandboxID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
