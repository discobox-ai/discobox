package sandboxruntime

import (
	"context"
	"crypto/ed25519"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/diagnosticoutbox"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/handover"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
)

// sandboxCore is the half of a runtime that is the same whatever a sandbox
// runs as: the pool's records of each sandbox in its tree (its runtime-config
// document, bundles, project layer, file secrets, harness fence and archive
// marker), the delivery of that document to the sandbox agent, the proxy
// policy and the credentials broker's environment it stages for the sandbox
// (publishCredentialEnvironment), the per-sandbox power lock and boot mark,
// the state and progress sinks, the sources' settling, and the pool's Git
// cache. A container (DockerSandboxRuntime) and a machine
// (MachineSandboxRuntime) each embed one, and give it what only they know
// through boxes.
type sandboxCore struct {
	getRuntimeIntent func(context.Context, string, int64) (sandboxconfig.PublishedSandboxRuntime, error)
	completeSuspend  func(context.Context, string, string, int64) error
	authorizeStart   func(context.Context, string, int64) error
	// boxes is the runtime this core is the shared half of.
	boxes boxes
	// paths judges every path this runtime names inside a sandbox: by the
	// platform its sandboxes run on, the one the pool hosts (ADR 0145 §6).
	paths                 sandboxpath.Paths
	projectID             string
	poolID                string
	controlPlanePublicKey string
	// placedTreeOwners is how many owners other than root an imported tree's
	// `data` and `sources` may state, refused at the import (ImportTree) so a
	// tree this pool's placement would refuse never becomes a box; 0 is no
	// limit. A machine pool's placement gives each owner back
	// (provisioner.MaxTreeOwners); a container's tree is bound, not copied.
	placedTreeOwners int
	// agentTLS is whether this pool's sandboxes' agents serve their API over
	// TLS, which it tells each in its bootstrap as it is made (ADR
	// 26-10-29-481 §3). A sandbox already made is reached as it was made
	// (agentServesTLS).
	agentTLS bool
	// root is where this pool's state is, as this process sees it.
	root layout.Root
	// audit is the pool proxy's audit, which a purge of a sandbox takes its
	// trail from (ADR 26-11-14-896 §5).
	audit AuditPurger
	// gitCache is this pool's cache of Git: one repository per remote, a
	// namespace per sandbox source (ADR 26-10-10-545 §2).
	gitCache *gitcache.Store
	// powerLocks holds, per sandbox, this process's half of its power lock
	// (see powerlock.go).
	powerLocks sync.Map
	// powerWaiters counts, per sandbox, this process's operations waiting for
	// its power lock.
	powerWaiters sync.Map
	// outbox holds the diagnostic snapshots the control plane does not have
	// yet (diagnosticOutbox); diagnosticsMu orders the changes to every
	// sandbox's record of its snapshots (diagnosticsRecord).
	outbox        *diagnosticoutbox.Outbox
	outboxOnce    sync.Once
	diagnosticsMu sync.Mutex
	// proxyRecordLocks holds, per sandbox, this process's half of its
	// proxy-record lock (see powerlock.go).
	proxyRecordLocks  sync.Map
	agentReachability sync.Map
	// powerHandover holds, per sandbox, whether its status last advertised
	// that the control plane may hold its power (ADR 26-10-16-337 §8). A
	// sandbox the poll has not reached since this agent started has no entry,
	// and keeps what its recorded document says.
	powerHandover sync.Map
	// rawSecretsTaken holds, per sandbox, whether its status last advertised
	// that its agent takes raw secrets (ADR 26-10-27-840), as powerHandover
	// does for the power.
	rawSecretsTaken sync.Map
	// secretMetadataTaken holds, per sandbox, whether its status last
	// advertised that its agent takes secret metadata (ADR 26-12-03-730), as
	// rawSecretsTaken does for raw secrets.
	secretMetadataTaken sync.Map
	// signInsTaken holds, per sandbox, whether its agent last said it takes
	// what that metadata says of a sign-in (ADR 26-12-15-359 §5): in its
	// status, or in its health as a document was about to be delivered. One
	// with no entry is taken for older.
	signInsTaken       sync.Map
	sshIdentitiesTaken sync.Map
	// booting holds the boot under way of each sandbox whose box is started
	// and whose sandbox agent has not answered yet (see beginBoot); bootMu
	// orders its changes with the boot marks they hand over.
	booting sync.Map
	bootMu  sync.Mutex
	// bootMarkWarned is when each sandbox's unreadable boot mark was last
	// logged (warnBootMark).
	bootMarkWarned sync.Map
	// background counts the boots, snapshot builds, diagnostic snapshots and
	// accepted power operations under way in this process (AwaitBackground).
	background handover.InFlight
	// ops holds each sandbox's accepted power operation and the outcome kept
	// of its last (operation.go).
	ops opTable
	// agentReadyTimeout bounds a boot's wait for its sandbox agent; zero is
	// sandboxAgentReadyTimeout. Only a test sets it.
	agentReadyTimeout time.Duration
	// statePublisher is the state channel's sink while a watcher is running
	// (see statereport.go). Power operations use it to announce a transition
	// they are about to make.
	statePublisher atomic.Value
	// progressPublisher is the same channel's sink for provisioning progress
	// that has no state transition to hang off — an image pull, above all
	// (see statereport.go, ADR 0039).
	progressPublisher atomic.Value
	// sandboxIdleTimeout is the pool policy's idle timeout, delivered in each
	// sandbox's runtime-config document; zero leaves the sandbox-agent's
	// default (ADR 0108).
	sandboxIdleTimeout time.Duration
	// poolEndpoints is where the pool serves its sandboxes, named in each
	// one's bootstrap: directly, or through the edge it sits behind.
	poolEndpoints sandboxconfig.PoolEndpoints
	// poolEdge is how each sandbox reaches the edge its pool sits behind, as
	// it is now, delivered in each one's runtime-config document (ADR
	// 26-11-16-619 §§2–3); nil on a pool its sandboxes reach directly, or
	// through an edge they dial by name with no credential.
	poolEdge func() *sandboxconfig.RuntimeEdge
	// identityKey is the pool's identity key. It signs runtime-config
	// deliveries, and its public half is in every sandbox's bootstrap
	// (ADR 26-10-08-127 §3).
	identityKey ed25519.PrivateKey
	// runtimeConfigLocks serializes deciding and delivering each sandbox's
	// runtime-config document (see runtimeconfig.go).
	runtimeConfigLocks sync.Map
	// agentLayers is where the agent layer a delivered sandbox is placed
	// with comes from, and agents its extractions (see agentlayer.go).
	agentLayers AgentLayers
	agents      agentExtract
	// snapshots is the snapshot builds under way, and the creates holding a
	// snapshot (snapshot.go).
	snapshots snapshotBuilds
}

// boxes is what sandboxCore asks of the runtime it is the shared half of:
// what a sandbox's box is and how it is reached, which only that runtime
// knows.
type boxes interface {
	ListSandboxes(ctx context.Context) ([]*Sandbox, error)
	GetSandbox(ctx context.Context, sandboxID string) (*Sandbox, error)
	SandboxDialer(ctx context.Context, sandboxID string, port int) (*Dialer, error)
	// takesRuntimeConfig reports whether the sandbox's box was made from a
	// bootstrap that names this pool's key, so its agent takes the pool's
	// runtime-config documents.
	takesRuntimeConfig(ctx context.Context, sandboxID string) (bool, error)
	// waitForSandboxAgent blocks until the agent of a box just started
	// answers, the box reaches a state it will not answer from or is removed,
	// or agentReadyBound passes.
	waitForSandboxAgent(ctx context.Context, sandboxID string) error
	// stopRefusedSandbox stops a box whose agent refused the pool's
	// runtime-config delivery outright, from inside its boot.
	stopRefusedSandbox(ctx context.Context, sandboxID string, refusal error)
	// builtProjectLayer is the digest of the project layer the sandbox's box
	// was made with (projectLayerDigest).
	builtProjectLayer(ctx context.Context, sb *Sandbox) (string, error)
	// rebuildForProjectLayer makes the sandbox's box again on the project
	// layer now recorded for it, with no create request in hand
	// (settleConverged). The caller holds the sandbox's power lock.
	rebuildForProjectLayer(ctx context.Context, sb *Sandbox) error
	// describeRecord adds to pool what the runtime's own record of the
	// sandbox's box says, and the provider calls still abandoned, asking
	// nothing outside this process and its files.
	describeRecord(sandboxID string, pool *sandboxdiagnostic.Pool) error
	// describeProvider is the provider's own view of the sandbox's box. What
	// it read before an error is returned with it.
	describeProvider(ctx context.Context, sandboxID string) (sandboxdiagnostic.Provider, error)
	// guestCommands runs commands in the sandbox's box, or says why none can
	// be run.
	guestCommands(ctx context.Context, sandboxID string) (guestCommand, error)
	// recordRefusalDiagnostic keeps, beside the record that refuses the
	// sandbox's starts (its guest needs a repair, or its root is lost), the
	// diagnostic snapshot of the failure that set it.
	recordRefusalDiagnostic(sandboxID, id string) error
}

// FenceDestinations records the destination rule of req's sandbox and loads
// the pool's rules (destfence) before the sandbox's Git sources are fetched:
// the rules are otherwise loaded when the sandbox is staged, after the image
// and volumes, and a fetch that began beside the create would reach private
// addresses on the first restricted box of a pool.
func (r *sandboxCore) FenceDestinations(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) error {
	if req == nil {
		return nil
	}
	return proxyagent.SetSandboxDestinations(ctx, r.root, r.projectID, r.poolID, strings.TrimSpace(req.SandboxId), destinationRule(req.Destinations))
}
