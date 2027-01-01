package sandbox

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/sourcecache"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// Provider abstracts sandbox runtime environments.
//
// Providers own runtime mechanics only. Application services own persistence,
// orchestration, authorization, and API shape.
type Provider interface {
	PullSource(context.Context, SandboxRef, sourcecache.PullRequest) (sourcecache.Delivery, error)
	// RefreshSource has the pool refresh a delivered source's namespace of
	// its cache from the source's remote (ADR 26-11-24-142 §4).
	RefreshSource(context.Context, SandboxRef, sourcecache.RefreshRequest) (sourcecache.Refresh, error)
	Initialize(ctx context.Context, instance *model.SandboxProviderInstance) error
	Close() error
	Definition() ProviderDefinition
	Status() ProviderStatus
	// Check asks whether the instance reaches what its pools' first create
	// needs (its service's account, a Docker daemon, the host's hypervisor),
	// and makes nothing (ADR 26-11-15-089 §3). An error wrapping
	// ErrPoolNotReachable or ErrProviderNotReachable is nothing answering;
	// any other is a refusal. Mark what does not answer with
	// ErrProviderNotReachable: a check has no pool, so no pool agent to name,
	// and what a provider's build returns too must not be
	// ErrPoolNotReachable, which the sandbox paths wait on.
	Check(ctx context.Context) error
	Reconcile(ctx context.Context) error
	RemoveProject(ctx context.Context, projectID string) error

	List(ctx context.Context) ([]*Sandbox, error)

	// CheckCreateCompatibility probes without creating or starting anything.
	// The create itself must independently bind discovery and dispatch.
	CheckCreateCompatibility(context.Context, SandboxRef) error

	Create(ctx context.Context, ref SandboxRef, state []byte, opts CreateOptions) (*Sandbox, []byte, error)
	// Update applies the mutable subset of a sandbox's configuration to a running
	// instance in place. Only the fields present in UpdateOptions can change.
	Update(ctx context.Context, ref SandboxRef, state []byte, opts UpdateOptions) (*Sandbox, []byte, error)

	// Start, Stop, and Restart instruct the runtime and return only whether the
	// instruction was accepted. They deliberately do not return a Sandbox: the
	// resulting state arrives on the runtime's own reporting channel, because a
	// response cannot express "starting" and because the transitions that matter
	// most — a container dying, a host rebooting — have no request to answer
	// (ADR 0017 §§9–10).
	Start(ctx context.Context, ref SandboxRef, state []byte) ([]byte, error)
	Stop(ctx context.Context, ref SandboxRef, state []byte, timeout time.Duration) ([]byte, error)
	Restart(ctx context.Context, ref SandboxRef, state []byte, timeout time.Duration) ([]byte, error)
	// Suspend freezes a running sandbox whole, its memory kept, until a start
	// or EnsureRunning thaws it (ADR 26-10-16-420 §3). Like Start, Stop and
	// Restart it reports acceptance only. It never stops the sandbox instead:
	// a runtime that cannot freeze it errors — ErrPoolAgentUnsupported for a
	// pool agent from before the operation — and one not running is
	// ErrNotRunning.
	Suspend(ctx context.Context, ref SandboxRef, state []byte) ([]byte, error)
	// PowerDown powers the sandbox down on its own request: it reported itself
	// idle, or asked to sleep (ADR 26-10-16-337 §5). Unlike Stop it is
	// conditional — the runtime asks the sandbox to confirm the reason under
	// its power lock and answers ErrPowerDownRefused when it does not — and it
	// is the runtime's to say what powering down is: a stop for idle always, a
	// freeze for sleep where the runtime can freeze. ErrNotFound means nothing
	// is held by the sandbox's id to power down, never a failure worth sending
	// again: the power reconcile ends on it as on a refusal. It returns the
	// sandbox's earliest pending wake, zero when it has none.
	PowerDown(ctx context.Context, ref SandboxRef, state []byte, reason PowerDownReason) (Wake, []byte, error)

	// Archive tears the sandbox's runtime down and keeps its data: no container
	// and no runtime resources, but whatever durable state the provider holds
	// for it survives, so a later Create reinstantiates the same sandbox rather
	// than a fresh one (ADR 0022 §6).
	Archive(ctx context.Context, ref SandboxRef, state []byte) ([]byte, error)
	// Remove destroys the sandbox and its data, and returns only once the
	// provider has confirmed both are gone. The control plane deletes its row on
	// the strength of that return, so a provider that cannot confirm must error
	// rather than report success (ADR 0022 §3). Keeping the data is Archive's
	// job; there is no option here for it.
	Remove(ctx context.Context, ref SandboxRef, state []byte) ([]byte, error)
	Get(ctx context.Context, ref SandboxRef, state []byte) (*Sandbox, error)
	// EnsureRunning starts the sandbox unless it is running, and returns once
	// the agent inside it answers (ADR 26-10-12-711 §2). It is not Start: a
	// start is an instruction that reports acceptance, and this is the answer
	// to "can a request be forwarded into it now". A sandbox whose runtime
	// holds its data and no container is ErrNoContainer, an archived one
	// ErrArchived, and a pool agent too old to have the operation
	// ErrPoolAgentUnsupported.
	EnsureRunning(ctx context.Context, ref SandboxRef, state []byte) error
	// AcquireHTTPClient leases a client onto the sandbox's routes for the
	// given scopes. use marks every token the lease mints, which is how the
	// runtime learns whether the request may start a stopped sandbox. caller
	// is who the lease is for, which every sandbox agent token it mints names
	// (ADR 26-12-21-903 §1).
	AcquireHTTPClient(ctx context.Context, ref SandboxRef, state []byte, scopes []string, use Use, caller execcaller.Caller) (*transport.HTTPClientLease, error)

	// ExportTree streams the sandbox's durable tree -- the data, workspace, and
	// push-delivered origin repositories that survive a container rebuild -- as
	// a tar archive (ADR 0123 §1). It refuses a running sandbox, because a tar
	// of a live tree is not a consistent one.
	//
	// It does not read its pool out of runtime state alone: with none, it
	// asks the pool ref names. A sandbox whose create never got as far as a
	// runtime has no state to read and still has a tree on the pool its row
	// names -- and is exactly the sandbox somebody wants to export, because it
	// is broken where it is.
	//
	// The stream is the caller's to close, and the walk behind it runs while
	// they read, so a failure part way through arrives as a read error rather
	// than as this call's.
	//
	// delivered is the sandbox's pins. The tree's `data` and `sources` are
	// read by the sandbox agent's export mode, the agent it is pinned to, and
	// an archived sandbox has no container left to name it (ADR 0129 §1).
	ExportTree(ctx context.Context, ref SandboxRef, delivered Delivery, state []byte) (io.ReadCloser, error)
	// ImportTree restores a durable tree onto a pool for a sandbox that has no
	// runtime and, at this point, no row either (ADR 0123 §3). The pool is named
	// rather than read from runtime state for exactly that reason: there is no
	// state yet to read it from. It returns the pool the tree landed on, which
	// is what the caller records on the sandbox it then creates. sandboxPlatform
	// is the platform the tree belongs to, which the pool must host: a tree
	// never lands on another platform (ADR 0145 §8).
	//
	// It writes the tree and nothing else. What it leaves behind is the shape
	// an archived sandbox has, so the ordinary create that follows adopts it
	// the way an unarchive does.
	ImportTree(ctx context.Context, ref SandboxRef, poolID string, sandboxPlatform platform.Platform, tree io.Reader) (string, error)
}

// SandboxRef identifies the sandbox and its project ownership context.
//
// ProjectID is required because many providers use project scope for placement,
// shared caches, VM selection, resource settings, and cleanup.
type SandboxRef struct {
	// StartEpoch fences a start at the pool execution boundary: an explicit
	// start's admission epoch, the wake epoch a scheduled wake was read on
	// (ADR 26-11-15-829 §3), or the epoch a create that asks for a start was
	// decided on. Nil for actions, which have their own policy.
	StartEpoch *int64
	// WakeAt is the wake a scheduled wake's start was made for, as the
	// control plane judged it due: the pool tells the sandbox it boots or
	// thaws, which sets aside every wake due by it whatever its own clock
	// says (ADR 26-12-05-903 §1). Nil for every other start and instruction.
	WakeAt *time.Time
	// SuspendID identifies one successful-freeze completion across lost responses.
	SuspendID    string
	SuspendEpoch int64
	SandboxID    string
	ProjectID    string
	// PoolID is the pool the control plane placed the sandbox in. It is how a
	// sandbox is reached before its provider holds any state for it: a
	// client delivers a new sandbox's source to its pool while the sandbox is
	// still being made (ADR 26-10-10-545 §3). Empty when the caller does not
	// know it, and then only the provider's own state says.
	PoolID string
}

// Sandbox is the runtime provider's view of a sandbox instance.
type Sandbox struct {
	SourceDeliveries map[string]sourcecache.Delivery
	ID               string
	SandboxID        string
	Status           Status
	Image            string
	CreatedAt        time.Time
	StartedAt        *time.Time
	StoppedAt        *time.Time
	Error            string
	Metadata         map[string]string
	Ports            []AssignedPort
	Env              map[string]string
}

// AssignedPort describes a runtime-assigned port mapping.
type AssignedPort struct {
	ContainerPort int
	HostPort      int
	HostIP        string
	Protocol      string
}

// Status is the provider runtime status.
type Status string

const (
	StatusCreated Status = "created"
	StatusRunning Status = "running"
	StatusStopped Status = "stopped"
	StatusFailed  Status = "failed"
	StatusRemoved Status = "removed"
)

// StateEvent reports a provider runtime state change.
type StateEvent struct {
	SandboxID  string
	Status     Status
	Timestamp  time.Time
	Error      string
	ProviderID string
}

// RawSecret is how a raw binding's value is delivered in its sandbox (ADR
// 26-10-27-840): the variable, and sandboxconfig.RawDeliveryEnv or
// RawDeliveryFile.
type RawSecret struct {
	EnvName  string
	Delivery string
}

// CreateOptions configures sandbox creation.
type CreateOptions struct {
	HarnessChangeID string

	PullSources bool
	// SpecFingerprint is the digest of the sandbox's manifest — without the
	// platform pin for a sandbox delivered its platform
	// (SandboxManifest.DeliveredFingerprint). The
	// runtime records it on the container it builds and rebuilds any container
	// whose recorded fingerprint no longer matches, which is how every spec
	// change — bundles, resources, sources, whatever is added later — converges
	// through one mechanism (ADR 0017 §5).
	SpecFingerprint string
	// Start asks the runtime to bring the container up as part of creating it.
	// True only for a sandbox that has never run; a rebuild after the container
	// was lost restores it stopped (ADR 0017 §13).
	Start bool

	Labels map[string]string
	Env    map[string]string
	// Sentinels are the placeholder secret values injected into the sandbox that
	// the pool agent registers with the proxy for runtime swapping.
	Sentinels []string
	// SentinelGrants are, for every sentinel, the grants a request carrying
	// it is held to (ADR 26-11-03-329 §3): one for the binding its row was
	// materialized for, then one for each addition that stacks on it. A
	// request passes when some live grant's lists all allow it (ADR
	// 26-10-27-880 §4). A sentinel with no grants is sent nowhere.
	SentinelGrants map[string][]secretroute.Grant
	// SentinelGenerations is, for every sentinel, its secret's value
	// generation (model.Secret.ValueGeneration): a value the pool's proxy
	// holds of another was replaced, and is dropped rather than sent (#1022).
	SentinelGenerations map[string]string
	// RawSecrets are the sandbox's raw bindings (ADR 26-10-27-840), keyed by
	// the sentinel that is the pool's handle for the value. A raw binding's
	// sentinel is in neither Sentinels nor SecretEnv, since it is never
	// delivered into the sandbox; its grants are in SentinelGrants.
	RawSecrets map[string]RawSecret
	// SecretEnv maps each secret-bound environment variable name to its
	// sentinel placeholder value. Unlike Env, these never ride in the static
	// sandbox.json document (docs/adr/0012 §3) — the provider delivers them
	// through a separate, independently-refreshed channel
	// (/run/discobox/secrets/secrets.json) so a resolved sentinel value can
	// change (rotation, grant approval, OAuth refresh) without touching the
	// sandbox's static config.
	SecretEnv map[string]string
	// SecretMetadata is, per SecretEnv variable, what its credential was
	// recorded to be: scopes and plan, never the credential (ADR
	// 26-12-03-730). It travels with SecretEnv.
	SecretMetadata map[string]sandboxconfig.SecretMetadata
	SSHIdentities  map[string]sandboxconfig.SSHIdentity
	// Egress is the sandbox's effective egress policy (ADR 26-10-01-032),
	// merged from its levels. The provider records it with the pool proxy
	// before the container is built; a later change arrives by Update.
	Egress egress.Policy
	// ProvisionEgress is the egress policy of everything but the sandbox's
	// own level: what provisioning its machine-scoped layers on no sandbox's
	// behalf runs under (store.ProvisionEgress). A pool's Docker runtime
	// builds a snapshot under it (ADR 26-10-16-423 §8).
	ProvisionEgress egress.Policy
	// Gateways are the sandbox's project's gateways (ADR 26-10-16-470),
	// recorded with the pool proxy beside Egress; a later change arrives by
	// Update.
	Gateways []gateway.Route
	// UsageRoutes are the sandbox's harness's usage routes (ADR 26-12-01-953
	// §3), recorded with the pool proxy beside Egress, so the sandbox's model
	// responses are counted from its first; a later change arrives by Update.
	UsageRoutes []modelusage.Route
	// Destinations limits the addresses the pool proxy connects to (ADR
	// 26-12-14-049 §6). A create that must be held to one fails on a pool
	// whose agent takes none.
	Destinations egress.Destinations

	Name        string
	Description *string
	// Tags seed the sandbox's meta file with Description when it has none
	// (ADR 0136): the tags it was created with, or its last reported ones.
	Tags map[string]string
	// MetaName seeds the meta file's name on the same terms (ADR
	// 26-11-16-207 §4). It is not Name, the handle.
	MetaName             *string
	HarnessConfigID      *string
	Model                *string
	ModelServiceTier     *string
	ModelReasoningLevel  *string
	Prompt               []string
	Source               *model.GitSource
	SourceCodeReferences model.SourceCodeReferences
	// SourceDataKey and SourceCodeReferenceDataKeys identify the durable,
	// pool-local data directory shared by sandboxes that use the same source.
	// The provider forwards these opaque keys; it does not derive source
	// identity itself.
	SourceDataKey               string
	SourceCodeReferenceDataKeys map[string]string
	UserName                    *string
	UserUID                     *int
	UserGID                     *int
	UserGroupName               *string
	UserAdditionalGroups        []string
	HomeDirectory               *string
	GitUserName                 *string
	GitUserEmail                *string
	// Skills are the skills the sandbox was created with, forwarded into its
	// bootstrap (ADR 26-10-09-395 §2).
	Skills sandboxconfig.Skills
	// SkillsSources are the directories of its skills sources, in order
	// (ADR 26-10-14-294 §2).
	SkillsSources []model.SkillsSource
	// Features are the repository's, which the bootstrap carries
	// (ADR 26-10-16-423 §4).
	Features map[string]sandboxconfig.Feature
	// Size is the sandbox's size as its create resolved it (ADR
	// 26-11-23-445 §2), which the pool applies as it is; zero is none.
	Size                  Size
	ResolvedHarnessConfig *ResolvedHarnessConfig
	AgentServerURL        string
	OAuthRedirectBase     string
	PoolID                string
	// Platform is the sandbox's, which a pool-backed provider places by: a
	// pool that hosts another platform refuses the sandbox (ADR 0145 §1).
	Platform platform.Platform
	// Delivery is what the sandbox's pool places in it and has it apply (ADR
	// 26-10-16-423 §§7, 13, ADR 26-10-24-953 §§1–2). A pool records it as what
	// the box may fetch from assets.discobox.internal, and places the agent
	// in the box before each start.
	Delivery Delivery
}

// Size is a box's CPU and memory. A zero field is unset.
type Size struct {
	CPUVCPUs    float64
	MemoryBytes int64
}

// IsZero reports a box with no size.
func (s Size) IsZero() bool { return s.CPUVCPUs <= 0 && s.MemoryBytes <= 0 }

// Delivery is what a box is delivered: the agent bundle its pool places in
// it, and the bundles it applies, in order. Nothing says which bundle is
// which. The zero Delivery is none: a sandbox from before bundles, or one
// pinned to something no box can fetch.
type Delivery struct {
	Agent   BundlePin
	Bundles []BundlePin
}

// BundlePin is a bundle as the asset API addresses it: its name and the
// manifest digest a sandbox is pinned to.
type BundlePin struct {
	Name   string
	Digest string
}

// UpdateOptions carries the mutable subset of CreateOptions that can be applied
// to a running sandbox in place. It mirrors the CreateOptions shape; only the
// fields present here may be updated after creation.
type UpdateOptions struct {
	// ReserveHarnessChange fences starts until the matching create applies.
	ReserveHarnessChange string

	// Sentinels replaces the placeholder secret set registered with the proxy for
	// runtime swapping. It mirrors CreateOptions.Sentinels. Nil leaves the set as
	// it is; an empty, non-nil set removes it.
	Sentinels []string
	// SentinelGrants replaces the sentinels' grants along with Sentinels,
	// and is sent whenever Sentinels is. It mirrors
	// CreateOptions.SentinelGrants.
	SentinelGrants map[string][]secretroute.Grant
	// SentinelGenerations replaces the sentinels' value generations along
	// with Sentinels, and is sent whenever Sentinels is. It mirrors
	// CreateOptions.SentinelGenerations.
	SentinelGenerations map[string]string
	// RawSecrets replaces the raw bindings along with Sentinels, and is sent
	// whenever Sentinels is. It mirrors CreateOptions.RawSecrets.
	RawSecrets map[string]RawSecret
	// Egress replaces the sandbox's effective egress policy at the pool proxy,
	// whether or not its container exists. Nil leaves it as it is.
	Egress *egress.Policy
	// Gateways replaces the sandbox's gateways at the pool proxy, as Egress
	// is replaced. Nil leaves them as they are; an empty, non-nil list
	// removes them.
	Gateways []gateway.Route
	// UsageRoutes replaces the sandbox's usage routes at the pool proxy, as
	// Gateways are replaced. Nil leaves them as they are; an empty, non-nil
	// list removes them.
	UsageRoutes []modelusage.Route
	// Destinations replaces the limit on destinations at the pool proxy, as
	// Gateways are replaced. Nil leaves it as it is.
	Destinations *egress.Destinations
	// SecretEnv replaces the sandbox's secret-bound env->sentinel map. It
	// mirrors CreateOptions.SecretEnv. Nil leaves it as it is; an empty,
	// non-nil map removes every variable, as the last sentinel binding going,
	// or turning raw, must.
	SecretEnv map[string]string
	// SecretMetadata replaces the per-variable metadata along with SecretEnv,
	// and is sent, empty rather than left out, whenever SecretEnv is, to a
	// pool that declared it takes it. It mirrors CreateOptions.SecretMetadata.
	SecretMetadata map[string]sandboxconfig.SecretMetadata
	SSHIdentities  map[string]sandboxconfig.SSHIdentity
}

// ResolvedHarnessConfig is the sandbox-local harness configuration captured
// at sandbox create time.
type ResolvedHarnessConfig struct {
	// Credentials are which of the files are credential documents, whose
	// {"$secret": NAME} leaves the box resolves (ADR 26-12-18-506 §2).
	Credentials     harnesscred.Declaration
	ID              string
	Name            string
	Description     string
	RunCommand      []string
	RelaunchCommand []string
	Files           []model.HarnessConfigFile
	// ConfiguredFiles overlays Files by path (docs/adr/0012 §1's Files
	// overlay rule): the files save-back saved, on a config the move has
	// not reached yet (ADR 26-12-18-506 §3). Empty once it has.
	ConfiguredFiles []model.HarnessConfigFile
	// FileOverrides are a person's files (ADR 26-11-04-028), overlaying both
	// sets above by path.
	FileOverrides []model.HarnessConfigFile
	// Secrets are the harness's declared credentials, carried for their
	// Delivery: a file-delivered secret must not also be exported into the
	// harness's environment (harness.SecretDeliveryFile).
	Secrets          []model.HarnessConfigSecret
	Env              map[string]string
	Volumes          []harness.Volume
	AdditionalGroups []string
}

// HTTPAuditQuery narrows a read of one pool proxy's HTTP audit.
type HTTPAuditQuery struct {
	SandboxID string
	Host      string
	Since     time.Time
	// Until keeps records written at or before it, for a reader paging back
	// newest first.
	Until time.Time
	// MinStatus and MaxStatus bound the response status, inclusive; zero
	// leaves that side open.
	MinStatus int
	MaxStatus int
	// Blocked selects refused exchanges when true and admitted ones when
	// false; nil is both.
	Blocked *bool
	// Ascending reads oldest first, for a follower reading forward from Since.
	Ascending bool
	// AfterID reads the records this pool wrote after one already read, in
	// write order, and takes precedence over Since and Until: it is the cursor a follower
	// of this pool's trail uses. IDs are per pool, so it is only meaningful
	// with the pool it came from.
	AfterID auditid.ExchangeID
	Limit   int
}

// DNSAuditFilter narrows a read of the DNS queries one pool answered for its
// sandboxes (ADR 0148). Its fields mean what HTTPAuditQuery's do; Name is the
// name asked, matched exactly.
type DNSAuditFilter struct {
	// ID reads the one query with this ID on the pool asked.
	ID        auditid.DNSQueryID
	SandboxID string
	Name      string
	Since     time.Time
	Until     time.Time
	Ascending bool
	AfterID   auditid.DNSQueryID
	Limit     int
}

// DNSAuditQuery is one DNS query a pool answered and audited: the question,
// and the response code and answers' data, or why there was none.
type DNSAuditQuery struct {
	ID             auditid.DNSQueryID `json:"id"`
	CreatedAt      time.Time          `json:"createdAt"`
	SandboxID      string             `json:"sandboxId"`
	Name           string             `json:"name"`
	Type           string             `json:"type"`
	RCode          string             `json:"rcode"`
	Answers        []string           `json:"answers"`
	DurationMillis int64              `json:"durationMillis"`
	Error          string             `json:"error,omitempty"`
}

// SOCKSAuditFilter narrows a read of the SOCKS and SSH events one pool's proxy
// audited. Its fields mean what HTTPAuditQuery's do; Host is the destination
// host, at any port unless written host:port.
type SOCKSAuditFilter struct {
	// ID reads the one event with this ID on the pool asked.
	ID        auditid.SOCKSEventID
	SandboxID string
	Host      string
	Since     time.Time
	Until     time.Time
	// Blocked selects events that were refused or failed when true and the
	// rest when false; nil is both.
	Blocked   *bool
	Ascending bool
	AfterID   auditid.SOCKSEventID
	Limit     int
}

// SOCKSAuditEvent is one thing a sandbox's SOCKS connection did through its
// pool: the connect, or on SSH the pool terminated, the host-key check, a key
// offered, a command run or a refusal.
type SOCKSAuditEvent struct {
	ID                 auditid.SOCKSEventID `json:"id"`
	CreatedAt          time.Time            `json:"createdAt"`
	SandboxID          string               `json:"sandboxId"`
	Operation          string               `json:"operation"`
	Host               string               `json:"host"`
	Port               int                  `json:"port"`
	Allowed            bool                 `json:"allowed"`
	BlockedReason      string               `json:"blockedReason,omitempty"`
	Detail             string               `json:"detail,omitempty"`
	HostKeyFingerprint string               `json:"hostKeyFingerprint,omitempty"`
	BindingID          string               `json:"bindingId,omitempty"`
	ConnectionID       string               `json:"connectionId,omitempty"`
}

// HTTPAuditArtifact is a body or upgraded stream recorded beside an audited
// exchange, still being read. Closing it releases whatever reaches the pool.
type HTTPAuditArtifact struct {
	Body        io.ReadCloser
	Format      string
	ContentType string
	// TruncatedFrom is the size the artifact had before the pool's spool
	// budget cut it to its head, and zero when it is whole (ADR 26-10-08-698
	// §6).
	TruncatedFrom int64
}

// HTTPAuditExchange is one HTTP exchange a pool proxy audited. Headers and
// bodies stay on the pool.
type HTTPAuditExchange struct {
	ID             auditid.ExchangeID `json:"id"`
	CreatedAt      time.Time          `json:"createdAt"`
	SandboxID      string             `json:"sandboxId"`
	Method         string             `json:"method"`
	URL            string             `json:"url"`
	Host           string             `json:"host"`
	Status         int                `json:"status"`
	DurationMillis int64              `json:"durationMillis"`
	Blocked        bool               `json:"blocked"`
	BlockedReason  string             `json:"blockedReason,omitempty"`
	CacheHit       bool               `json:"cacheHit"`
	// SwappedSecretIDs are the secrets whose values were swapped into the
	// request, by ID, for every kind of sentinel (ADR 26-10-01-240). Empty from
	// a pool agent that predates it. Omitted when empty: the API field is
	// optional, where an empty list and an absent one say the same, and a nil
	// slice must not reach the API's decoder as null.
	SwappedSecretIDs []string `json:"swappedSecretIds,omitempty"`
	// RawBindingIDs are the raw bindings whose values the request carried,
	// matched rather than swapped (ADR 26-10-27-840 §5); their secrets are in
	// SwappedSecretIDs too. Omitted when empty, as SwappedSecretIDs is.
	RawBindingIDs    []string `json:"rawBindingIds,omitempty"`
	RequestBodyBytes int64    `json:"requestBodyBytes"`
	ResponseBytes    int64    `json:"responseBytes"`
	Upgrade          bool     `json:"upgrade"`
	UpgradeType      string   `json:"upgradeType,omitempty"`
	// Tunnel is what the proxy saw of a passthrough CONNECT it spliced unread
	// (ADR 26-10-31-819 §4); nil on every other row, and from a pool agent
	// that predates passthrough.
	Tunnel *HTTPAuditTunnel `json:"tunnel,omitempty"`
	// Usage is the model response's tokens, as the pool's proxy read them
	// from its recording (ADR 26-12-01-953 §2); nil for an exchange on no
	// declared usage route, and from a pool agent that predates them.
	Usage *HTTPAuditUsage `json:"usage,omitempty"`
}

// HTTPAuditUsage is a model response's tokens on its audit record.
type HTTPAuditUsage struct {
	State            string `json:"state"`
	Format           string `json:"format,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Model            string `json:"model,omitempty"`
	ResponseID       string `json:"responseId,omitempty"`
	InputTokens      int64  `json:"inputTokens,omitempty"`
	CacheReadTokens  int64  `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int64  `json:"cacheWriteTokens,omitempty"`
	OutputTokens     int64  `json:"outputTokens,omitempty"`
	ReasoningTokens  int64  `json:"reasoningTokens,omitempty"`
}

// HTTPAuditWebSocketResponse is one model response a WebSocket connection
// carried, by its message's position in the connection's recording.
type HTTPAuditWebSocketResponse struct {
	CreatedAt time.Time      `json:"createdAt"`
	Position  int64          `json:"position"`
	Usage     HTTPAuditUsage `json:"usage"`
}

// HTTPAuditTunnel is one row of a passthrough tunnel: its open row, its close
// row, or the one row of a dial that failed. Nothing inside the tunnel is in
// it.
type HTTPAuditTunnel struct {
	ID                 string   `json:"id"`
	Phase              string   `json:"phase"`
	Entry              string   `json:"entry,omitempty"`
	DialedAddress      string   `json:"dialedAddress,omitempty"`
	UpstreamProxy      string   `json:"upstreamProxy,omitempty"`
	TLS                bool     `json:"tls"`
	ServerName         string   `json:"serverName,omitempty"`
	ALPN               []string `json:"alpn,omitempty"`
	TLSVersions        []string `json:"tlsVersions,omitempty"`
	ServerNameMismatch bool     `json:"serverNameMismatch"`
	C2SBytes           int64    `json:"c2sBytes,omitempty"`
	S2CBytes           int64    `json:"s2cBytes,omitempty"`
	ClosedBy           string   `json:"closedBy,omitempty"`
	Error              string   `json:"error,omitempty"`
}

// HTTPAuditExchangeDetail is one audited exchange in full: every field the
// pool's proxy recorded about it, rather than the summary a list carries
// (ADR 0130 §5). The bodies and any upgraded stream stay on the pool and are
// read with OpenHTTPAuditArtifact; the Recorded flags say which of them exist.
//
// Headers are redacted by the recorder as it writes them, so a credential the
// proxy swapped into a request was never in the row this returns.
type HTTPAuditExchangeDetail struct {
	HTTPAuditExchange
	EnqueuedAt      time.Time           `json:"enqueuedAt"`
	WrittenAt       time.Time           `json:"writtenAt"`
	RequestHeaders  map[string][]string `json:"requestHeaders"`
	ResponseHeaders map[string][]string `json:"responseHeaders"`
	// RequestHeadersTruncated and ResponseHeadersTruncated are a header set
	// the proxy kept only the smallest values of, past what an audit row
	// keeps.
	RequestHeadersTruncated  bool     `json:"requestHeadersTruncated,omitempty"`
	ResponseHeadersTruncated bool     `json:"responseHeadersTruncated,omitempty"`
	AppliedRuleID            string   `json:"appliedRuleId,omitempty"`
	AppliedPattern           string   `json:"appliedPattern,omitempty"`
	ForwardedURL             string   `json:"forwardedUrl,omitempty"`
	AppliedHeaders           []string `json:"appliedHeaders"`
	CacheKey                 string   `json:"cacheKey,omitempty"`
	CacheStored              bool     `json:"cacheStored"`
	CacheError               string   `json:"cacheError,omitempty"`
	RequestBodyFormat        string   `json:"requestBodyFormat,omitempty"`
	RequestBodyError         string   `json:"requestBodyError,omitempty"`
	RequestBodyRecorded      bool     `json:"requestBodyRecorded"`
	ResponseBodyFormat       string   `json:"responseBodyFormat,omitempty"`
	ResponseBodyError        string   `json:"responseBodyError,omitempty"`
	ResponseBodyRecorded     bool     `json:"responseBodyRecorded"`
	UpgradeC2SBytes          int64    `json:"upgradeC2sBytes"`
	// UpgradeInspected is a WebSocket connection whose messages were read
	// for credentials, and UpgradeC2SSentBytes what of the sandbox's bytes
	// reached the origin there (ADR 26-11-06-442 §4).
	UpgradeInspected    bool   `json:"upgradeInspected,omitempty"`
	UpgradeC2SSentBytes int64  `json:"upgradeC2sSentBytes,omitempty"`
	UpgradeS2CBytes     int64  `json:"upgradeS2cBytes"`
	StreamSessionID     string `json:"streamSessionId,omitempty"`
	StreamFormat        string `json:"streamFormat,omitempty"`
	StreamRecorded      bool   `json:"streamRecorded"`
	StreamDroppedChunks int64  `json:"streamDroppedChunks"`
	StreamDroppedBytes  int64  `json:"streamDroppedBytes"`
	// Responses are the model responses a WebSocket connection carried, in
	// the order they came.
	Responses []HTTPAuditWebSocketResponse `json:"responses,omitempty"`
}

// PoolProfile is a profile one of a pool's processes served, as its agent
// relayed it. The caller closes Body, which holds the transport it is read
// over.
type PoolProfile struct {
	Body        io.ReadCloser
	ContentType string
}

// HostStopped is how a pool repair says it stopped the host the pool's boxes
// run in, which loses every process in them: for a pool VM, that it stopped
// the VM to replace it (ADR 26-12-02-200 §1). The provider calls it once,
// as soon as the host is stopped and before it starts a new one, so the
// repair is recorded before the new host's agent can report a box; whatever
// the repair then does, the boxes were stopped. cause is the provider's one
// line on why. Every box the repair stopped is sent it
// (model.SandboxPoolRestart), and a box may read every other box of its
// project, so it is fixed words of the provider's own, never an error's
// text: that is pool error text a box is not sent.
type HostStopped func(ctx context.Context, cause string)

// PoolRuntime is the provider surface for a pool's own runtime host: the pool
// is its own runtime host, so these converge and operate one container/VM/pod.
// The caller owns pool lifecycle persistence and job semantics. RepairPool is
// only for preserving in-place repair of pools with assigned sandboxes;
// delete reconciliation must use RemovePool and must not fall back to repair.
// begin records startup before a runtime is replaced or created; providers
// must call it before preloading images or launching a new agent.
type PoolRuntime interface {
	ReconcilePool(ctx context.Context, manager PoolManager, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool, begin func(context.Context) error) error
	// RepairPool calls hostStopped when it stops the host the pool's boxes
	// run in (HostStopped).
	RepairPool(ctx context.Context, manager PoolManager, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool, reason string, begin func(context.Context) error, hostStopped HostStopped) error
	RemovePool(ctx context.Context, manager PoolManager, project *model.Project, provider *model.SandboxProviderInstance, pool *model.Pool) error
	// ClearCache stops every running sandbox on the pool and empties the pool's
	// caches, returning the sandboxes it stopped. The pool agent does the work
	// and this answers once it is done; nothing is started again afterwards.
	// An agent too old to have the operation is ErrPoolAgentUnsupported.
	ClearCache(ctx context.Context, pool *model.Pool) ([]string, error)
	// ListHTTPAudit reads the HTTP exchanges the pool's proxy audited, newest
	// first, through the pool agent (ADR 0130 §4). A query naming a sandbox is
	// narrowed to it by the pool agent's token, not only by the filter. An agent
	// too old to have the operation is ErrPoolAgentUnsupported.
	ListHTTPAudit(ctx context.Context, pool *model.Pool, query HTTPAuditQuery) ([]HTTPAuditExchange, error)
	// GetHTTPAudit reads one audited exchange in full — every field the pool's
	// proxy recorded — narrowed to sandboxID when it is set. A record outside
	// that scope is ErrNotFound.
	GetHTTPAudit(ctx context.Context, pool *model.Pool, sandboxID string, id auditid.ExchangeID) (*HTTPAuditExchangeDetail, error)
	// OpenHTTPAuditArtifact streams one artifact recorded beside audit row id on
	// the pool — "request-body", "response-body" or "stream" — narrowed to
	// sandboxID when it is set. A row outside that scope, or with no such
	// artifact, is ErrNotFound.
	OpenHTTPAuditArtifact(ctx context.Context, pool *model.Pool, sandboxID string, id auditid.ExchangeID, artifact string) (*HTTPAuditArtifact, error)
	// OpenPprof fetches one profile from one of the pool's processes through
	// its agent's relay (ADR 26-11-24-418 §3): process is agent, proxy or
	// mediator, profile a name the standard pprof set serves, and seconds what
	// a CPU profile or trace samples, zero leaving the process's default. Like
	// the audit reads it never reconciles the pool. An agent too old to relay
	// is ErrPoolAgentUnsupported; the agent's own refusals keep their status.
	OpenPprof(ctx context.Context, pool *model.Pool, process, profile string, seconds int) (*PoolProfile, error)
	// ListDNSAudit reads the DNS queries the pool answered for its sandboxes,
	// newest first, through the pool agent, narrowed as ListHTTPAudit is. An
	// agent too old to have the operation is ErrPoolAgentUnsupported.
	ListDNSAudit(ctx context.Context, pool *model.Pool, filter DNSAuditFilter) ([]DNSAuditQuery, error)
	// ListSOCKSAudit reads the SOCKS and SSH events the pool's proxy audited,
	// newest first, through the pool agent, narrowed as ListHTTPAudit is. An
	// agent too old to have the operation is ErrPoolAgentUnsupported.
	ListSOCKSAudit(ctx context.Context, pool *model.Pool, filter SOCKSAuditFilter) ([]SOCKSAuditEvent, error)
	// OpenConsole runs one command, or a terminal (ConsoleOptions.Terminal),
	// in the pool host's administrative console:
	// as root in the host's own namespaces, for operators debugging the backend
	// itself. It deliberately does not go through the pool agent, because the
	// agent is one of the things a broken host stops running.
	OpenConsole(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts ConsoleOptions) (Stream, error)
	// OpenLogs reads what the backend itself recorded about the pool's host: a
	// VM's serial console, the Docker daemon's journal. Like OpenConsole it
	// goes through the driver rather than the pool agent, for the same reason —
	// the host whose log is worth reading is usually the host whose agent never
	// came up — and it is the one of the two that answers on a host with no
	// shell to attach to at all.
	OpenLogs(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts PoolLogOptions) (*PoolLogStream, error)
	// OpenSnapshotBuildLogs streams the feature logs of the pool's snapshot
	// build keyed key, through the pool agent, which reads them through the
	// build's box on every runtime, or serves what a failed build kept (ADR
	// 26-11-23-004 §§4, 6). The server keeps nothing of a build. A key that
	// names no build is ErrNotFound; an agent too old for the route is
	// ErrPoolAgentUnsupported.
	OpenSnapshotBuildLogs(ctx context.Context, pool *model.Pool, key string, opts SnapshotBuildLogOptions) (io.ReadCloser, error)
	// DialSnapshotBuildExec opens a command, or a shell, in the box of the
	// pool's snapshot build keyed key, through the pool agent: the returned
	// connection carries execstream frames, as a console's does. A build an
	// admin ran a command in is never committed (ADR 26-11-23-004 §5).
	DialSnapshotBuildExec(ctx context.Context, pool *model.Pool, key string, opts ConsoleOptions) (net.Conn, error)
	// PoolSnapshots lists what the pool holds, builds and failed to build of
	// its snapshots, and PoolProcesses its running sandboxes' busiest
	// processes, each as the pool agent answers now (ADR 27-01-01-163). An
	// agent too old for the route is ErrPoolAgentUnsupported.
	PoolSnapshots(ctx context.Context, pool *model.Pool) (*poolapimodel.PoolSnapshots, error)
	PoolProcesses(ctx context.Context, pool *model.Pool) (*poolapimodel.PoolProcesses, error)
	// BuildGuestImage rebuilds the guest image this backend boots, on the pool
	// host that is already running it, and writes the artifacts where the
	// backend looks for a local build (ADR 0062 §7).
	//
	// It closes the bootstrap loop: a Mac has no Docker daemon to build a guest
	// on, and the only one it can reach is the one inside a pool VM — which is
	// booted from the guest image being replaced. So the running guest builds
	// its own successor, and the pool is recreated to adopt it.
	//
	// A backend that boots no guest image returns ErrGuestImageBuildUnsupported.
	BuildGuestImage(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts GuestImageBuildOptions) (*GuestImageBuild, error)
	// ResolveDriverKey answers the pool's proxy, for the pool's own engine,
	// with what it puts in place of the sentinel the pool's host holds for
	// its provider's key, where the provider's driver sends the key to host
	// (ADR 26-11-11-080 §9). A pool whose host holds no such sentinel, not
	// that one, or whose driver never sends its key to host, is
	// ErrDriverKeyRefused.
	ResolveDriverKey(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, sentinel, host string) (string, error)
}

// GuestImageBuildOptions configures one rebuild of a backend's guest image.
type GuestImageBuildOptions struct {
	// SourceDir is the checkout the guest image is built from, on the machine
	// running the control plane. It is the build context and the directory the
	// backend's Dockerfile path is resolved against.
	//
	// The caller names it because the server has no other way to know where a
	// developer's checkout is, and it is read with the control plane's own
	// privileges. That is the same trust an administrative pool console already
	// carries — a root shell on the pool host — and this operation is gated the
	// same way.
	SourceDir string
	// RestartHost stops the pool's host once the artifacts are published, so the
	// pool's own reconcile brings it back on the guest that was just built.
	//
	// It is not the default and it is not free: a VM boots the artifacts it was
	// started with, so nothing adopts a new guest until the machine is replaced,
	// and replacing it stops every sandbox running on that pool. The caller
	// decides which of those two costs they are paying.
	RestartHost bool
}

// GuestImageBuild is one running guest image build: its output as it happens,
// and where the artifacts land.
//
// It streams because the build is minutes of work on a machine the caller
// cannot see, and because the caller asking for it is a developer watching it.
// The build runs while the stream is read and stops when it is closed.
//
// A failure is reported in the stream rather than by the call: the response has
// begun by the time anything can go wrong. The transport carries the outcome
// out of band — see the guest build error trailer the HTTP route sets — so a
// client learns of a failure without parsing the build's own output.
type GuestImageBuild struct {
	// Destination is the directory the artifacts are written to on success.
	Destination string
	io.ReadCloser
}

// PoolLogOptions configures one read of a pool host's backend log.
type PoolLogOptions struct {
	// Tail bounds the read to the last N lines. Zero takes whatever the
	// backend gives by default, which for a whole VM console is the whole log.
	Tail int
	// Follow keeps the stream open, appending as the host writes, until the
	// caller closes it or its context ends.
	Follow bool
}

// PoolLogStream is one open read of a pool host's backend log.
//
// Source names what was opened — "guest serial console", "docker daemon
// journal (systemd)" — because there is no uniform pool host log: each backend
// keeps a different record in a different place, and an operator reading the
// bytes has to know which record they got. It is descriptive text for a human,
// not an identifier to switch on.
type PoolLogStream struct {
	Source string
	io.ReadCloser
}

// SnapshotBuildLogOptions is what of a snapshot build's feature logs is
// read: one feature's or every feature's (Feature empty), the last Tail
// lines of each (zero is the pool agent's default), and whether to follow
// them until the build ends.
type SnapshotBuildLogOptions struct {
	Feature string
	Tail    int
	Follow  bool
}

// ConsoleOptions configures a pool host console: one command over pipes,
// with stdout and stderr apart (ADR 26-12-04-307), or, with Terminal, a
// program on a terminal.
type ConsoleOptions struct {
	// Command is the command to run. Without Terminal it is required.
	Command []string
	// Terminal runs Command, or a login shell when it is empty, on a pty the
	// agent's console helper makes on the pool's host
	// (agentlayer.ConsolePTYCommand, ADR 26-12-11-469). The stream's stdin and
	// stdout are then the helper's execstream frames, relayed unread, and its
	// stderr is the helper's own account of why it could not start. A host
	// without the agent refuses it, and still runs a command without it.
	Terminal bool
	// Rows and Cols are the terminal's first size, so its first prompt is
	// drawn at the client's; zero leaves the pty's default.
	Rows, Cols int
}

// AttachOptions configures an interactive PTY.
type AttachOptions struct {
	Cmd     []string
	Rows    int
	Cols    int
	WorkDir string
	Env     map[string]string
	User    string
}

// PTY is an interactive terminal session.
type PTY interface {
	io.ReadWriteCloser
	Resize(ctx context.Context, rows, cols int) error
	Wait(ctx context.Context) (int, error)
}

// ExecStreamOptions configures streaming command execution.
type ExecStreamOptions struct {
	WorkDir string
	Env     map[string]string
	User    string
	TTY     bool
}

// Stream is a bidirectional command stream: stdin in, stdout read from the
// stream itself and stderr from Stderr.
type Stream interface {
	io.ReadWriteCloser
	Stderr() io.Reader
	// Signal delivers a signal named as execstream's Signal frame names it
	// (INT, TERM, KILL, HUP, QUIT, CONT, TSTP), to the command and what it
	// started, and refuses any other name. With no terminal, a client's
	// Ctrl-C arrives only this way. A backend that cannot deliver a signal
	// ends the command on INT, TERM, HUP and QUIT, and refuses the rest.
	Signal(ctx context.Context, name string) error
	CloseWrite() error
	Wait(ctx context.Context) (int, error)
}

// PowerDownReason is why a sandbox is being powered down on its own request.
type PowerDownReason string

const (
	// PowerDownIdle is a sandbox that reported itself idle for its timeout:
	// always stopped, because nothing in it is worth keeping in memory.
	PowerDownIdle PowerDownReason = model.SandboxPowerDownIdle
	// PowerDownSleep is a sandbox an agent asked to sleep: frozen where the
	// runtime can, stopped otherwise (ADR 26-10-16-420 §2).
	PowerDownSleep PowerDownReason = model.SandboxPowerDownSleep
	// PowerDownExit is a sandbox whose primary terminal's shell exited: the
	// person has left it, so it is always stopped (ADR 26-11-16-372 §2).
	PowerDownExit PowerDownReason = model.SandboxPowerDownExit
	// PowerDownBlocked is a sandbox idle for its timeout while waiting on a
	// person: frozen where the runtime can, as for sleep, stopped otherwise,
	// and woken when the person answers (ADR 26-12-02-054 §§3–4).
	PowerDownBlocked PowerDownReason = model.SandboxPowerDownBlocked
)

// Wake is when a sandbox asked to be started again, and the file that asked;
// zero when it asked for nothing. Unconfirmed is a power-down its pool carried
// out without the sandbox's confirmation, its agent unreachable, which carries
// no wake (ADR 26-12-09-943).
type Wake struct {
	At          time.Time
	Name        string
	Unconfirmed bool
}
