// Package services defines server service contracts using generated OpenAPI types.
package services

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

type ApproveSecretRequestBody = apimodel.ApproveSecretRequestBody
type CreateHarnessConfigBody = apimodel.CreateHarnessConfigBody
type CreateSecretBody = apimodel.CreateSecretBody
type CreateSandboxCredentialRequestBody = apimodel.CreateSandboxCredentialRequestBody
type SandboxCredentialPolicy = apimodel.SandboxCredentialPolicy
type SandboxCredentialRequestDelegate = apimodel.SandboxCredentialRequestDelegate
type CreateAdoptionRequestBody = apimodel.CreateAdoptionRequestBody
type CreateAPIAccessRequestBody = apimodel.CreateAPIAccessRequestBody
type CreateSandboxTrustRequestBody = apimodel.CreateSandboxTrustRequestBody
type ApproveTrustRequestBody = apimodel.ApproveTrustRequestBody
type CreateSandboxSecretBindingBody = apimodel.CreateSandboxSecretBindingBody

type CreateSecretBindingBody = apimodel.CreateSecretBindingBody
type UpdateSecretBindingBody = apimodel.UpdateSecretBindingBody
type SandboxBindingInput = apimodel.SandboxBindingInput
type CreateSSHKeyBody = apimodel.CreateSSHKeyBody
type CreateProjectSkillsSourceBody = apimodel.CreateProjectSkillsSourceBody
type CreatePeerBody = apimodel.CreatePeerBody
type UpdateHarnessConfigBody = apimodel.UpdateHarnessConfigBody
type HarnessSignInBody = apimodel.HarnessSignInBody
type HarnessSignInTokens = apimodel.HarnessSignInTokens
type UpdateSecretBody = apimodel.UpdateSecretBody
type RefreshSecretBody = apimodel.RefreshSecretBody
type CreateSandboxBody = apimodel.CreateSandboxBody
type PullSandboxSourceBody = apimodel.PullSandboxSourceBody

type CompleteSandboxSourcePushBody = apimodel.CompleteSandboxSourcePushBody
type UpdateSandboxMetaBody = apimodel.UpdateSandboxMetaBody
type SandboxSecretInput = apimodel.SandboxSecretInput
type UpdateSandboxBody = apimodel.UpdateSandboxBody
type StartSandboxBody = apimodel.StartSandboxBody
type StopSandboxBody = apimodel.StopSandboxBody
type RestartSandboxBody = apimodel.RestartSandboxBody
type SuspendSandboxBody = apimodel.SuspendSandboxBody
type UpgradeSandboxBody = apimodel.UpgradeSandboxBody
type SandboxProviderCatalogItem = apimodel.SandboxProviderCatalogItem
type ProviderConfigField = apimodel.ProviderConfigField
type ProviderStatus = apimodel.ProviderStatus
type CreateSandboxProviderInstanceBody = apimodel.CreateSandboxProviderInstanceBody
type UpdateSandboxProviderInstanceBody = apimodel.UpdateSandboxProviderInstanceBody
type ProviderCheck = apimodel.ProviderCheck
type ProviderCheckOutcome = serverapi.ProviderCheckOutcome
type CreateProjectBody = apimodel.CreateProjectBody
type UpdateProjectBody = apimodel.UpdateProjectBody
type CreatePoolBody = apimodel.CreatePoolBody
type UpdatePoolBody = apimodel.UpdatePoolBody
type UpdatePoolStatusBody = apimodel.UpdatePoolStatusBody
type ReportPoolSandboxStatesBody = apimodel.ReportPoolSandboxStatesBody
type PoolSandboxPowerOperation = apimodel.PoolSandboxPowerOperation
type MintSandboxAgentStatusTokensBody = apimodel.MintSandboxAgentStatusTokensBody
type MintSandboxAgentStatusTokensResponseBody = apimodel.MintSandboxAgentStatusTokensResponseBody
type SandboxAgentStatusToken = apimodel.SandboxAgentStatusToken
type ReportPoolResourcesBody = apimodel.ReportPoolResourcesBody
type ReportSandboxAgentStatusBody = apimodel.ReportSandboxAgentStatusBody
type ReportSandboxInventoriesBody = apimodel.ReportSandboxInventoriesBody
type ReportSandboxInventoriesResponseBody = apimodel.ReportSandboxInventoriesResponseBody
type OptBool = serverapi.OptBool
type OptString = serverapi.OptString
type OptURI = serverapi.OptURI
type OptInt64 = serverapi.OptInt64
type OptCreatePoolBodySandboxOs = serverapi.OptCreatePoolBodySandboxOs
type OptSandboxUser = serverapi.OptSandboxUser
type OptSandboxGitIdentity = serverapi.OptSandboxGitIdentity
type OptSandboxCreateConfigSkills = serverapi.OptSandboxCreateConfigSkills
type OptNilProviderConfigFieldArray = serverapi.OptNilProviderConfigFieldArray
type OptSandboxCreateConfigSourceCodeReferences = serverapi.OptSandboxCreateConfigSourceCodeReferences
type HTTPClientLease = transport.HTTPClientLease

// ProjectService manages projects and the user's default project.
type ProjectService interface {
	ListProjects(ctx context.Context) ([]model.Project, error)
	CreateProject(ctx context.Context, input CreateProjectBody) (*model.Project, error)
	GetProject(ctx context.Context, projectID string) (*model.Project, error)
	UpdateProject(ctx context.Context, projectID string, input UpdateProjectBody) (*model.Project, error)
	DeleteProject(ctx context.Context, projectID string) error
	// SetDefaultProject moves the calling user's default-project flag, which is
	// what the "default" project alias resolves. It has no unset: a user always
	// has exactly one default project.
	SetDefaultProject(ctx context.Context, projectID string) (*model.Project, error)
	ListProjectMembers(ctx context.Context, projectID string) ([]model.ProjectMember, error)
	// SetProjectMember gives userID a role in the project, or changes it. A
	// project keeps at least one project_admin.
	SetProjectMember(ctx context.Context, projectID, userID, role string) (*model.ProjectMember, error)
	RemoveProjectMember(ctx context.Context, projectID, userID string) error
}

// HarnessSignInStatesQuery is which harness configs' sign-in states are asked
// for, and for what launch.
type HarnessSignInStatesQuery struct {
	// Harness selects one config, by slug, name or ID; empty is every one.
	Harness string
	// Variables are the names, never the values, of the variables the launch
	// itself sets, which count as delivered.
	Variables []string
}

// HarnessConfigService manages project-scoped harness configurations.
type HarnessConfigService interface {
	ListHarnessConfigs(ctx context.Context, projectID string) ([]model.HarnessConfig, error)
	CreateHarnessConfig(ctx context.Context, projectID string, input CreateHarnessConfigBody) (*model.HarnessConfig, error)
	GetHarnessConfig(ctx context.Context, projectID, configID string) (*model.HarnessConfig, error)
	UpdateHarnessConfig(ctx context.Context, projectID, configID string, input UpdateHarnessConfigBody) (*model.HarnessConfig, error)
	SetDefaultHarnessConfig(ctx context.Context, projectID, configID string) (*model.Project, error)
	UnsetDefaultHarnessConfig(ctx context.Context, projectID, configID string) (*model.Project, error)
	DeleteHarnessConfig(ctx context.Context, projectID, configID string) error

	// ResetHarnessConfig returns the config to its bundle's defaults: it
	// removes the files and secrets saved harness changes created
	// (ADR 26-11-02-152 §3).
	ResetHarnessConfig(ctx context.Context, projectID, configID string, includeOverrides bool) (*model.HarnessConfig, error)
	// ListHarnessSignInStates answers whether each of the project's harness
	// configs, or the one query names, has the login its harness needs, and
	// whether the caller may sign one in (ADR 26-12-22-640 §3).
	ListHarnessSignInStates(ctx context.Context, projectID string, query HarnessSignInStatesQuery) (states []HarnessSignIn, maySignIn bool, err error)
	// SignInHarnessConfig stores a login a person made from a client for
	// one of the config's providers, bound to the config at its variable
	// (ADR 26-12-15-359 §2).
	SignInHarnessConfig(ctx context.Context, projectID, configID string, input HarnessSignInBody) (*model.HarnessConfig, error)
	// SignOutHarnessConfig removes the config's sign-in for a provider.
	SignOutHarnessConfig(ctx context.Context, projectID, configID, provider string) (*model.HarnessConfig, error)
	// RefreshHarnessConfigImage re-inspects the config's image and re-snapshots
	// its label metadata and digest.
	RefreshHarnessConfigImage(ctx context.Context, projectID, configID string) (*model.HarnessConfig, error)
	// EnsureHarnessAvailable fails when a project has no harness config at all,
	// after one more seeding pass, naming what was wrong with each built-in
	// bundle on that pass. Not a route: it is the invariant server startup
	// checks before it hands over, since a project with no harness has no
	// sandbox it can create (ADR 0048).
	EnsureHarnessAvailable(ctx context.Context, projectID string) error
}

// SandboxUse says what a request into a sandbox is for, which is what decides
// whether it starts a stopped sandbox, whether it waits for one that is not
// usable yet, and whether it may repair a failed one (ADR 26-10-12-711 §1).
// Every route into a sandbox names its use when it acquires its client, so the
// table of which route does what is the callers of AcquireSandboxHTTPClient
// and nothing else: the pool agent is told the answer on each request.
type SandboxUse struct {
	Kind sandbox.Use
	// Trigger names what the request does in the sandbox, in this server's
	// words: "exec attach", "ssh", "http". A listing shows it when an action
	// leads to an automatic repair, and the sandbox records it as the reason
	// beside who acted on an exec (ADR 26-12-21-903 §2). A use that only reads
	// does neither and leaves it empty.
	Trigger string
	// Attach marks a bidirectional terminal attach, always a write for child
	// authorization, including when opened with GET (ADR 26-11-04-684).
	Attach bool
}

// SandboxAction is a request that changes something in the sandbox or acts in
// it. It starts a stopped sandbox, waits for one still being provisioned, and
// repairs, once, a failed one with no container.
func SandboxAction(trigger string) SandboxUse {
	return SandboxUse{Kind: sandbox.UseAction, Trigger: trigger}
}

var (
	// SandboxRead reads what only a running sandbox can answer: logs, events,
	// resource samples, files. It starts a stopped sandbox, answers at once, and
	// repairs nothing.
	SandboxRead = SandboxUse{Kind: sandbox.UseRead}
	// SandboxInspect never starts a sandbox; the pool agent waits out a boot
	// under way and refuses one that is not running. It reads what the
	// sandbox's last inventory also answers — its execs, services and tools —
	// and runs its failed provisioning again (ADR 26-11-11-560 §5).
	SandboxInspect = SandboxUse{Kind: sandbox.UseInspect}
	// SandboxObserve reads what a running sandbox is doing and never starts
	// one: the pool agent refuses it for a sandbox that is not running.
	SandboxObserve = SandboxUse{Kind: sandbox.UseObserve}
)

// SandboxArchive is what archiving a sandbox answers: the archive retention its
// project applies, and when the sandbox is purged by it unless it is unarchived
// first (ADR 0022 §4). PurgeAt is zero when the sandbox was already being
// purged, which an archive does not take back.
type SandboxArchive struct {
	Retention time.Duration
	PurgeAt   time.Time
}

// SandboxService manages sandboxes within a project.
type SandboxService interface {
	CreateAdoptionRequest(context.Context, string, CreateAdoptionRequestBody) (*model.AdoptionRequest, error)
	ListAdoptionRequests(context.Context, string, string) ([]model.AdoptionRequest, error)
	GetAdoptionRequest(context.Context, string, string) (*model.AdoptionRequest, error)
	ApproveAdoptionRequest(ctx context.Context, projectID, requestID string) (*model.AdoptionRequest, error)
	DenyAdoptionRequest(ctx context.Context, projectID, requestID, message string) (*model.AdoptionRequest, error)
	CreateAPIAccessRequest(context.Context, string, CreateAPIAccessRequestBody) (*model.APIAccessRequest, error)
	ListAPIAccessRequests(context.Context, string, string) ([]model.APIAccessRequest, error)
	GetAPIAccessRequest(context.Context, string, string) (*model.APIAccessRequest, error)
	ApproveAPIAccessRequest(ctx context.Context, projectID, requestID string) (*model.APIAccessRequest, error)
	DenyAPIAccessRequest(ctx context.Context, projectID, requestID, message string) (*model.APIAccessRequest, error)
	ReleaseSandbox(context.Context, string, string) error

	// UpgradeBasis is what the API mappers report a sandbox's available
	// upgrade against, so they give the answer an upgrade applies.
	UpgradeBasis(ctx context.Context, projectID string) (SandboxUpgradeBasis, error)
	// SandboxModelUsage is the stored model usage of the sandboxes named, by
	// sandbox ID, for the API mappers. One with no usage has no entry. The
	// caller has already read the sandboxes, so it checks no access.
	SandboxModelUsage(ctx context.Context, sandboxIDs ...string) (map[string]model.RawJSON, error)
	// SandboxReports is what was last reported about one sandbox, for the API
	// mappers. Like SandboxModelUsage it checks no access.
	SandboxReports(ctx context.Context, sandboxID string) (model.SandboxReports, error)
	// ListSandboxReports is SandboxReports for the sandboxes of a listing, by
	// sandbox ID.
	ListSandboxReports(ctx context.Context, sandboxIDs ...string) (map[string]model.SandboxReports, error)
	// ListSandboxes filters on the sandboxes' recorded tags as well as where
	// they came from; no selectors lists them whatever their tags.
	ListSandboxes(ctx context.Context, projectID, sourceRoot string, originKeys []string, tags []sandboxmeta.Selector, parent string) ([]model.Sandbox, error)
	CreateSandbox(ctx context.Context, projectID string, input CreateSandboxBody) (*model.Sandbox, error)
	GetSandbox(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error)
	GetSandboxSourceReset(context.Context, string, string, string) (model.SandboxSourceReset, error)
	PostSandboxSourceReset(context.Context, string, string, string, int64, string) (model.SandboxSourceReset, error)
	GetSandboxSkills(context.Context, string, string) (model.SandboxManagedSkills, error)
	MutateSandboxSkills(context.Context, string, string, sandboxconfig.SkillMutation) (model.SandboxManagedSkills, error)
	UpdateSandbox(ctx context.Context, projectID, sandboxID string, input UpdateSandboxBody) (*model.Sandbox, error)
	// DeleteSandbox archives; UnarchiveSandbox restores; PurgeSandbox destroys
	// the data and confirms it before returning (ADR 0022 §§2-3).
	DeleteSandbox(ctx context.Context, projectID, sandboxID string) (SandboxArchive, error)
	UnarchiveSandbox(ctx context.Context, projectID, sandboxID string) error
	PurgeSandbox(ctx context.Context, projectID, sandboxID string) error
	// ProtectSandbox keeps the sandbox from archive and purge, whoever asks,
	// and UnprotectSandbox, a person's alone, clears it (ADR 26-12-21-993).
	ProtectSandbox(ctx context.Context, projectID, sandboxID string) error
	UnprotectSandbox(ctx context.Context, projectID, sandboxID string) error
	StartSandbox(ctx context.Context, projectID, sandboxID string, input StartSandboxBody) (*model.Sandbox, error)
	StopSandbox(ctx context.Context, projectID, sandboxID string, input StopSandboxBody) (*model.Sandbox, error)
	RestartSandbox(ctx context.Context, projectID, sandboxID string, input RestartSandboxBody) (*model.Sandbox, error)
	// SuspendSandbox freezes a running sandbox whole; a start or a use thaws
	// it. It never stops one instead (ADR 26-10-16-420 §3).
	SuspendSandbox(ctx context.Context, projectID, sandboxID string, input SuspendSandboxBody) (*model.Sandbox, error)
	// RepairSandbox rebuilds the sandbox in place — teardown, recreate against
	// the durable tree, then a start instruction — as one intent (ADR 0035).
	// The rebuild lands on the harness config's current image: the same intent
	// carries the re-pin an upgrade would (ADR 0062).
	RepairSandbox(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error)
	// UpgradeSandbox re-pins the sandbox to its harness config's current image.
	// The pool agent recreates the container from it and keeps the power state
	// it had (ADR 0021).
	UpgradeSandbox(ctx context.Context, projectID, sandboxID string, input UpgradeSandboxBody) (*model.Sandbox, error)
	// PullSandboxSource answers the sandbox when it delivered a source still
	// owed, and the refresh when it refreshed a delivered one.
	PullSandboxSource(ctx context.Context, projectID, sandboxID, slug string, input PullSandboxSourceBody) (*model.Sandbox, *sourcecache.Refresh, error)
	CompleteSandboxSourcePush(ctx context.Context, projectID, sandboxID string, input CompleteSandboxSourcePushBody) (*model.Sandbox, error)
	// UpdateSandboxMeta carries a change to the name, description or tags into the
	// sandbox, which holds them, and records what it holds afterwards
	// (ADR 0136).
	UpdateSandboxMeta(ctx context.Context, projectID, sandboxID string, input UpdateSandboxMetaBody) (*model.Sandbox, error)
	ReconcileSandbox(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error)
	// AcquireSandboxHTTPClient leases a client onto the sandbox for the
	// caller's scopes, and is the one way into a sandbox. What it does first
	// depends on use: an action waits for a sandbox that is not usable yet,
	// has its pool start it, and repairs it once if it failed and has no
	// container; a read or an observe answers at once.
	AcquireSandboxHTTPClient(ctx context.Context, projectID, sandboxID string, scopes []string, use SandboxUse) (*HTTPClientLease, *model.Sandbox, error)
	// AcquireRunningSandboxHTTPClient is the acquire for a read the sandbox's
	// inventory can answer (ADR 26-10-11-657 §4), whose use is an inspect or
	// an observe. The pool agent refuses such a read of a sandbox that is not
	// running, and the caller answers that from ReadSandboxInventory; this
	// refuses with sandbox.ErrNotRunning only a sandbox recorded as stopped
	// whose pool cannot be asked.
	AcquireRunningSandboxHTTPClient(ctx context.Context, projectID, sandboxID string, scopes []string, use SandboxUse) (*HTTPClientLease, *model.Sandbox, error)
	// ReadSandboxInventory answers read from the inventory the sandbox last
	// posted, as the JSON its own route would have answered plus observedAt.
	// A sandbox that has posted none, or none of that part, is a 409.
	ReadSandboxInventory(ctx context.Context, projectID, sandboxID string, scopes []string, read InventoryRead) ([]byte, error)
	AssignSandboxHarnessSecrets(ctx context.Context, projectID, sandboxID, harnessConfigID string) (map[string]string, error)
	// ExportSandbox streams the discobox as a `.dbox` archive: its spec, then
	// its durable tree (ADR 0123 §1). It refuses a running discobox, because a
	// tar of a live tree is not a consistent one. The stream is the caller's to
	// close.
	ExportSandbox(ctx context.Context, projectID, sandboxID string) (io.ReadCloser, error)
	// ImportSandbox creates a discobox from such an archive, restoring the tree
	// onto its pool before the row that wakes the reconciler exists
	// (ADR 0123 §3).
	ImportSandbox(ctx context.Context, projectID string, archive io.Reader, opts SandboxImportOptions) (*SandboxImportResult, error)
	// OpenSandboxEvents starts a stream of the project's sandbox events
	// after lastEventID, or with the project's current state when it is nil
	// (ADR 26-10-29-316 §4).
	OpenSandboxEvents(ctx context.Context, projectID string, lastEventID *int64) (SandboxEventStream, error)
}

// SandboxEventStream is one client's position in a project's sandbox events.
// It holds no connection: Next returns what the client has not had yet, which
// may be nothing, and the caller decides how often to ask.
//
// Cursor is where the stream stands, which can be past the last event it sent:
// after a replay, whose events are old, and while the project is quiet and
// other projects' events move the head. The caller sends it on as an event ID,
// so that a client that reconnects resumes from there rather than from an ID
// retention may since have passed.
type SandboxEventStream interface {
	Next(ctx context.Context) ([]SandboxStreamEvent, error)
	Cursor() int64
}

// SandboxEventReset is the control event a stream sends when it cannot go on
// from the client's cursor (ADR 26-10-29-316 §4): the client drops what it
// holds, and the events that follow are the truth.
const SandboxEventReset = "reset"

// SandboxStreamEvent is one event a stream sends: its ID, its type and its
// data, the JSON of a model.SandboxEventData. ID is nil on a reset, which
// leaves the client's cursor where it was, so a client that loses the
// connection before the state after it has arrived is reset again. An event
// with an ID and no Type only moves the cursor: a replay ends with one, where
// the stream stands, so a client knows the current state has all arrived
// (ADR 26-11-01-560 §3).
type SandboxStreamEvent struct {
	ID   *int64
	Type string
	Data json.RawMessage
}

// SandboxImportOptions are the caller's overrides for one import. Everything
// else comes from the archive.
type SandboxImportOptions struct {
	// Name renames the imported discobox. Empty keeps the exported name, which
	// is refused when the project already has one.
	Name string
	// PoolID places it. Empty takes the project's default pool, as a create
	// does.
	PoolID string
	// Harness overrides the harness the archive names, for a destination
	// that calls the same harness something else: its slug, name or ID.
	Harness string
}

// SandboxImportResult is one completed import: the discobox, and what could not
// be carried over with it.
type SandboxImportResult struct {
	Sandbox *model.Sandbox
	// Warnings are things the caller should know about a discobox that was
	// created nonetheless -- a secret binding with no secret of that name here,
	// above all. Refusing the whole import over a credential the user can add
	// afterwards would throw away a transferred workspace to save them one
	// command.
	Warnings []string
	// Bound are the bindings the import made on the discobox from the
	// archive, each "VAR: secret" — the credentials of this project it now
	// holds because the archive named them, said so the person importing sees
	// what they let in.
	Bound []string
}

// HTTPAuditFilter narrows ListHTTPAudit. A zero field matches everything.
type HTTPAuditFilter struct {
	// SandboxID is matched against the recorded client ID and never requires
	// the sandbox to exist: its exchanges outlive it on its pool.
	SandboxID string
	PoolID    string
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
	// Ascending reads oldest first from Since, which is how a follower reads
	// forward without missing a row between polls.
	Ascending bool
	// After is a per-pool cursor, keyed by pool ID: that pool is read in write
	// order after the record given, instead of by Since. A pool with no entry
	// is read by Since, which is how a pool whose records the caller has not
	// seen yet joins a follow already running.
	After map[string]auditid.ExchangeID
	Limit int
}

// HTTPAuditResult is a merged read of every pool that was asked.
type HTTPAuditResult struct {
	Exchanges []PoolHTTPAuditExchange `json:"exchanges"`
	// UnavailablePools are the pools asked that did not answer. A non-empty
	// list means exchanges may be missing, and the caller must be told.
	UnavailablePools []UnavailableAuditPool `json:"unavailablePools"`
}

// PoolHTTPAuditExchange is an audited exchange and the pool that recorded it.
// Row IDs are only unique within a pool.
type PoolHTTPAuditExchange struct {
	PoolID string `json:"poolId"`
	sandbox.HTTPAuditExchange
}

// PoolHTTPAuditExchangeDetail is one audited exchange in full and the pool that
// recorded it. As with PoolHTTPAuditExchange the pool is carried beside the
// record rather than in it: an audit row does not know which pool holds it, and
// its ID means nothing without one.
type PoolHTTPAuditExchangeDetail struct {
	PoolID string `json:"poolId"`
	sandbox.HTTPAuditExchangeDetail
}

// DNSAuditFilter narrows ListDNSAudit. Its fields mean what HTTPAuditFilter's
// do; Name is the name asked, matched exactly.
type DNSAuditFilter struct {
	// ID reads the one query with this ID, from each pool asked; IDs are only
	// unique within a pool, so a caller wanting one record names the pool too.
	ID        auditid.DNSQueryID
	SandboxID string
	PoolID    string
	Name      string
	Since     time.Time
	Until     time.Time
	Ascending bool
	After     map[string]auditid.DNSQueryID
	Limit     int
}

// DNSAuditResult is a merged read of every pool that was asked.
type DNSAuditResult struct {
	Queries []PoolDNSAuditQuery `json:"queries"`
	// UnavailablePools are the pools asked that did not answer. A non-empty
	// list means queries may be missing, and the caller must be told.
	UnavailablePools []UnavailableAuditPool `json:"unavailablePools"`
}

// PoolDNSAuditQuery is an audited DNS query and the pool that answered it.
// Row IDs are only unique within a pool.
type PoolDNSAuditQuery struct {
	PoolID string `json:"poolId"`
	sandbox.DNSAuditQuery
}

// SOCKSAuditFilter narrows ListSOCKSAudit. Its fields mean what
// HTTPAuditFilter's do; Host is the destination host, at any port unless written
// host:port.
type SOCKSAuditFilter struct {
	// ID reads the one event with this ID, from each pool asked; IDs are only
	// unique within a pool, so a caller wanting one record names the pool too.
	ID        auditid.SOCKSEventID
	SandboxID string
	PoolID    string
	Host      string
	Since     time.Time
	Until     time.Time
	Blocked   *bool
	Ascending bool
	After     map[string]auditid.SOCKSEventID
	Limit     int
}

// SOCKSAuditResult is a merged read of every pool that was asked.
type SOCKSAuditResult struct {
	Events []PoolSOCKSAuditEvent `json:"events"`
	// UnavailablePools are the pools asked that did not answer. A non-empty
	// list means events may be missing, and the caller must be told.
	UnavailablePools []UnavailableAuditPool `json:"unavailablePools"`
}

// PoolSOCKSAuditEvent is an audited SOCKS event and the pool that recorded it.
// Row IDs are only unique within a pool.
type PoolSOCKSAuditEvent struct {
	PoolID string `json:"poolId"`
	sandbox.SOCKSAuditEvent
}

// UnavailableAuditPool is a pool whose part of the trail could not be read.
type UnavailableAuditPool struct {
	PoolID string `json:"poolId"`
	Reason string `json:"reason"`
}

type SandboxProviderInstanceService interface {
	ListSandboxProviderCatalogItems(ctx context.Context) ([]SandboxProviderCatalogItem, error)
	ListSandboxProviderInstances(ctx context.Context, projectID string) ([]model.SandboxProviderInstance, error)
	CreateSandboxProviderInstance(ctx context.Context, projectID string, input CreateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error)
	GetSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*model.SandboxProviderInstance, error)
	UpdateSandboxProviderInstance(ctx context.Context, projectID, providerID string, input UpdateSandboxProviderInstanceBody) (*model.SandboxProviderInstance, error)
	DeleteSandboxProviderInstance(ctx context.Context, projectID, providerID string) error
	// CheckSandboxProviderInstance asks the instance's provider whether it
	// reaches what its pools need, and makes nothing (ADR 26-11-15-089).
	CheckSandboxProviderInstance(ctx context.Context, projectID, providerID string) (*ProviderCheck, error)
}

// PoolService manages project-scoped pools: the user-visible sharing boundary
// sandboxes are scheduled into, each its own runtime host. It also carries the
// pool agent surface: registration, heartbeats, and sandbox-state reports.
type PoolService interface {
	ListPools(ctx context.Context, projectID string) ([]model.Pool, error)
	CreatePool(ctx context.Context, projectID string, input CreatePoolBody) (*model.Pool, error)
	GetPool(ctx context.Context, projectID, poolID string) (*model.Pool, error)
	UpdatePool(ctx context.Context, projectID, poolID string, input UpdatePoolBody) (*model.Pool, error)
	DeletePool(ctx context.Context, projectID, poolID string) error
	SetDefaultPool(ctx context.Context, projectID, poolID string) (*model.Project, error)
	UnsetDefaultPool(ctx context.Context, projectID, poolID string) (*model.Project, error)
	ReconcilePool(ctx context.Context, projectID, poolID string) (*model.Pool, error)
	// ClearPoolCache has the pool agent stop every running sandbox on the pool
	// and empty the pool's caches, and returns the sandboxes it stopped once the
	// cache is empty.
	ClearPoolCache(ctx context.Context, projectID, poolID string) ([]string, error)
	// ListHTTPAudit reads the HTTP exchanges the project's pool proxies
	// audited, from every pool the filter allows, merged newest first (ADR 0130
	// §§1, 4). A pool that does not answer is reported, not dropped.
	ListHTTPAudit(ctx context.Context, projectID string, filter HTTPAuditFilter) (*HTTPAuditResult, error)
	// GetHTTPAudit reads one audited exchange in full from the pool that
	// recorded it, narrowed to sandboxID when it is set.
	GetHTTPAudit(ctx context.Context, projectID, poolID, sandboxID string, id auditid.ExchangeID) (*PoolHTTPAuditExchangeDetail, error)
	// OpenHTTPAuditArtifact streams a body or upgraded stream recorded beside
	// one audited exchange on one pool, narrowed to sandboxID when it is set.
	// The caller closes the artifact's body.
	OpenHTTPAuditArtifact(ctx context.Context, projectID, poolID, sandboxID string, id auditid.ExchangeID, artifact string) (*sandbox.HTTPAuditArtifact, error)
	// ListDNSAudit reads the DNS queries the project's pools answered for
	// their sandboxes, from every pool the filter allows, merged as
	// ListHTTPAudit merges (ADR 0148).
	ListDNSAudit(ctx context.Context, projectID string, filter DNSAuditFilter) (*DNSAuditResult, error)
	// ListSOCKSAudit reads the SOCKS and SSH events the project's pool proxies
	// audited, from every pool the filter allows, merged as ListHTTPAudit
	// merges.
	ListSOCKSAudit(ctx context.Context, projectID string, filter SOCKSAuditFilter) (*SOCKSAuditResult, error)
	// OpenPoolPprof fetches one profile from one of the pool's processes —
	// agent, proxy or mediator — through the pool's agent, on a pool with
	// profiling on. The caller closes the profile's body.
	OpenPoolPprof(ctx context.Context, projectID, poolID, process, profile string, seconds int) (*sandbox.PoolProfile, error)
	// OpenPoolConsole opens the pool host's administrative console: one
	// command over pipes, or a terminal the host's agent makes
	// (ConsoleOptions.Terminal), as root on the machine running the pool's
	// runtime, for debugging the backend itself.
	OpenPoolConsole(ctx context.Context, projectID, poolID string, opts sandbox.ConsoleOptions) (sandbox.Stream, error)
	// OpenPoolLogs reads whatever the pool's backend recorded about the machine
	// running its runtime: a VM's serial console, a Docker daemon's journal.
	OpenPoolLogs(ctx context.Context, projectID, poolID string, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error)
	// OpenSnapshotBuildLogs streams the feature logs of the pool's snapshot
	// build keyed key, through its pool agent (ADR 26-11-23-004 §4).
	OpenSnapshotBuildLogs(ctx context.Context, projectID, poolID, key string, opts sandbox.SnapshotBuildLogOptions) (io.ReadCloser, error)
	// DialSnapshotBuildExec opens a command, or a shell, in the box of the
	// pool's snapshot build keyed key, through its pool agent, as a
	// connection of execstream frames (ADR 26-11-23-004 §§4-5).
	DialSnapshotBuildExec(ctx context.Context, projectID, poolID, key string, opts sandbox.ConsoleOptions) (net.Conn, error)
	// BuildPoolGuestImage rebuilds the guest image the pool's backend boots, on
	// that pool's own host, and publishes the artifacts where the backend looks
	// for a local build (ADR 0062 §7).
	BuildPoolGuestImage(ctx context.Context, projectID, poolID string, opts sandbox.GuestImageBuildOptions) (*sandbox.GuestImageBuild, error)

	UpdatePoolStatus(ctx context.Context, poolID string, input UpdatePoolStatusBody) (*model.Pool, error)
	ReportPoolSandboxStates(ctx context.Context, poolID string, input ReportPoolSandboxStatesBody) error
	MintSandboxAgentStatusTokens(ctx context.Context, poolID string, input MintSandboxAgentStatusTokensBody) (*MintSandboxAgentStatusTokensResponseBody, error)
	GetPoolSandboxRuntimeIntent(context.Context, string, string, int64) (*sandboxconfig.PublishedSandboxRuntime, error)
	ReportSandboxAgentStatus(ctx context.Context, poolID string, probeAt time.Time, input ReportSandboxAgentStatusBody) error
	// ReportSandboxInventories records what the pool's sandboxes' list reads
	// answer, and names the sandboxes it needs in full (ADR 26-10-11-657 §2).
	ReportSandboxInventories(ctx context.Context, poolID string, input ReportSandboxInventoriesBody) (*ReportSandboxInventoriesResponseBody, error)
	ReportPoolResources(ctx context.Context, poolID string, input ReportPoolResourcesBody) error
	// ListPoolHeldSandboxes returns the ID of every sandbox row on the pool, in
	// any state: the set whose trees the pool agent may not reap
	// (ADR 26-10-01-876).
	ListPoolHeldSandboxes(ctx context.Context, poolID string) ([]string, error)
	AuthorizePoolSandboxStart(ctx context.Context, poolID, sandboxID string, epoch int64) error
	// ResolveDriverKey answers a pool's proxy, for the pool's own engine,
	// with what it puts in place of the sentinel the pool's host holds for
	// its provider's key, where the driver sends it to host (ADR
	// 26-11-11-080 §9): only the asking pool's own provider's key, for its
	// recorded sentinel, while the pool is present.
	ResolveDriverKey(ctx context.Context, poolID, sentinel, host string) (string, error)
	CompletePoolSandboxSuspend(ctx context.Context, poolID, sandboxID, requestID string, epoch int64) error
}

// JobService exposes a project's pending reconcile work as jobs: each is a
// dirty mark in the reconcile engine, not a stored row.
type JobService interface {
	GetJob(ctx context.Context, projectID, jobID string) (*model.Job, error)
	ForceJob(ctx context.Context, projectID, jobID string) (*model.Job, error)
	ListJobs(ctx context.Context, projectID string) ([]model.Job, error)
}

// SecretService manages project-scoped secrets and their request/approval lifecycle.
type SecretService interface {
	ListSecrets(ctx context.Context, projectID string) ([]model.Secret, error)
	CreateSecret(ctx context.Context, projectID string, input CreateSecretBody) (*model.Secret, error)
	GetSecret(ctx context.Context, projectID, secretID string) (*model.Secret, error)
	UpdateSecret(ctx context.Context, projectID, secretID string, input UpdateSecretBody) (*model.Secret, error)
	DeleteSecret(ctx context.Context, projectID, secretID string) error
	// RefreshSecret writes a new value for a token, answering its refresh
	// request (ADR 26-09-25-122 §4).
	RefreshSecret(ctx context.Context, projectID, secretID string, input RefreshSecretBody) (*model.Secret, error)

	ListSecretRequests(ctx context.Context, projectID, status string) ([]model.SecretRequest, error)
	GetSecretRequest(ctx context.Context, projectID, requestID string) (*model.SecretRequest, error)
	ApproveSecretRequest(ctx context.Context, projectID, requestID string, input ApproveSecretRequestBody) (*model.SecretRequest, error)
	DenySecretRequest(ctx context.Context, projectID, requestID, message string) error

	// Refresh requests ask a person for a new value of a token (ADR
	// 26-09-25-122 §4); RefreshSecret answers one, and a person may dismiss
	// one instead.
	ListSecretRefreshRequests(ctx context.Context, projectID, status string) ([]model.SecretRefreshRequest, error)
	DismissSecretRefreshRequest(ctx context.Context, projectID, requestID string) (*model.SecretRefreshRequest, error)

	// Bindings are the authorization (ADR 26-10-27-880 §1): a person's to
	// make, change and remove, each change recorded as an event.
	ListSecretBindings(ctx context.Context, projectID string, filter SecretBindingQuery) ([]model.SecretBinding, error)
	CreateSandboxSecretBinding(ctx context.Context, projectID, sandboxID string, input CreateSandboxSecretBindingBody) (*model.SecretGrantReceipt, error)
	CreateSecretBinding(ctx context.Context, projectID string, input CreateSecretBindingBody) (*model.SecretBinding, error)
	GetSecretBinding(ctx context.Context, projectID, bindingID string) (*model.SecretBinding, error)
	UpdateSecretBinding(ctx context.Context, projectID, bindingID string, input UpdateSecretBindingBody) (*model.SecretBinding, error)
	// DeleteSecretBinding removes a binding and those handed on under it,
	// returning their IDs, the one asked for first.
	DeleteSecretBinding(ctx context.Context, projectID, bindingID string) ([]string, error)
	ListSecretBindingEvents(ctx context.Context, projectID string, filter SecretBindingEventQuery) ([]model.SecretBindingEvent, error)
	// ListBoundSecrets resolves what applies at a target: per variable the
	// narrowest use binding, and every delegate binding (ADR 26-10-27-880 §2).
	ListBoundSecrets(ctx context.Context, projectID, targetKind, target string) ([]BoundSecret, error)

	ResolveSandboxSecret(ctx context.Context, poolID, sandboxID, sentinel, host string, sshPort int) (*model.SandboxSecretResolution, error)
	ResolveSandboxRawSecret(ctx context.Context, poolID, sandboxID, sentinel string) (*model.SandboxSecretResolution, error)
	// RecordSandboxSecretRejection takes what an upstream made of a credential
	// the pool's proxy swapped in, and decides whether it needs a person
	// (ADR 0132). ListSecretRejections is what the window reads back.
	RecordSandboxSecretRejection(ctx context.Context, poolID, sandboxID, sentinel, host, outcome, valueGeneration string) error
	ListSecretRejections(ctx context.Context, projectID string) ([]model.SecretRejection, error)

	// The agent credentials broker (ADR 0031). Every call is made by a pool
	// agent on behalf of one of its own sandboxes, so each takes the calling
	// pool's ID and verifies the sandbox belongs to it.
	// ListSandboxCredentials lists what a sandbox holds, with the route lists
	// each grant is held to when routes.
	ListSandboxCredentials(ctx context.Context, poolID, sandboxID string, routes bool) ([]SandboxCredential, error)
	CreateSandboxCredentialRequest(ctx context.Context, poolID string, input CreateSandboxCredentialRequestBody) (*model.SecretRequest, error)
	// GetSandboxCredentialRequest reads one of a sandbox's asks and, for
	// each part approved, the binding that answered it while it stands.
	GetSandboxCredentialRequest(ctx context.Context, poolID, sandboxID, requestID string) (*model.SecretRequest, RequestBindings, error)
	// ListSecretRefreshEvents reads the refresh audit trail: each ask for a
	// new value of a token, and how it was answered (ADR 26-09-25-122 §6).
	ListSecretRefreshEvents(ctx context.Context, projectID string, filter SecretRefreshFilter) ([]model.SecretRefreshEvent, error)
}

// HostTrustService is host trust (ADR 0149): an agent's ask, relayed by its
// pool, to trust a host whose certificate the pool's egress refuses, and the
// pins a person approves for one sandbox. The pool calls take the calling
// pool's ID and verify the sandbox belongs to it, as the broker's do.
type HostTrustService interface {
	CreateSandboxTrustRequest(ctx context.Context, poolID string, input CreateSandboxTrustRequestBody) (*model.HostTrustRequest, error)
	GetSandboxTrustRequest(ctx context.Context, poolID, sandboxID, requestID string) (*model.HostTrustRequest, *model.HostTrust, error)
	ListPoolHostTrusts(ctx context.Context, poolID string) ([]model.HostTrust, error)

	ListTrustRequests(ctx context.Context, projectID, status string) ([]model.HostTrustRequest, error)
	GetTrustRequest(ctx context.Context, projectID, requestID string) (*model.HostTrustRequest, error)
	ApproveTrustRequest(ctx context.Context, projectID, requestID string, input ApproveTrustRequestBody) (*model.HostTrustRequest, error)
	DenyTrustRequest(ctx context.Context, projectID, requestID, message string) error

	ListSandboxHostTrusts(ctx context.Context, projectID, sandboxID string) ([]model.HostTrust, error)
	DeleteSandboxHostTrust(ctx context.Context, projectID, sandboxID, trustID string) error
}

// SandboxCredential is one credential a sandbox holds, as the agent
// credentials protocol lists it (ADR 26-10-27-880): an effective binding
// covering the sandbox, and for a use the variable its sentinel is delivered
// in. A delegate binding has no variable: it delivers nothing to its holder.
type SandboxCredential struct {
	SSHIdentity bool
	Name        string
	EnvName     string
	SecretID    string
	BindingID   string
	Hosts       []string
	Purpose     string
	// Raw is the binding's raw delivery, when it hands the value over (ADR
	// 26-10-27-840).
	Raw string
	// ExpiresAt is the latest of the grants' expiries, and Hosts their
	// union: until when, and where, the credential may be sent at all.
	ExpiresAt *time.Time
	// Grants are, for a use, each grant its sentinel is held to: the
	// binding's, then each addition stacking on it (ADR 26-11-03-329 §3).
	Grants []SandboxCredentialGrant
	// Rejections are the hosts that refused the secret's value and could not
	// be answered by renewing it (ADR 0132), while they stand: what tells
	// the sandbox that holding the credential is not the same as it working.
	Rejections []SandboxCredentialRejection
	// RouteLists are, for a delegation, the lists it is held to, as
	// SandboxCredentialGrant.RouteLists.
	RouteLists []agentcreds.RouteList
}

// SandboxCredentialRejection is one standing rejection of a credential's
// secret, as the sandbox holding it is told. Where it was last seen is left
// out: the rejection is the secret's, and it may have been seen in another
// sandbox.
type SandboxCredentialRejection struct {
	Host        string
	Reason      string
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// SandboxCredentialGrant is one grant a credential in a variable is held to.
type SandboxCredentialGrant struct {
	BindingID string
	// BindingRevision is the binding's model.SecretBinding.Revision: with
	// BindingID, what the pool looks for in what its proxy holds before it
	// lists the credential as delivered (ADR 26-12-04-514 §2).
	BindingRevision string
	Adds            bool
	Hosts           []string
	ExpiresAt       *time.Time
	// RouteLists are the lists a request under the grant is held to
	// (store.SourcedRouteLists), when asked for. None is "not reported".
	RouteLists []agentcreds.RouteList
}

// SecretBindingQuery narrows a binding listing. Secret and Target name their
// object by name or ID; an empty field filters nothing.
type SecretBindingQuery struct {
	Secret     string
	TargetKind string
	Target     string
	ParentID   string
}

// SecretBindingEventQuery narrows a binding history listing.
type SecretBindingEventQuery struct {
	BindingID string
	Secret    string
	Since     time.Time
	Limit     int
}

// BoundSecret is one binding that applies at a target, resolved: where it
// comes from, and the route lists a request carrying it must pass, the
// secret's first (ADR 26-10-27-880 §4).
type BoundSecret struct {
	Binding    model.SecretBinding
	SecretName string
	RouteLists [][]model.SecretRoute
	// ExpiresAt is when it stops applying: the earlier of the binding's
	// expiry and its parent's.
	ExpiresAt *time.Time
	// NotApplied is why an addition does not apply, when it does not (ADR
	// 26-11-03-329 §2).
	NotApplied string
}

// SecretRefreshFilter is the store's filter for the refresh trail, named here
// so a handler builds it through its services dependency rather than
// importing internal/store.
type SecretRefreshFilter = store.SecretRefreshFilter

// SSHKeyService manages project-scoped SSH keys that authorize SSH access to
// that project's sandboxes (ADR 0024 §5).
type SSHKeyService interface {
	ListSSHKeys(ctx context.Context, projectID string) ([]model.SSHKey, error)
	CreateSSHKey(ctx context.Context, projectID string, input CreateSSHKeyBody) (*model.SSHKey, error)
	DeleteSSHKey(ctx context.Context, projectID, keyID string) error
}

// SkillsSourceService manages a project's skills sources: the skills
// repositories every discobox of the project is created with, which the
// creating client copies into its request (ADR 26-10-14-894).
type SkillsSourceService interface {
	ListProjectSkillsSources(ctx context.Context, projectID string) ([]model.ProjectSkillsSource, error)
	CreateProjectSkillsSource(ctx context.Context, projectID string, input CreateProjectSkillsSourceBody) (*model.ProjectSkillsSource, error)
	DeleteProjectSkillsSource(ctx context.Context, projectID, sourceID string) error
}

// GatewayService manages a project's gateways (ADR 26-10-16-470): routes the
// pool proxy sends a provider's API through, and the server environment values
// their headers take, which only a pool asks for.
type GatewayService interface {
	ListProjectGateways(ctx context.Context, projectID string) ([]model.ProjectGateway, error)
	GetProjectGateway(ctx context.Context, projectID, name string) (*model.ProjectGateway, error)
	PutProjectGateway(ctx context.Context, projectID, name string, route gateway.Route) (*model.ProjectGateway, error)
	DeleteProjectGateway(ctx context.Context, projectID, name string) error
	ResolveGatewayHeaders(ctx context.Context, poolID, sandboxID, name string, env []string) (map[string]string, error)
}

// OIDCService manages the server-scoped workload trust records.
type OIDCService interface {
	ListOIDCIssuers(context.Context) ([]model.OIDCIssuer, error)
	CreateOIDCIssuer(context.Context, apimodel.CreateOIDCIssuerBody) (*model.OIDCIssuer, error)
	UpdateOIDCIssuer(context.Context, string, apimodel.UpdateOIDCIssuerBody) (*model.OIDCIssuer, error)
	DeleteOIDCIssuer(context.Context, string) error
	ListOIDCRules(context.Context) ([]model.OIDCRule, error)
	CreateOIDCRule(context.Context, apimodel.CreateOIDCRuleBody) (*model.OIDCRule, error)
	DeleteOIDCRule(context.Context, string) error
}

// PeerService manages the iroh endpoint IDs enrolled on this server (ADR
// 0095). It is server-scoped rather than project-scoped: an iroh connection
// carries the entire control-plane API, so an enrolled ID authenticates as a
// user and the existing authorization pipeline decides the rest.
//
// It is the managed half of two layers. The other is the authorized_ids file,
// which is deliberately not reachable from here — it is what an operator falls
// back to when the API is what they are trying to reach (ADR 0095 §3, enrolled iroh IDs).
type PeerService interface {
	ListPeers(ctx context.Context) ([]model.Peer, error)
	CreatePeer(ctx context.Context, input CreatePeerBody) (*model.Peer, error)
	DeletePeer(ctx context.Context, idOrPrefix string) error
}

// SSHIngress is what a client needs to verify this server's SSH ingress (ADR
// 0024, ADR 0057). It is a resolved value rather than a service: the host key
// is loaded once at startup, so there is nothing to call.
//
// The host key is all of it. Every server serves SSH, over the one transport
// its API already answers on (`GET /api/ssh/connect`), so there is no address to
// advertise and nothing to enable — only a key to pin.
type SSHIngress struct {
	HostKey string
}

// ServerPeer is this server's own peer identity, served by GET /api/server/peer so a
// client that already reaches this server some other way can learn the address
// to dial it at (ADR 0098). Like SSHIngress it is a resolved value rather than
// a service: the identity is loaded once, at the point the iroh endpoint is
// configured, and cannot change while the process runs — it is the address.
//
// Every server has one, whatever it listens on: the key is loaded on every
// start, and only the iroh endpoint is opt-in (ADR 0117).
type ServerPeer struct {
	ID string
}

// ServerInfo is what GET /api/server serves: what this server calls itself, which
// a client offers as the name to register it under (ADR 0116 §2). It is
// configuration resolved at startup, fixed for the life of the process.
type ServerInfo struct {
	Name string
}

// IrohListener is what this server's iroh listener is doing right now.
//
// Unlike [ServerPeer], which is an identity resolved once and fixed for the
// life of the process, this changes underneath a running server — and it is the
// change nobody could see. A listener that loses its relay leaves the process
// up, the unix socket answering and /healthz saying ready, while every client
// dialing its peer ID times out. Reporting it here means an operator who can
// reach this server by any transport at all can ask about the one that is
// broken.
type IrohListener struct {
	// Online reports whether the listener has a relay right now. Without one it
	// is reachable only from networks that can route to its sockets directly.
	Online bool
	// HomeRelay is the relay it is reachable through, empty when it has none.
	HomeRelay string
	// Since is when Online last changed, so a report can say how long a
	// listener has been off its relay rather than only that it is.
	Since time.Time
	// Sockets are the local UDP addresses it is bound to, and DirectAddrs the
	// addresses it believes peers can reach it at.
	Sockets     []string
	DirectAddrs []string
}

// IrohListenerService reports the listener's current state, and whether it has
// been read yet. A server with no iroh endpoint has a nil service: it has no
// listener rather than one that is down.
type IrohListenerService func() (IrohListener, bool)

// Services groups the dependencies needed by the API operations.
type Services struct {
	// SSH is served by GET /api/ssh so a client can pin the host key before it
	// holds any other credential.
	SSH SSHIngress

	// ServerPeer is served by GET /api/server/peer: who this server is, for a client
	// deciding what to dial. Peers, below, is the other direction — who this
	// server admits.
	ServerPeer ServerPeer

	// ServerInfo is served by GET /api/server: what this server calls itself.
	ServerInfo ServerInfo

	// IrohListener is served beside it: not who this server is, but whether the
	// transport clients dial is working. Nil when this server has no iroh
	// endpoint at all.
	IrohListener IrohListenerService

	Projects       ProjectService
	HarnessConfigs HarnessConfigService
	Sandboxes      SandboxService
	Providers      SandboxProviderInstanceService
	Pools          PoolService
	Jobs           JobService
	Secrets        SecretService
	HostTrusts     HostTrustService
	SSHKeys        SSHKeyService
	SkillsSources  SkillsSourceService
	Gateways       GatewayService
	Peers          PeerService
	OIDC           OIDCService
	// Assets answers a pool's reads of the bundles in its scope (ADR
	// 26-10-16-423 §13). Only a pool reaches it.
	Assets AssetService
	// PoolUpgrades answers the pools the server is still bringing onto its
	// agent, which its health endpoint reports (ADR 26-11-14-624).
	PoolUpgrades PoolUpgradeService
}

// PoolUpgradeService counts the pools registered before this server started
// that it has not yet brought onto its agent, and gives the last error of
// those that have one, which the unauthenticated health endpoint carries
// (ADR 26-12-02-231). What every pool waits on is logged, not answered.
type PoolUpgradeService interface {
	PoolsUpgrading(ctx context.Context) PoolUpgrades
}

// PoolUpgrades counts the pools still upgrading, and how many of them wait
// only for their last handover's old slot to drain: an upgrade held back on
// purpose, which health says rather than counting it stuck.
type PoolUpgrades struct {
	Upgrading int
	Draining  int
	// Errors is, for the pools counted that have one, each one's name and
	// last error, sorted by name. Health carries the first
	// health.MaxPoolErrors.
	Errors []health.PoolError
}

// AssetService serves bundles to a pool by blob (ADR 26-10-16-423 §13): only
// the manifests its scope pins — the release's platform bundle and the
// bundles its project's harness configs name — and only the blobs those
// manifests reference.
type AssetService interface {
	// ResolveAssetName answers the manifest a bundle name in the pool's scope
	// names now, for registration and re-pinning.
	ResolveAssetName(ctx context.Context, poolID, name string) (AssetContent, error)
	// AssetManifest answers a manifest by digest, under the name of the pin
	// it is, or is listed by.
	AssetManifest(ctx context.Context, poolID, name, digest string) (AssetContent, error)
	// AssetBlob answers a blob a manifest in the pool's scope references.
	AssetBlob(ctx context.Context, poolID, digest string) (AssetContent, error)
}

// AssetContent is a manifest or a blob, checked against its digest as it is
// read: the read that would end it fails instead when its bytes are not that
// digest's. The caller closes Body.
type AssetContent struct {
	// MediaType is a manifest's own; a blob's is empty.
	MediaType string
	Digest    string
	Size      int64
	Body      io.ReadCloser
}

// InventoryRead names one of the reads a sandbox's inventory answers
// (ADR 26-10-11-657 §4).
type InventoryRead struct {
	Part InventoryPart
	// ID is the exec or service read, for the parts that read one.
	ID string
	// Caller filters InventoryExecs to the execs this caller created, as the
	// sandbox agent's own listing filters them (execcaller.Caller.Matches).
	// Empty is no filter.
	Caller string
}

// InventoryPart is which of a sandbox's routes a read is of.
type InventoryPart string

const (
	InventoryExecs    InventoryPart = "execs"
	InventoryExec     InventoryPart = "exec"
	InventoryServices InventoryPart = "services"
	InventoryService  InventoryPart = "service"
	InventoryTools    InventoryPart = "tools"
	InventoryScreen   InventoryPart = "screen"
)
