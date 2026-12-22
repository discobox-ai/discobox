// Package model defines the combined database and API resource models.
//
// These structs intentionally carry GORM persistence tags together with JSON
// and OpenAPI-facing tags. If the API and database shapes diverge later,
// split only the affected resources into DTOs.
package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/internal/originkey"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/x/id"
)

const (
	// Pool desired state is DesiredStatePresent / DesiredStateDeleted, shared
	// with every other orchestrated resource (see lifecycle.go).

	PoolStatePending     = "pending"
	PoolStateRegistering = "registering"
	PoolStateActive      = "active"
	PoolStateOffline     = "offline"
	PoolStateFailed      = "failed"
	PoolStateDeleted     = "deleted"

	// SandboxStatePending opens the sandbox existence vocabulary. Only
	// SandboxReconciler writes State; what the container is doing lives on
	// RuntimeState, written only by the pool agent's reports (ADR 0034 §§1–2).
	SandboxStatePending = "pending"
	// SandboxStateAwaitingSource means the sandbox is provisioned and waiting
	// for the client to push its source, because the source is a local
	// directory this server's provider cannot reach. The client pushes into the
	// sandbox's repository, then calls continue to name the commit to check out.
	//
	// It reads like a runtime condition and is not one: the reconciler sets it,
	// parks on it, resumes from it, and derives its give-up deadline from the
	// StateChangedAt it stamps. It is a phase of creation (ADR 0034 §3).
	SandboxStateAwaitingSource = "awaiting_source"
	// SandboxStateReady means the reconciler has converged the sandbox's
	// container against its spec. Whether that container is running is a
	// separate question, answered by RuntimeState.
	SandboxStateReady = "ready"
	// SandboxStateArchived means the container and every disposable resource are
	// gone, and the sandbox's durable tree is retained on its pool host so it can
	// be reinstantiated (ADR 0022 §1). It is the settled observation of desired
	// state `archived`, not a power state: an archived sandbox has nothing to
	// start.
	SandboxStateArchived = "archived"
	SandboxStateDeleted  = "deleted"
	SandboxStateFailed   = "failed"

	// SandboxRuntimeStateStarting opens the sandbox runtime vocabulary: what
	// the container is doing, as observed and reported by the pool agent
	// hosting it (ADR 0017 §10, ADR 0034 §2).
	// Store.ApplySandboxStateReports is the only writer.
	//
	// The empty value is the fifth member of this vocabulary and means *not
	// observed*, which is not the same as SandboxRuntimeStateStopped: it is what
	// a sandbox reads between being recorded and its agent first reporting on
	// it. It is deliberately absent from SandboxRuntimeStates, because the API
	// omits the field entirely rather than serving an empty enum value.
	SandboxRuntimeStateStarting = "starting"
	SandboxRuntimeStateRunning  = "running"
	SandboxRuntimeStateStopping = "stopping"
	SandboxRuntimeStateStopped  = "stopped"
	// SandboxRuntimeStateSuspended is a container frozen whole: its memory and
	// every process kept, nothing in it running (ADR 26-10-16-420 §1). Any
	// start, or any use, thaws it.
	SandboxRuntimeStateSuspended = "suspended"

	// GitSourceDeliveryClone has the sandbox fetch the source itself.
	// GitSourceDeliveryPush has the client push it in, for a local directory the
	// provider cannot reach. Delivery is stated, never inferred from which
	// source fields happen to be set.
	GitSourceDeliveryClone = "clone"
	GitSourceDeliveryPush  = "push"
	// GitSourceDeliveryCache has a client deliver the source into a namespace
	// of the pool's cache for its remote, which the sandbox clones (ADR
	// 26-10-10-545). It is every source created since; the two above are the
	// record of how earlier ones were delivered.
	GitSourceDeliveryCache = "cache"

	// SandboxUpgradePolicyAutomatic and SandboxUpgradePolicyManual are a
	// project's answer to whether its stopped and failed sandboxes follow their
	// harness bundle (ADR 0082 §3, ADR 0121).
	//
	// The empty value is the third member of this vocabulary and means *the
	// server default*, which is automatic: a project that has never chosen
	// tracks the default as it changes rather than being frozen to whatever it
	// was at create. It is deliberately absent from SandboxUpgradePolicies,
	// because the API omits the field rather than serving an empty enum value.
	SandboxUpgradePolicyAutomatic = "automatic"
	SandboxUpgradePolicyManual    = "manual"
)

// Enum registries. Each slice is the canonical set of values a string-typed
// domain field may hold. They exist to be enumerated: the API layer serves
// these values verbatim (see services.Convert), and TestModelEnumsMatchAPISchema
// cross-checks every slice against the generated OpenAPI enum so the two lists
// cannot silently drift. Keep each slice in sync with the consts directly above
// it — a value present in one list but not the other is exactly the bug the test
// catches.
var (
	PoolStates = []string{
		PoolStatePending,
		PoolStateRegistering,
		PoolStateActive,
		PoolStateOffline,
		PoolStateFailed,
		PoolStateDeleted,
	}
	SandboxStates = []string{
		SandboxStatePending,
		SandboxStateAwaitingSource,
		SandboxStateReady,
		SandboxStateArchived,
		SandboxStateDeleted,
		SandboxStateFailed,
	}
	SandboxRuntimeStates = []string{
		SandboxRuntimeStateStarting,
		SandboxRuntimeStateRunning,
		SandboxRuntimeStateStopping,
		SandboxRuntimeStateStopped,
		SandboxRuntimeStateSuspended,
	}
	GitSourceDeliveries = []string{
		GitSourceDeliveryClone,
		GitSourceDeliveryPush,
		GitSourceDeliveryCache,
	}
	GitSourcePurposes = []string{
		GitSourcePurposeWork,
		GitSourcePurposeSkills,
	}
	SandboxUpgradePolicies = []string{
		SandboxUpgradePolicyAutomatic,
		SandboxUpgradePolicyManual,
	}
)

// SandboxUpgradesAutomatically reports whether a project permits
// unattended sandbox re-pins.
//
// Empty is automatic, which is what makes the default a server-side answer the
// project follows rather than a value copied into every row at create.
func SandboxUpgradesAutomatically(project *Project) bool {
	if project == nil {
		return false
	}
	return strings.TrimSpace(project.SandboxUpgradePolicy) != SandboxUpgradePolicyManual
}

// SandboxIsLive reports whether a sandbox has a container something is
// currently relying on, and so must not be rebuilt underneath it.
//
// Running is the obvious case. Awaiting-source is the subtle one: it is parked
// mid-create waiting for the client's push, and replacing its container in the
// middle of that hands the push a different sandbox than the one it started
// against. The transitional runtime states count as live because the runtime is
// acting on the container right now, and suspended because its container holds
// the memory of everything that was running in it.
//
// It takes the sandbox rather than a state string because the question spans
// both state axes: `awaiting_source` is a phase of creation and the rest are
// power (ADR 0034 §§1–2). That is also why it is a function rather than a
// comparison at each call site — the wedge described in ADR 0017 §4 came from
// checks spelled State == "stopped", which is really asking "is anything
// relying on this", a question several values answer the same way.
//
// Archived is not live, and the answer is not the interesting part: an archived
// sandbox has no container by intent, so callers that treat "not live" as
// "needs a container built" must check desired state first (ADR 0022 §5).
func SandboxIsLive(sandbox *Sandbox) bool {
	if sandbox == nil {
		return false
	}
	if sandbox.State == SandboxStateAwaitingSource {
		return true
	}
	switch sandbox.RuntimeState {
	case SandboxRuntimeStateStarting, SandboxRuntimeStateRunning, SandboxRuntimeStateStopping, SandboxRuntimeStateSuspended:
		// An archived sandbox is not live whatever its last observation said:
		// the archive removed the container, and reports stop covering it
		// (ADR 0022 §5), so a stale `running` must not read as live.
		return sandbox.State != SandboxStateArchived && sandbox.State != SandboxStateDeleted
	default:
		return false
	}
}

// User represents an authenticated user.
type User struct {
	ID        string    `gorm:"primaryKey;type:text" json:"id" doc:"Stable user ID"`
	Email     string    `gorm:"uniqueIndex;not null;type:text" json:"email" doc:"User email address" format:"email"`
	Name      *string   `gorm:"type:text" json:"name,omitempty" doc:"Display name"`
	AvatarURL *string   `gorm:"column:avatar_url;type:text" json:"avatarUrl,omitempty" doc:"Avatar image URL" format:"uri"`
	Provider  string    `gorm:"not null;type:text;uniqueIndex:idx_user_provider_subject" json:"provider" doc:"Authentication provider"`
	Subject   string    `gorm:"not null;type:text;uniqueIndex:idx_user_provider_subject" json:"subject" doc:"Provider subject identifier"`
	CreatedAt time.Time `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`
}

func (User) TableName() string { return "users" }

func (u *User) BeforeCreate(_ *gorm.DB) error {
	if u.ID == "" {
		var err error
		u.ID, err = id.New(id.PrefixUser)
		if err != nil {
			return err
		}
	}
	return nil
}

// Project groups sandboxes and provider configuration.
type Project struct {
	ID          string `gorm:"primaryKey;type:text" json:"id" doc:"Stable project ID"`
	OwnerUserID string `gorm:"column:owner_user_id;not null;type:text;uniqueIndex:idx_project_owner_name,priority:1" json:"ownerUserId" doc:"Owning user ID"`
	Name        string `gorm:"not null;type:text;uniqueIndex:idx_project_owner_name,priority:2" json:"name" doc:"Project display name" maxLength:"200"`
	// Default is the flag that resolves the "default" project alias. It is the
	// only thing that does: a project is addressed by ID, and by name only as a
	// client-side convenience, so nothing about the default project's name or
	// identity is special.
	Default                bool   `gorm:"column:default_project;not null;default:false" json:"default" doc:"Whether this is the user's default project"`
	DefaultPoolID          string `gorm:"column:default_pool_id;type:text;default:''" json:"defaultPoolId,omitempty" doc:"Default pool ID for new sandboxes"`
	DefaultHarnessConfigID string `gorm:"column:default_harness_config_id;type:text;default:''" json:"defaultHarnessConfigId,omitempty" doc:"Default harness config ID"`
	// ArchiveRetentionSeconds is how long this project's archived sandboxes are
	// kept before they are purged (ADR 0022 §4). Zero means the server default:
	// a project that has never chosen gets the default as it changes, rather
	// than being frozen to whatever it was at create time.
	ArchiveRetentionSeconds int64 `gorm:"column:archive_retention_seconds;not null;default:0" json:"archiveRetentionSeconds,omitempty" doc:"How long archived sandboxes are kept before being purged, in seconds. Zero means the server default."`
	// SandboxUpgradePolicy decides whether this project's stopped sandboxes are
	// re-pinned onto their harness config's bundle when that bundle moves
	// (ADR 0082 §3). Empty means the server default, which is `automatic`.
	//
	// It is an opt-out rather than an opt-in because the upgrade is what a user
	// wants almost always; what it buys is the ability to hold a discobox on
	// the bundle it was built with, since a rebuild discards whatever was
	// written to the container's filesystem outside its durable volumes.
	SandboxUpgradePolicy string `gorm:"column:sandbox_upgrade_policy;not null;type:text;default:''" json:"sandboxUpgradePolicy,omitempty" doc:"Whether this project's stopped and failed sandboxes follow their harness config's bundle. Empty means the server default, which is automatic." enum:"automatic,manual"`
	// HarnessChangesExplained is always true, and not stored: an older client
	// read it to decide whether to explain saving a discobox's harness
	// changes, which there are no more of (ADR 26-12-18-506 §7). Its column
	// stays until the next release drops it.
	HarnessChangesExplained bool `gorm:"-" json:"harnessChangesExplained"`
	// Warnings is what a create's answer asks its caller to know, such as a
	// default provider that could not be copied. It is not stored.
	Warnings []string `gorm:"-" json:"warnings,omitempty"`
	// Egress is the project's level of every one of its discoboxes' egress
	// policy (ADR 26-10-01-032). The effective policy is merged whenever it is
	// delivered, never stored, so a change here reaches each discobox by
	// marking its egress push. Written by store.SetProjectEgress alone.
	Egress    egress.Policy `gorm:"column:egress;type:text;serializer:json" json:"egress" doc:"The project's egress policy level"`
	CreatedAt time.Time     `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time     `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`

	Owner                    *User                     `gorm:"-" json:"owner,omitempty" doc:"Project owner"`
	Pools                    []Pool                    `gorm:"foreignKey:ProjectID" json:"pools,omitempty" doc:"Project pools"`
	Members                  []ProjectMember           `gorm:"foreignKey:ProjectID" json:"members,omitempty" doc:"Project members"`
	Sandboxes                []Sandbox                 `gorm:"foreignKey:ProjectID" json:"sandboxes,omitempty" doc:"Project sandboxes"`
	SandboxProviderInstances []SandboxProviderInstance `gorm:"foreignKey:ProjectID" json:"sandboxProviderInstances,omitempty" doc:"Sandbox provider instances"`
	HarnessConfigs           []HarnessConfig           `gorm:"foreignKey:ProjectID" json:"harnessConfigs,omitempty" doc:"Harness configurations"`
}

func (Project) TableName() string { return "projects" }

// AfterFind sets what every read project answers and nothing stores.
func (p *Project) AfterFind(_ *gorm.DB) error {
	p.HarnessChangesExplained = true
	return nil
}

func (p *Project) BeforeCreate(_ *gorm.DB) error {
	p.HarnessChangesExplained = true
	if p.ID == "" {
		var err error
		p.ID, err = id.New(id.PrefixProject)
		if err != nil {
			return err
		}
	}
	return nil
}

// PersonUserPrefix starts every person's user ID, and nothing else's: it is
// how a sandbox's creator is told from the operator, a workload, or a user of
// Discobot, the removed front end whose user IDs old records keep, since a
// sandbox records only the ID.
const PersonUserPrefix = "person:"

// IsPersonID reports whether userID is a person's.
func IsPersonID(userID string) bool { return strings.HasPrefix(userID, PersonUserPrefix) }

type personWriteKey struct{}

// WithPersonWrite marks ctx as a request of a person's, or of a discobox one
// created, so what it writes is recorded as theirs: an address or an image
// recorded that way is reached only as the server reaches what a person gave
// it, by a renewal or a fetch that has no caller to ask (ADR 26-12-14-049
// §5).
func WithPersonWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, personWriteKey{}, true)
}

// AsServerWork marks ctx as the server's own work done while answering a
// person's request, such as seeding a new project's built-in harnesses: what
// it reads and writes is not what the person named.
func AsServerWork(ctx context.Context) context.Context {
	return context.WithValue(ctx, personWriteKey{}, false)
}

// PersonWrite reports whether ctx is a person's request.
func PersonWrite(ctx context.Context) bool {
	marked, _ := ctx.Value(personWriteKey{}).(bool)
	return marked
}

// ServerLevel is what this build of the server can be relied on for, recorded
// on its cluster lease. ServerLevelPeople applies every rule a signed-in
// person is held to. ServerLevelSignIns honors a sign-in made from a client
// (ADR 26-12-15-359 §2): its save-back never writes over one, and its secret
// and binding APIs never change or remove one. ServerLevelSignInsWin
// resolves a box's bindings with a sign-in winning at its variable (ADR
// 26-12-15-359 §3): a member below it resolves the narrowest binding, and
// would deliver a box another set of sentinels than the members at it.
// ServerLevelNoSaveBack saves nothing from a box: a member below it may still
// write save-back's columns, which the move takes again while one is live
// (ADR 26-12-18-506 §3).
const (
	ServerLevelPeople     = 1
	ServerLevelSignIns    = 2
	ServerLevelSignInsWin = 3
	ServerLevelNoSaveBack = 4
	ServerLevel           = ServerLevelNoSaveBack
)

// A person's role in a project (ADR 26-12-14-049 §2). Only people are held
// to these: the operator counts as ProjectRoleAdmin everywhere, and workloads
// and sandboxes keep rules of their own.
const (
	ProjectRoleView   = "project_view"
	ProjectRoleMember = "project_member"
	ProjectRoleAdmin  = "project_admin"
)

// NormalizeProjectRole is the role a stored value means. "owner" and "member"
// are what releases before the roles wrote for a project's creator, who had
// full access; an older server sharing the database still writes them during a
// rolling upgrade (ADR 26-12-14-049 §8). Anything else it does not know,
// the empty string included, is no role.
func NormalizeProjectRole(role string) string {
	switch role {
	case ProjectRoleView, ProjectRoleMember, ProjectRoleAdmin:
		return role
	case "owner", "member":
		return ProjectRoleAdmin
	default:
		return ""
	}
}

// ProjectRoleAllows reports whether role grants what need grants. An unknown
// role grants nothing, and an unknown need is granted to no one.
func ProjectRoleAllows(role, need string) bool {
	have, want := projectRoleRank(role), projectRoleRank(need)
	return want > 0 && have >= want
}

func projectRoleRank(role string) int {
	switch NormalizeProjectRole(role) {
	case ProjectRoleView:
		return 1
	case ProjectRoleMember:
		return 2
	case ProjectRoleAdmin:
		return 3
	default:
		return 0
	}
}

// ProjectMember grants a user access to a project.
type ProjectMember struct {
	ProjectID string `gorm:"column:project_id;primaryKey;type:text" json:"projectId" doc:"Project ID"`
	UserID    string `gorm:"column:user_id;primaryKey;type:text;index" json:"userId" doc:"User ID"`
	// Role has no column default: a write that leaves it out must not make
	// anyone an admin (ADR 26-12-14-049 §8).
	Role      string    `gorm:"not null;type:text" json:"role" doc:"Project role" enum:"project_view,project_member,project_admin"`
	CreatedAt time.Time `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`

	Project *Project `gorm:"foreignKey:ProjectID" json:"-"`
	User    *User    `gorm:"-" json:"-"`
}

func (ProjectMember) TableName() string { return "project_members" }

// EncryptionKey is one of a scope's data keys, stored only wrapped by the
// provider that wrapped it (ADR 26-11-02-902 §2). A scope is a project ID, or
// "server" for what belongs to the server. Without its provider a row opens
// nothing.
type EncryptionKey struct {
	Scope         string    `gorm:"column:scope;primaryKey;type:text" json:"-"`
	ID            string    `gorm:"column:id;primaryKey;type:text" json:"-"`
	Provider      string    `gorm:"column:provider;not null;type:text" json:"-"`
	ProviderKeyID string    `gorm:"column:provider_key_id;not null;type:text" json:"-"`
	Wrapped       []byte    `gorm:"column:wrapped;not null" json:"-"`
	CreatedAt     time.Time `gorm:"column:created_at;not null" json:"-"`
}

func (EncryptionKey) TableName() string { return "encryption_keys" }

// ServerState stores generic server settings and one-time state flags. Delete a
// row to allow its associated initialization to run again.
type ServerState struct {
	Key       string    `gorm:"primaryKey;type:text" json:"key" doc:"State key"`
	Value     RawJSON   `gorm:"column:value;type:text" json:"value,omitempty" doc:"State value"`
	CreatedAt time.Time `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`
}

func (ServerState) TableName() string { return "server_state" }

// HarnessConfig stores a project-scoped harness runtime configuration.
//
// A harness config is the single harness concept: the included harnesses are
// seeded as built-in configs rather than surfaced as separate definitions.
// Every registered config can run (ADR 26-11-02-152 §1). A box on it is given
// the person's FileOverrides over its bundle's Files, by path (ADR
// 26-12-18-506 §3).
type HarnessConfig struct {
	ExtendsID *string `gorm:"column:extends_id;type:text;index" json:"extends,omitempty"`
	Revision  int64   `gorm:"not null;default:1" json:"revision"`
	ID        string  `gorm:"primaryKey;type:text" json:"id" doc:"Stable harness config ID"`
	ProjectID string  `gorm:"column:project_id;not null;type:text;uniqueIndex:idx_harness_config_project_name,priority:1" json:"projectId" doc:"Project ID"`
	Slug      string  `gorm:"column:slug;not null;type:text;default:'';index" json:"slug" doc:"Stable, URL-safe identifier used to select the harness config (e.g. codex). Unique within the project." pattern:"^[a-z0-9][a-z0-9-]*$"`
	BuiltIn   bool    `gorm:"column:built_in;not null;default:false" json:"builtIn" doc:"True for the included harnesses seeded by the server. Built-in configs track their bundle and cannot be deleted."`
	Name      string  `gorm:"column:name;not null;type:text;uniqueIndex:idx_harness_config_project_name,priority:2" json:"name" doc:"Harness config name" maxLength:"200"`
	// Bundle is the harness bundle the manifest is read from and every box on
	// the harness applies (ADR 26-10-16-423 §2); a harness is nothing else
	// (ADR 26-11-01-122). A config registered before bundles has none, and
	// keeps the manifest its image's labels gave it until a bundle is
	// registered for it.
	Bundle       string `gorm:"column:bundle;not null;type:text;default:''" json:"bundle,omitempty" doc:"The harness bundle its manifest is read from and every discobox on it applies. Absent on a harness registered before bundles, which runs nowhere until a bundle is registered for it."`
	BundleDigest string `gorm:"column:bundle_digest;not null;type:text;default:''" json:"bundleDigest,omitempty" doc:"Content digest observed when the harness bundle was registered"`
	// ManifestDigest is the digest of the composed manifest the config
	// snapshots: the harness bundle's labels on the platform's layer (ADR
	// 26-10-16-423 §2). It moves when either moves and with nothing else, so a
	// platform-layer edit, which moves no bundle digest, still reaches the
	// sandboxes on the config (harnessconfigs.snapshotImageMetadata).
	ManifestDigest   string                `gorm:"column:manifest_digest;not null;type:text;default:''" json:"manifestDigest,omitempty" doc:"Digest of the manifest composed from the harness bundle's labels on the platform's layer, which moves when either does"`
	RunCommand       []string              `gorm:"column:run_command;type:text;serializer:json" json:"runCommand,omitempty" doc:"Run argv snapshotted from the registered bundle's label."`
	RelaunchCommand  []string              `gorm:"column:relaunch_command;type:text;serializer:json" json:"relaunchCommand,omitempty" doc:"Relaunch argv snapshotted from the registered bundle's label."`
	Files            []HarnessConfigFile   `gorm:"column:files;type:text;serializer:json" json:"files,omitempty" doc:"Non-secret files declared by the bundle's label. Baseline only, rewritten whenever the bundle is re-read; a person's live in FileOverrides."`
	Secrets          []HarnessConfigSecret `gorm:"column:secrets;type:text;serializer:json" json:"secrets,omitempty" doc:"Environment-variable secret declarations snapshotted from the image label."`
	Env              map[string]string     `gorm:"column:env;type:text;serializer:json" json:"env,omitempty" doc:"Default environment variables snapshotted from the image label."`
	Volumes          []harness.Volume      `gorm:"column:volumes;type:text;serializer:json" json:"volumes,omitempty" doc:"Declarative volumes snapshotted from the image label."`
	AdditionalGroups []string              `gorm:"column:additional_groups;type:text;serializer:json" json:"additionalGroups,omitempty" doc:"Supplementary OS groups snapshotted from the image label."`
	ImageEgressHosts []string              `gorm:"column:image_egress_hosts;type:text;serializer:json" json:"imageEgressHosts,omitempty" doc:"Hosts the registered bundle declares it needs, snapshotted from its label."`
	// Presentation is how a client shows the harness — description, vendor,
	// icon, accent color, homepage — snapshotted from the bundle's label
	// like the rest of the manifest (ADR 26-11-19-641 §1). Its fields are
	// columns of their own, named here under presentation_ so the root
	// module's type does not name this table's columns, and inline in the
	// API's config. A row from before them holds none until a snapshot
	// writes them.
	harness.Presentation `gorm:"embedded;embeddedPrefix:presentation_"`
	// Credentials are the credential documents the bundle declares (ADR
	// 26-12-18-506 §2): which files a box resolves {"$secret": NAME} leaves
	// in. Snapshotted like the rest of the manifest and sent to the pool, but
	// not served: no client needs it, and the strict response schema would
	// refuse it. Nil (a NULL column) is a config no server of this release
	// has snapshotted or moved yet, whose declaration is still its
	// save-back's (CredentialDeclaration); a snapshot of a bundle that
	// declares nothing stores an empty one.
	Credentials *harnesscred.Declaration `gorm:"column:credentials;type:text;serializer:json" json:"-"`
	// Providers are the credential providers the bundle declares (ADR
	// 26-12-15-359 §1): what a client signs in with, snapshotted like the
	// rest of the manifest and published read-only. A sandbox and its pool
	// are never given them. nil is a bundle declaring none, or a config
	// snapshotted before the field.
	Providers []harness.Provider `gorm:"column:providers;type:text;serializer:json" json:"providers,omitempty" doc:"Credential providers the registered bundle declares, and how a client signs in to each, snapshotted from its label."`
	// SignInOptional is whether the bundle declares that the harness works
	// with no login (ADR 26-12-22-640 §1), snapshotted like the rest of the
	// manifest. It is not served: an older client refuses a field it doesn't
	// know, and the sign-in states route says what follows from it.
	SignInOptional bool `gorm:"column:sign_in_optional;not null;default:false" json:"-"`
	// HookEvents are the hook events the registered bundle declares its
	// wiring publishes, each with its canonical name (ADR 26-12-01-879 §2).
	// nil (a NULL column) is undeclared — a bundle that names none, or a
	// config snapshotted before the field — and an empty list a harness that
	// publishes no hook, so the JSON tag keeps both: no omitempty.
	HookEvents []HarnessHookEvent `gorm:"column:hook_events;type:text;serializer:json" json:"hookEvents" doc:"Hook events the registered bundle declares it publishes, snapshotted from its label."`
	// ImageUsageRoutes are where the bundle declares its model traffic
	// carries a provider's usage (ADR 26-12-01-953 §3), normalized: the pool
	// proxy reads each box's tokens on them.
	ImageUsageRoutes []modelusage.Route `gorm:"column:image_usage_routes;type:text;serializer:json" json:"imageUsageRoutes,omitempty" doc:"Routes on which the registered bundle's model traffic carries a provider's token usage, snapshotted from its label."`
	// Egress is the harness level a person set (ADR 26-10-01-032). It is kept
	// apart from ImageEgressHosts so registering a new bundle replaces what the
	// bundle declares and leaves what a person chose alone.
	Egress egress.Policy `gorm:"column:egress;type:text;serializer:json" json:"egress" doc:"The harness config's egress policy level"`
	// SavedSaveBack, SavedFiles and SavedSecretIDs are the columns save-back
	// wrote (ADR 26-10-26-573), read-only here: only
	// store.UpdateHarnessConfigSavedData writes them, for the move
	// (harnessconfigs.MoveSavedHarnessData) to empty them once it has moved
	// what they held into FileOverrides and the config's own bindings (ADR
	// 26-12-18-506 §3), and for a project copy of a config the move can't take
	// yet. Until a config is moved its SavedFiles
	// are still delivered over its Files, and its SavedSaveBack's
	// credential documents stand in for Credentials. The next release drops
	// the columns (§7); an older server in a rolling upgrade still writes
	// them.
	SavedSaveBack  *harnesscred.Declaration `gorm:"column:save_back;->;type:text;serializer:json" json:"-"`
	SavedFiles     []HarnessConfigFile      `gorm:"column:configured_files;->;type:text;serializer:json" json:"-"`
	SavedSecretIDs []string                 `gorm:"column:configured_secret_ids;->;type:text;serializer:json" json:"-"`
	// FileOverrides are the files a person wrote (ADR 26-11-04-028): each adds
	// a path or replaces the bundle file at it. Only a person's request, and
	// the move of what save-back saved, write it; a bundle re-snapshot leaves
	// it alone, and a reset keeps it unless asked to clear it too.
	//
	// nil (a NULL column) marks a config from before the set existed, whose
	// person-added files may still sit in Files; splitFileOverrides moves them
	// out once, and every config it has seen, or created since, holds a non-nil
	// set, even an empty one.
	FileOverrides []HarnessConfigFile `gorm:"column:file_overrides;type:text;serializer:json" json:"fileOverrides,omitempty" doc:"Files a person added or overrode. Each wins by path over the bundle's, and survives a bundle refresh and a plain reset."`
	// EnvOverrides are the environment variables a person set (ADR
	// 26-12-15-359 §4), plain values only. Like FileOverrides, only a
	// person's request writes them: a re-snapshot replaces Env and never
	// these, a plain reset keeps them, and a variant does not inherit its
	// parent's. A sandbox is given Env with these over it by name
	// (EffectiveEnv). nil and empty mean the same: none set.
	EnvOverrides map[string]string `gorm:"column:env_overrides;type:text;serializer:json" json:"envOverrides,omitempty" doc:"Environment variables a person set. Each wins by name over the bundle's env, and survives a bundle refresh and a plain reset."`
	// PersonSet records that a person set the bundle this config reads, which
	// a later fetch has no caller to ask about (ADR 26-12-14-049 §5): it is
	// never read from the server's daemon or pulled with its logins, and the
	// registry is dialed only where a person's address may be.
	PersonSet bool `gorm:"column:person_set;not null;default:false" json:"-"`
	// BoundSecrets is not a column: the store counts the config's secret
	// bindings into it on every read (store.withBoundSecrets), so a client can
	// tell a harness that runs with no credentials at all from one that has
	// them without a request per harness.
	BoundSecrets int       `gorm:"column:bound_secrets;->;-:migration" json:"boundSecrets" doc:"How many of the harness's environment variables have a project secret bound. Zero means every discobox on it starts its harness signed out."`
	CreatedAt    time.Time `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt    time.Time `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`

	Project   *Project  `gorm:"foreignKey:ProjectID" json:"-"`
	Sandboxes []Sandbox `gorm:"foreignKey:HarnessConfigID" json:"-"`
}

// InheritBundle deliberately excludes all identity and personal state. Commands
// are already resolved against the parent's convention (including shell).
// Whether a person named the bundle goes with the bundle.
func (a *HarnessConfig) InheritBundle(parent *HarnessConfig) {
	a.Bundle, a.BundleDigest, a.ManifestDigest = parent.Bundle, parent.BundleDigest, parent.ManifestDigest
	a.PersonSet = parent.PersonSet
	a.RunCommand, a.RelaunchCommand = parent.RunCommand, parent.RelaunchCommand
	a.Files, a.Secrets, a.Env = parent.Files, parent.Secrets, parent.Env
	a.Volumes, a.AdditionalGroups = parent.Volumes, parent.AdditionalGroups
	a.Credentials, a.ImageEgressHosts = parent.Credentials, parent.ImageEgressHosts
	a.Presentation, a.Providers = parent.Presentation, parent.Providers
	a.SignInOptional = parent.SignInOptional
	a.HookEvents = parent.HookEvents
	a.ImageUsageRoutes = parent.ImageUsageRoutes
}

// EffectiveEnv is the environment a sandbox on the config is given: the
// bundle's Env with the person's EnvOverrides over it by name. It is a new
// map, or nil when neither holds anything.
//
// An override that names a variable the box runs on, or one the bundle now
// declares for a credential, is left out (ADR 26-12-15-359 §4). The write
// refused both, but a refresh can declare a credential, and a release can
// reserve a runtime variable, after the value was stored; a plain value must
// never be delivered in either.
func (a *HarnessConfig) EffectiveEnv() map[string]string {
	if len(a.Env) == 0 && len(a.EnvOverrides) == 0 {
		return nil
	}
	env := make(map[string]string, len(a.Env)+len(a.EnvOverrides))
	maps.Copy(env, a.Env)
	for name, value := range a.EnvOverrides {
		if _, credential := a.CredentialVariable(name); credential || sandboxconfig.RuntimeEnvVar(name) {
			continue
		}
		env[name] = value
	}
	return env
}

// CredentialVariable returns the variable the config's bundle declares for
// a credential — a secret, or a provider's variable — that name is, or is a
// numbered account of (harnesscred.CredentialVariable).
func (a *HarnessConfig) CredentialVariable(name string) (string, bool) {
	declared := make([]string, 0, len(a.Secrets))
	for _, secret := range a.Secrets {
		declared = append(declared, secret.Name)
	}
	for _, provider := range a.Providers {
		declared = append(declared, provider.EnvName)
	}
	return harnesscred.CredentialVariable(name, declared)
}

// SignInCovers reports whether a sign-in at envName covers name, by
// harnesscred.SignInCovers over the variables the config declares. Nothing
// else may save a credential for a variable a sign-in covers.
func (a *HarnessConfig) SignInCovers(envName, name string) bool {
	declared := make([]harnesscred.Variable, 0, len(a.Secrets))
	for _, secret := range a.Secrets {
		declared = append(declared, harnesscred.Variable{Name: secret.Name, OneOf: secret.OneOfGroup})
	}
	return harnesscred.SignInCovers(declared, envName, name)
}

// CredentialDeclaration is the credential documents a box on the config
// resolves: the bundle's, or for a config the move has not reached yet, its
// save-back's, which it still delivers SavedFiles beside (ADR 26-12-18-506
// §3). A credential document delivered with no declaration would be written
// as a literal file.
func (a *HarnessConfig) CredentialDeclaration() harnesscred.Declaration {
	switch {
	case a.Credentials != nil:
		return *a.Credentials
	case a.SavedSaveBack != nil:
		return harnesscred.Declaration{CredentialFiles: a.SavedSaveBack.CredentialFiles, CredentialSettings: a.SavedSaveBack.CredentialSettings}
	}
	return harnesscred.Declaration{}
}

// TakeSavedData moves what save-back saved into what the config keeps now
// (ADR 26-12-18-506 §3), in memory, and reports whether anything was taken.
// Each saved file whose path FileOverrides lacks joins them, and one a
// person's own file already shadows is dropped; a config not yet split
// (FileOverrides nil) keeps its saved files, since the split has to come
// first. The saved secrets stay bound as they are, so their list is simply
// emptied. A config no server of this release has snapshotted takes its
// save-back's credential documents. What is left in SavedFiles and
// SavedSecretIDs is what the caller's write leaves in their columns.
func (a *HarnessConfig) TakeSavedData() bool {
	taken := len(a.SavedSecretIDs) > 0
	a.SavedSecretIDs = nil
	if a.FileOverrides != nil && a.SavedFiles != nil {
		for _, file := range a.SavedFiles {
			if !slices.ContainsFunc(a.FileOverrides, func(own HarnessConfigFile) bool { return own.Path == file.Path }) {
				a.FileOverrides = append(a.FileOverrides, file)
			}
		}
		a.SavedFiles = nil
		taken = true
	}
	if a.Credentials == nil && a.SavedSaveBack != nil {
		declared := a.CredentialDeclaration()
		a.Credentials = &declared
		taken = true
	}
	return taken
}

func (HarnessConfig) TableName() string { return "harness_configs" }

func (a *HarnessConfig) BeforeCreate(_ *gorm.DB) error {
	if a.ID == "" {
		var err error
		a.ID, err = id.New(id.PrefixHarnessConfig)
		if err != nil {
			return err
		}
	}
	return nil
}

// HarnessHookEvent is one hook event a harness's wiring publishes: the name
// its harness publishes it under, and Claude Code's name for it where there is
// one (ADR 0146). A wait matches a hook by either.
type HarnessHookEvent struct {
	Name          string `json:"name" doc:"The event's name, as the harness publishes it"`
	CanonicalName string `json:"canonicalName,omitempty" doc:"Claude Code's name for the event, absent when it has none"`
}

// HarnessConfigFile is a file to write into a harness's home directory when the
// harness is installed.
type HarnessConfigFile struct {
	Path       string `json:"path" doc:"File path relative to the harness's home directory"`
	Content    string `json:"content" doc:"File content to write"`
	CreateOnly bool   `json:"createOnly,omitempty" doc:"Only create this file if it does not already exist"`
}

// HarnessConfigSecret declares an environment variable the harness expects, and
// whether the harness needs it to be signed in. It is shown, never enforced: a
// box with nothing bound starts the harness signed out (ADR 26-11-02-152 §1).
type HarnessConfigSecret struct {
	Name     string `json:"name" doc:"Environment variable name the harness expects to be set" pattern:"^[A-Za-z_][A-Za-z0-9_]*$"`
	Required bool   `json:"required,omitempty" doc:"Whether the harness needs this secret to be signed in; nothing is refused without it, and a box with none starts the harness signed out"`
	// OneOfGroup ties a required secret to a set of alternatives: required secrets
	// sharing a group are one need, met by any member.
	OneOfGroup string `json:"oneOfGroup,omitempty" doc:"Groups a required secret with alternatives; the need is met when any member of the group is present"`
	// Delivery says how the sandbox hands the credential to the harness. Empty
	// exports Name into the harness's environment; "file" withholds that export
	// because the harness reads the credential from an installed file instead.
	// See harness.SecretDeliveryFile for why withholding it matters.
	Delivery string `json:"delivery,omitempty" doc:"How the credential reaches the harness: env exports the variable named by name, file withholds it because the harness reads the credential from a file the harness config installs" enum:"env,file"`
	// RejectionScope names the requests that answer for the credential
	// (ADR 26-10-13-595): only what an upstream makes of one of them is taken
	// as a fact about it. Empty is every request.
	RejectionScope []HarnessSecretRejectionRule `json:"rejectionScope,omitempty" doc:"Requests whose refusal or acceptance says whether the credential is alive; empty is every request"`
	// Routes are where the harness itself sends the credential, declared by
	// the image and never by a caller. Save-back writes them onto the secret
	// it creates for it (ADR 26-10-02-924).
	Routes []SecretRoute `json:"routes,omitempty" doc:"Where the harness itself sends this credential, declared by its image"`
}

// HarnessSecretRejectionRule is one host of a harness secret's rejection scope,
// and the paths on it. See harness.RejectionRule.
type HarnessSecretRejectionRule struct {
	Host  string   `json:"host" doc:"Host that answers for the credential, with the hosts beneath it"`
	Paths []string `json:"paths,omitempty" doc:"Path prefixes on a segment boundary; empty is every path on the host"`
	// Statuses are those besides 401 that refuse the credential on a request
	// the rule covers (ADR 26-12-01-379 §1). A config stored before them reads
	// as a 401 alone, which is also what its image declared then.
	Statuses []int `json:"statuses,omitempty" doc:"Statuses besides 401 that mean the upstream refused the credential on a request this rule covers; empty is a 401 alone"`
}

// GitSource describes a Git source to materialize into a sandbox.
type GitSource struct {
	Kind     string `json:"kind" doc:"Source kind. Currently only git is supported." enum:"git"`
	Delivery string `json:"delivery,omitempty" doc:"How the source reaches the sandbox, decided by the server and recorded at create. cache is every source created now. A client delivers it into a Git namespace of the pool's cache for the source's remote, and the sandbox clones it from the pool; the sandbox waits in the awaiting_source phase until the delivery is reported complete. clone and push are how earlier discoboxes were delivered and keep their meaning for them. clone means the sandbox fetched it from url, or from localDirectory through its pool. push means the client pushed it into a repository the pool made for that sandbox." enum:"clone,push,cache"`
	// CacheKey names the pool cache a cache-delivered source is delivered
	// into (ADR 26-10-10-545 §2). It is recorded rather than derived again by
	// each stage that needs it, and it is the server's: whatever a client
	// sends is replaced at create.
	CacheKey       *string `json:"cacheKey,omitempty" doc:"The pool's Git cache this source is delivered into, set by the server for a cache-delivered source. It is the source's remote, normalized to host and path, or a key for the client's own directory when the source has no remote. Sources that share it share one object store on a pool, so a delivery sends only what the pool has not been sent before."`
	Slug           *string `json:"slug,omitempty" doc:"Stable URL-safe source slug used to address the source as a sandbox Git repository"`
	URL            *string `json:"url,omitempty" doc:"Remote Git source URL" format:"uri"`
	LocalDirectory *string `json:"localDirectory,omitempty" doc:"Absolute local Git repository directory accessible to the pool"`
	// NoLocalRepository is a fact about the client's filesystem, not a claim
	// about what this server can reach: the directory the source came from is
	// in no repository, so there is nothing there to clone whatever the
	// provider could see. Delivery stays the server's decision; this is one of
	// its inputs.
	NoLocalRepository bool `json:"noLocalRepository,omitempty" doc:"Whether localDirectory holds no Git repository at all, so nothing can be cloned from it however reachable it is. The client resolved this source from a repository of its own and can only deliver it by push. localDirectory still records the directory the source came from."`
	// NoLocalCommits is the same kind of fact for a repository that exists and
	// has no commits: `git init` and nothing since. A clone of it yields
	// nothing, and the empty base commit the source was resolved against lives
	// only in objects the client wrote, so this source is a push too
	// (ADR 0083). It is deliberately not NoLocalRepository, which additionally
	// means the commits are gone forever with the repository built for that one
	// run; these are in the user's own repository and stay there.
	NoLocalCommits bool `json:"noLocalCommits,omitempty" doc:"Whether the repository at localDirectory has no commits, so a clone of it yields nothing and the base commit this source was resolved against exists only as objects the client holds. The client can only deliver it by push, and can still deliver it later."`
	// NoLocalGitDirectory is the third fact of the kind: the repository has no
	// Git directory in place at localDirectory/.git. A linked worktree or a
	// submodule checkout puts a file there naming one elsewhere, and a
	// clone-delivered source's origin is exactly that directory (ADR 0093), so
	// there is nothing a sandbox can be bound to. Its commits stay in the user's
	// repository, as NoLocalCommits' do.
	NoLocalGitDirectory bool `json:"noLocalGitDirectory,omitempty" doc:"Whether localDirectory has no Git directory of its own at localDirectory/.git — a linked worktree or submodule checkout, whose .git is a file naming a Git directory elsewhere — so there is nothing at that path a sandbox's origin can be bound to. The client can only deliver it by push, and can still deliver it later."`
	// UpstreamURL is a local source's remote as its client reported it: the
	// remote its checked-out branch tracks, else origin, else its only
	// remote. A cache-delivered source has it as origin in the sandbox and is
	// keyed by it on the pool (ADR 26-10-10-545 §§2, 6); a source delivered
	// before that has it as a remote named upstream.
	UpstreamURL *string                  `json:"upstreamUrl,omitempty" doc:"Network URL of a local source's remote on the client. It is the remote its checked-out branch tracks, else origin, else its only remote. A cache-delivered source has it as the sandbox's origin remote, and it names the pool cache the source is delivered into. A source delivered before that has it as a remote named upstream."`
	SSH         *sandboxconfig.SourceSSH `json:"ssh,omitempty" doc:"Public SSH endpoint and known host keys for this remote."`
	// DefaultBranch is the branch the source's remote's HEAD names, as the
	// client last knew it: a local checkout's own origin/HEAD, or what the
	// remote answered for a remote-URL source. The sandbox's origin/HEAD
	// names it, as a clone's would (ADR 26-10-10-545 §6).
	DefaultBranch *string               `json:"defaultBranch,omitempty" doc:"The branch the source's remote's HEAD names, as the client last knew it. A cache-delivered source's checkout has origin/HEAD name it, as a clone of the remote would, when that branch was delivered."`
	Checkout      *GitSourceCheckout    `json:"checkout,omitempty" doc:"Immutable checkout target and optional user-facing ref identity"`
	Workspace     *GitSourceWorkspace   `json:"workspace,omitempty" doc:"Workspace materialization mode for this source"`
	Destination   *GitSourceDestination `json:"destination,omitempty" doc:"Sandbox destination paths for this source"`
	// Purpose is what the source is in the sandbox for (ADR 26-10-14-294 §2).
	// Empty is GitSourcePurposeWork, which is every source created before it,
	// so their manifests fingerprint as they did.
	Purpose string `json:"purpose,omitempty" doc:"What the source is in the sandbox for. work, the default, is a source being worked on. skills is a repository whose skills the sandbox links into the harness's skill directories on its first launch, from the directories skillsSources names; it is never the primary source." enum:"work,skills"`
}

// GitSourcePurposeWork and GitSourcePurposeSkills are GitSource.Purpose's
// values (ADR 26-10-14-294 §2). Work is every source a sandbox is worked on
// in, and what an absent purpose means. Skills is a repository whose skills
// the sandbox links into the harness's skill directories, and that is never
// the primary source.
const (
	GitSourcePurposeWork   = "work"
	GitSourcePurposeSkills = "skills"
)

// IsSkills reports whether the source is a skills source.
func (s *GitSource) IsSkills() bool {
	return s != nil && s.Purpose == GitSourcePurposeSkills
}

// Root returns the normalized identity of the source repository, independent of
// the checked out ref: the absolute local repository root for local sources, and
// the canonical remote URL for remote ones. Sandboxes are grouped by this value
// so a caller sitting in a Git repository can list the sandboxes that run
// against it.
func (s *GitSource) Root() string {
	if s == nil {
		return ""
	}
	if s.LocalDirectory != nil {
		if root := strings.TrimSpace(*s.LocalDirectory); root != "" {
			return root
		}
	}
	if s.URL != nil {
		return strings.TrimSpace(*s.URL)
	}
	return ""
}

// GitSourceCheckout identifies the immutable checkout and user-facing ref.
type GitSourceCheckout struct {
	Commit  *string `json:"commit,omitempty" doc:"Immutable commit SHA to materialize"`
	RefName *string `json:"refName,omitempty" doc:"User-facing branch, tag, or ref name to recreate in the sandbox"`
	RefType *string `json:"refType,omitempty" doc:"User-facing ref type, such as branch, tag, or commit"`
}

// GitSourceWorkspace describes clean or dirty workspace materialization.
type GitSourceWorkspace struct {
	Mode        string  `json:"mode,omitempty" doc:"Whether to materialize a clean checkout or restore dirty workspace changes" enum:"clean,dirty"`
	SnapshotRef *string `json:"snapshotRef,omitempty" doc:"Discobox-owned hidden Git ref containing dirty workspace snapshot data"`
	BaseCommit  *string `json:"baseCommit,omitempty" doc:"Commit to checkout before applying dirty workspace snapshot changes"`
}

// GitSourceDestination describes where a source is placed inside the sandbox.
type GitSourceDestination struct {
	Directory        *string `json:"directory,omitempty" doc:"Directory where this source should be placed inside the sandbox"`
	WorkingDirectory *string `json:"workingDirectory,omitempty" doc:"Working directory inside the sandbox for this source"`
}

// SourceCodeReferences maps sandbox destination directories to Git sources.
type SourceCodeReferences map[string]GitSource

// SkillsSource is one directory of a skills source whose skills the sandbox
// links in (ADR 26-10-14-294 §3). Source is the SourceCodeReferences key, and
// a sandbox's skills sources are a list because the references are a map: the
// list is what carries the order the client named them in.
type SkillsSource struct {
	Source    string `json:"source" doc:"The sourceCodeReferences key of the skills source"`
	Directory string `json:"directory" doc:"The directory inside the source's repository that holds the skills, or . for the root"`
}

// Origin is the client host a sandbox was created from.
//
// It is client-declared provenance, recorded verbatim and never used to
// materialize source. It names no directory: where a sandbox belongs on its
// client is its origin key, derived from the host and the primary source
// (SandboxOriginKey, ADR 0111).
type Origin struct {
	HostID   string `json:"hostId" doc:"Stable generated identity of the client host, unique per user per machine"`
	Hostname string `json:"hostname,omitempty" doc:"Client hostname, for display only. Not stable and not unique."`
	User     string `json:"user,omitempty" doc:"Client OS username, for display only"`
}

// SandboxOriginKey is where a sandbox belongs on the client that created it
// (ADR 0111): its origin host and its primary source's root, or the host alone
// when it has no source. It is empty for a sandbox created without an origin.
// Clients derive the same value to filter listings, which is why both sides go
// through originkey.For.
func SandboxOriginKey(origin *Origin, source *GitSource) string {
	if origin == nil {
		return ""
	}
	return originkey.For(origin.HostID, source.Root())
}

// PoolManifest is the pool spec, embedded anonymously in Pool on the same terms
// as SandboxManifest (ADR 0017 §11): the fields the pool's host is built from,
// separated from everything the host reports back.
type PoolManifest struct {
	// ProxyIntent is sealed whole-object outbound intent; never serialized publicly.
	ProxyIntent []byte `gorm:"column:proxy_intent;type:bytea" json:"-"`
	// PersonSetProxy records that a person set the outbound proxy above
	// (ADR 26-12-14-049 §5).
	PersonSetProxy bool `gorm:"column:person_set_proxy;not null;default:false" json:"-"`
	ProxyBootstrap bool `gorm:"column:proxy_bootstrap;not null;default:false" json:"-"`

	Name               string `gorm:"column:name;not null;type:text;uniqueIndex:idx_pool_project_name,priority:2" json:"name" doc:"Pool display name" maxLength:"200"`
	ProviderInstanceID string `gorm:"column:provider_instance_id;not null;type:text;index" json:"providerInstanceId" doc:"Backing sandbox provider instance ID. Immutable after create."`
	// The pool's size. A provider that sizes one VM per pool sizes that VM
	// from CPU and memory, and its boxes share the VM; on any other provider
	// that acts on them they are each box's default size, which a box's own
	// overrides (ADR 26-11-23-445 §3); on a provider that runs each pool in
	// a machine of its own they also size that machine where its own fields
	// are unset (ADR 26-11-29-024 §1). A provider declares which it acts on
	// (ProviderDefinition.SizeFields), and the pool service refuses the rest.
	// Zero is unset.
	CPUVCPUs     float64 `gorm:"column:cpu_vcpus;not null;default:0" json:"cpuVcpus" doc:"On a provider that sizes one VM per pool, that VM's vCPUs; on any other provider that acts on it, each discobox's default vCPUs, and on one that runs each pool in a machine of its own, that machine's where poolMachineCpuVcpus is unset. Zero is unset."`
	MemoryBytes  int64   `gorm:"column:memory_bytes;not null;default:0" json:"memoryBytes" doc:"On a provider that sizes one VM per pool, that VM's memory in bytes; on any other provider that acts on it, each discobox's default memory, and on one that runs each pool in a machine of its own, that machine's where poolMachineMemoryBytes is unset. Zero is unset."`
	StorageBytes int64   `gorm:"column:storage_bytes;not null;default:0" json:"storageBytes" doc:"Storage for the pool in bytes. Only a provider that acts on it accepts it, and none does today; zero is unset."`
	// PoolMachineCPUVCPUs and PoolMachineMemoryBytes size the pool's own
	// machine, on a provider that runs each pool in a machine of its own (a
	// disco-vm provider): the one that runs its agent, proxy and caches, and
	// no box (ADR 26-11-23-445 §8). They are no box's default. A provider
	// declares them (ProviderDefinition.SizeFields) where its driver sizes a
	// machine. They reach the machine only when it is next made: a running
	// one is never replaced to resize it, and PoolMachineSize is the size it
	// was made at. Zero is unset: the pool's own CPUVCPUs/MemoryBytes, else
	// the driver's default (ADR 26-11-29-024 §1; AskedPoolMachineSize).
	PoolMachineCPUVCPUs    float64 `gorm:"column:pool_machine_cpu_vcpus;not null;default:0" json:"poolMachineCpuVcpus,omitempty" doc:"vCPUs for the pool's own machine, which runs its agent, proxy and caches; no discobox's size. Applied when the machine is next made. Zero is the pool's own cpuVcpus where it has one, else the provider's default."`
	PoolMachineMemoryBytes int64   `gorm:"column:pool_machine_memory_bytes;not null;default:0" json:"poolMachineMemoryBytes,omitempty" doc:"Memory in bytes for the pool's own machine, which runs its agent, proxy and caches; no discobox's size. Applied when the machine is next made. Zero is the pool's own memoryBytes where it has one, else the provider's default."`
	// DisableAgentEndpointTLS has the pool reach its sandboxes' agents over
	// plain HTTP rather than TLS its CA issues (ADR 26-10-29-481 §3). It is
	// off for a pool made now, and an upgrade turned it on for every pool made
	// before, whose sandboxes were made with plain HTTP. It is in the manifest:
	// the pool's agent is told it in its bootstrap, so a change places the
	// pool's host again.
	DisableAgentEndpointTLS bool `gorm:"column:disable_agent_endpoint_tls;not null;default:false" json:"disableAgentEndpointTls" doc:"Reach the pool's sandboxes' agents over plain HTTP instead of TLS the pool's CA issues. Off for a pool made now; on for every pool made before TLS was the default. A change reaches a sandbox when its box is next made - a VM sandbox at its next start, a container when it is replaced."`
	// Profiling has the pool's agent, proxy and BuildKit mediator each serve
	// Go's pprof endpoints on the pool's loopback, which an admin fetches
	// through the pool's agent (ADR 26-11-24-418 §§2–3). It is in the
	// manifest for DisableAgentEndpointTLS's reason: the agent is told it in
	// its bootstrap, so a change places the pool's host again. A pool made
	// before the column has it off.
	Profiling bool `gorm:"column:profiling;not null;default:false" json:"profiling" doc:"Whether the pool's agent, proxy and BuildKit mediator each serve Go's pprof profiles on the pool's own loopback, which an admin fetches through the pool's agent. Off unless set."`
	// SandboxOS is the operating system the pool's sandboxes run, which the
	// pool names when it is created and never changes (ADR 26-11-11-963 §1):
	// linux by default, darwin only where the provider's driver boots it. The
	// provider writes it into the pool's bootstrap (but for linux, which an
	// agent given none declares), and its agent declares it, with its own
	// architecture, as the platform the pool hosts; a report of another OS is
	// not recorded (recordPoolPlatform). Empty is a
	// pool made before pools named one: it hosts linux, and its platform is
	// still whatever its agent declares.
	SandboxOS string `gorm:"column:sandbox_os;not null;type:text;default:''" json:"sandboxOs,omitempty" enum:"linux,darwin" doc:"The operating system the pool's sandboxes run: linux, or darwin on a VM driver that boots macOS. Named when the pool is created and immutable. Absent on a pool made before pools named one, which hosts linux."`
}

// PoolMachineSize is the size a pool's own machine was made at (ADR
// 26-11-23-445 §8): whole vCPUs and bytes, as the machine's driver is asked.
// A zero field is the driver's default.
type PoolMachineSize struct {
	CPUs        int   `json:"cpus,omitempty"`
	MemoryBytes int64 `json:"memoryBytes,omitempty"`
}

// AskedPoolMachineSize is the size the pool asks its own machine be made
// at, resolved per field (ADR 26-11-29-024 §1): the pool machine's own
// field where set, else the pool's size (CPUVCPUs, MemoryBytes) where set,
// else zero, the driver's default. Its vCPUs are rounded up to a whole one
// after resolving, as a box's are (ADR 26-11-23-445 §§5, 8), and its memory
// is as it is. It means something only on a provider that declares the
// pool-machine size fields (ADR 26-11-29-024 §2): only such a provider makes a
// pool machine, and the pool's read carries it only there
// (Pool.PoolMachineAskedSize).
func (m PoolManifest) AskedPoolMachineSize() PoolMachineSize {
	var size PoolMachineSize
	cpus := m.PoolMachineCPUVCPUs
	if cpus <= 0 {
		cpus = m.CPUVCPUs
	}
	if cpus > 0 {
		size.CPUs = int(math.Ceil(cpus))
	}
	memory := m.PoolMachineMemoryBytes
	if memory <= 0 {
		memory = m.MemoryBytes
	}
	if memory > 0 {
		size.MemoryBytes = memory
	}
	return size
}

// PoolHostCredential is a credential of its provider's that a pool's host
// holds, as the pool shows it: never its secret.
type PoolHostCredential struct {
	// Key is how the host authenticates its engine: PoolHostKeyIssued,
	// PoolHostKeyInMachine, PoolHostKeySentinel, or PoolHostKeyProvider (an
	// older server's). Empty is none.
	Key string `json:"key,omitempty" enum:"issued,in-machine,sentinel,provider"`
	// Scope is what the key reaches, as the driver says (account, org,
	// project); empty where it cannot tell.
	Scope string `json:"scope,omitempty"`
	// KeyID is the driver's ID for an issued key.
	KeyID     string     `json:"keyId,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	// MachineToken is the host also carrying a credential its driver gives
	// every machine that is not isolated (boxd's in-VM token: on a member
	// key's machine it acts on the org as the key's owner, and on an org
	// key's shared machine it reaches every shared machine of the org). discobox
	// sets no expiry on it and never renews or revokes it.
	MachineToken bool `json:"machineToken,omitempty"`
}

const (
	// PoolHostKeyIssued is a key the provider's driver issued for the pool,
	// which expires and is renewed and revoked by discobox.
	PoolHostKeyIssued = "issued"
	// PoolHostKeyProvider is the provider's own key, which an older server
	// delivered where its configuration opted in (deliverProviderKey, gone
	// with ADR 26-11-11-080 §9): the pool's next reconcile takes it off.
	PoolHostKeyProvider = "provider"
	// PoolHostKeyInMachine is a host that authenticates as itself with a
	// credential its driver gives the machine (boxd's in-machine token on a
	// member key, ADR 26-11-11-080 §9, ADR 26-12-23-322 §1): nothing of the
	// provider's is placed on it.
	PoolHostKeyInMachine = "in-machine"
	// PoolHostKeySentinel is a host that holds a sentinel for the provider's
	// key, which the pool's proxy swaps for the key where the driver sends
	// it (ADR 26-11-11-080 §9): the key is never on the host's disk.
	PoolHostKeySentinel = "sentinel"
)

// PoolHostMemoryPressure is the server's machine critically short of memory
// while a pool's VM runs on it (ADR 26-12-02-595): the latest figures, and
// since when.
type PoolHostMemoryPressure struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// Pool is the user-visible sharing boundary sandboxes are scheduled into,
// and its own runtime host (ADR-0006).
//
// Sandboxes in the same pool share a cache volume, the pool's CPU and memory,
// and a weaker isolation boundary (same kernel/host); cross-tenant or mutually
// untrusted work belongs in different pools. A pool binds to exactly one
// provider instance at create time, immutably: the provider instance is
// backend identity (type, credentials, connection config), while everything
// about capacity and sharing lives here.
//
// One host per pool is an invariant: the pool row carries the runtime
// lifecycle directly — registration identity, scheduling flags, reported
// capacity, heartbeat, and provider runtime state. Recovery replaces the
// runtime in place under the same pool identity; pool-local state survives in
// named volumes.
type Pool struct {
	Bootstrap               RawJSON               `gorm:"column:bootstrap;type:text" json:"-"`
	OutboundProbes          RawJSON               `gorm:"column:outbound_probes;type:text" json:"-"`
	RuntimeOutbound         pooloutbound.Resolved `gorm:"-" json:"-"`
	OutboundRestartRequired bool                  `gorm:"column:outbound_restart_required;not null;default:false" json:"-"`
	Outbound                pooloutbound.Resolved `gorm:"-" json:"-"`
	Proxy                   *pooloutbound.Intent  `gorm:"-" json:"proxy,omitempty"`
	OutboundStatus          *PoolOutboundStatus   `gorm:"-" json:"outbound,omitempty"`
	OutboundAppliedRevision string                `gorm:"column:outbound_applied_revision;type:text;not null;default:''" json:"-"`

	ID           string `gorm:"primaryKey;type:text" json:"id" doc:"Stable pool ID"`
	ProjectID    string `gorm:"column:project_id;not null;type:text;uniqueIndex:idx_pool_project_name,priority:1" json:"projectId" doc:"Project ID"`
	PoolManifest `gorm:"embedded"`
	// Egress is the pool's level of its discoboxes' egress policy
	// (ADR 26-10-01-032). It is not in the manifest: a policy change converges
	// at the proxy and must not rebuild the pool host.
	Egress egress.Policy `gorm:"column:egress;type:text;serializer:json" json:"egress" doc:"The pool's egress policy level"`

	// Runtime host state, reported by the pool agent and the provider.
	//
	// Platform is the one platform the pool hosts (ADR 0145 §1), declared by
	// its agent at registration and on every status report. It is empty until
	// the agent first declares it.
	Platform platform.Platform `gorm:"column:platform;not null;type:text;default:''" json:"platform,omitzero" doc:"The one platform the pool hosts, as os/arch, declared by its agent. Empty until the agent first reports."`
	// ImageKind is the kind of image the pool runs (ADR 26-10-09-106 §4):
	// OCI for a Docker pool, a VM driver's for a vm pool. Its agent
	// declares it beside the platform; an agent from before kinds declares
	// none and runs OCI images, which is what is recorded for it. Empty until
	// the agent first reports.
	ImageKind platform.ImageKind `gorm:"column:image_kind;not null;type:text;default:''" json:"imageKind,omitzero" doc:"The kind of image the pool runs: oci, or vm/<driver> for VM images of that driver. Declared by its agent; empty until the agent first reports."`
	// SentinelGrants is whether the pool's agent holds a sentinel to grants
	// (ADR 26-11-03-329 §3), declared on every status report. A pool whose
	// agent has not declared it is sent each sentinel's first grant as route
	// lists, as before grants: an addition is not in effect there, and no
	// delivery it would refuse whole is sent.
	SentinelGrants bool `gorm:"column:sentinel_grants;not null;default:false" json:"-"`
	// SentinelGenerations is whether the pool's agent takes each sentinel's
	// value generation (Secret.ValueGeneration) and drops a value its proxy
	// holds of another (#1022), declared on every status report. A pool whose
	// agent has not declared it is sent none: its decoder refuses a field it
	// does not know.
	SentinelGenerations bool `gorm:"column:sentinel_generations;not null;default:false" json:"-"`
	// SecretMetadata is whether the pool's agent takes each secret-bound
	// variable's recorded scopes and plan (ADR 26-12-03-730), declared on
	// every status report. A pool whose agent has not declared it is sent
	// none: its decoder refuses a field it does not know.
	SecretMetadata bool `gorm:"column:secret_metadata;not null;default:false" json:"-"`
	// SignIns is whether the pool's agent takes what the secret metadata says
	// of a sign-in (sandboxconfig.SecretSignIn, ADR 26-12-15-359 §5), declared
	// on every status report. A pool whose agent has not declared it is sent
	// the metadata without: its decoder refuses a field it does not know.
	SignIns bool `gorm:"column:sign_ins;not null;default:false" json:"-"`
	// SentinelBodyPlaces is whether the pool's agent takes a sentinel route's
	// body block and its proxy swaps a sentinel at the places it names
	// (#1012), declared on every status report. A pool whose agent has not
	// declared it is sent no route with one: its decoder refuses a field it
	// does not know, and it swaps nothing in a body, so leaving such a route
	// out only narrows what its lists allow.
	SentinelBodyPlaces bool `gorm:"column:sentinel_body_places;not null;default:false" json:"-"`
	// SourceDefaultBranch is whether the pool's agent takes a git source's
	// defaultBranch, and hands it to the sandbox for its origin/HEAD (#245),
	// declared on every status report. A pool whose agent has not declared
	// it is sent none: its decoder refuses a field it does not know.
	SourceDefaultBranch bool `gorm:"column:source_default_branch;not null;default:false" json:"-"`
	// SourceSSH is whether the pool's agent takes a git source's ssh block
	// (its alias and the client's known host keys, ADR 26-12-12-398 §3),
	// declared on every status report. A pool whose agent has not declared
	// it is sent none: its decoder refuses a field it does not know. It is
	// read when a sandbox is created, so a change of it resends nothing.
	SourceSSH bool `gorm:"column:source_ssh;not null;default:false" json:"-"`
	// SentinelSSH is whether the pool's agent takes a sandbox's SSH
	// identities and a sentinel route's ssh block (ADR 26-12-12-398 §§4-5),
	// declared on every status report. A pool whose agent has not declared it
	// is sent neither: its decoder refuses a field it does not know, and its
	// proxy authenticates with no key, so leaving them out only narrows. They
	// ride with the sentinels, so a change of it sends them again
	// (store.AgentDeclarations.sentinelShapeChanged).
	SentinelSSH bool `gorm:"column:sentinel_ssh;not null;default:false" json:"-"`
	// PoolSyncListAge is whether the pool's agent takes a pool-sync's
	// knownPoolsAgeMs (#1643), declared on every status report. A pool whose
	// agent has not declared it is sent the bare set: its decoder refuses a
	// field it does not know.
	PoolSyncListAge bool `gorm:"column:pool_sync_list_age;not null;default:false" json:"-"`
	// UsageRoutes is whether the pool's agent takes a sandbox's usage routes
	// and its proxy reads each model response's tokens on them (ADR
	// 26-12-01-953 §3), declared on every status report. A pool whose agent
	// has not declared it is sent none: its decoder refuses a field it does
	// not know.
	UsageRoutes bool `gorm:"column:usage_routes;not null;default:false" json:"-"`
	// DestinationRules is whether the pool's agent takes a limit on the
	// addresses its proxy connects to (ADR 26-12-14-049 §6), declared on
	// every status report. A pool whose agent has not declared it takes no
	// sandbox that must be held to one.
	DestinationRules bool `gorm:"column:destination_rules;not null;default:false" json:"-"`
	// SentinelWebSocket is whether the pool's agent takes a sentinel route's
	// WebSocket block and its proxy swaps a sentinel at the message places it
	// names (ADR 26-11-06-442), declared on every status report. A pool whose
	// agent has not declared it is sent no route with one: its decoder
	// refuses a field it does not know, and it swaps nothing in a message, so
	// leaving such a route out only narrows what its lists allow.
	SentinelWebSocket bool `gorm:"column:sentinel_web_socket;not null;default:false" json:"-"`
	// SentinelFormPlaces is whether the pool's agent takes a sentinel route's
	// form places (a body block's form:NAME, #1577) and its proxy swaps a
	// sentinel at the form fields they name, declared on every status
	// report. A pool whose agent has not declared it is sent its body routes
	// without them: it would hold a route naming one as one it cannot read,
	// dropping it or, blocked, refusing the list it is in, and it swaps
	// nothing in a form, so leaving form places out only narrows.
	SentinelFormPlaces bool `gorm:"column:sentinel_form_places;not null;default:false" json:"-"`
	// SentinelGrantMarks is whether the pool's agent takes each sentinel
	// grant's binding and revision, and reports a granted credential as
	// delivered only once its proxy holds that binding at that revision (ADR
	// 26-12-04-514 §2), declared on every status report. A pool whose agent
	// has not declared it is sent grants without them: its decoder refuses a
	// field it does not know.
	SentinelGrantMarks bool `gorm:"column:sentinel_grant_marks;not null;default:false" json:"-"`
	// SentinelGit is whether the pool's agent takes a sentinel route's Git
	// block and its proxy matches it against Git's smart-HTTP requests (ADR
	// 26-12-21-520 §1), declared on every status report. A pool whose agent
	// has not declared it is sent no route with one: its decoder refuses a
	// field it does not know, and leaving such a route out only narrows what
	// its lists allow.
	SentinelGit bool `gorm:"column:sentinel_git;not null;default:false" json:"-"`
	// SentinelStrictMethods reports support for readable POST overrides.
	SentinelStrictMethods bool `gorm:"column:sentinel_strict_methods;not null;default:false" json:"-"`
	// WakeStarts is whether the pool's agent takes a scheduled wake's start
	// with the wake's time (wakeAt) and tells the sandbox it boots or thaws
	// which wake the start was for (ADR 26-12-05-903 §1), declared on every
	// status report. A pool whose agent has not declared it is sent its wake
	// starts without the time, which its decoder would refuse, and its
	// sandboxes judge a wake due by their own clock alone, as before.
	WakeStarts  bool   `gorm:"column:wake_starts;not null;default:false" json:"-"`
	PublicKey   string `gorm:"column:public_key;type:text" json:"publicKey,omitempty" doc:"Pool agent public key"`
	KeyType     string `gorm:"column:key_type;type:text;default:'ed25519'" json:"keyType,omitempty" doc:"Pool agent key type"`
	Ready       bool   `gorm:"column:ready;not null;default:false" json:"ready" doc:"Whether the pool host is alive and healthy"`
	Schedulable bool   `gorm:"column:schedulable;not null;default:false" json:"schedulable" doc:"Whether the pool accepts new sandboxes"`
	// HealthConditions is what the agent checked of its own host as of its
	// last report, one typed condition per check (ADR 26-11-26-003): `disk`
	// (a hold) and `host` (a failure the reconciler repairs, ADR
	// 26-12-01-798 §5). The agent derives Schedulable from them; the server
	// never does. Each heartbeat rewrites them. Stored ones outlive an agent
	// that stops reporting, so they are read only on a ready pool in
	// service: placement's heldUnschedulable, and services.PoolToAPI, which
	// masks them as it masks Schedulable. The repair reads HostFailure.
	HealthConditions      []poolhealth.Condition `gorm:"column:health_conditions;type:text;serializer:json" json:"healthConditions,omitempty" doc:"What the pool's agent checked of its own host as of its last report"`
	Degraded              bool                   `gorm:"column:degraded;not null;default:false" json:"degraded" doc:"Whether the pool should be used only as fallback capacity"`
	AvailableCPUVCPUs     float64                `gorm:"column:available_cpu_vcpus;not null;default:0" json:"availableCpuVcpus" doc:"Agent-reported available CPU capacity in vCPUs"`
	AvailableMemoryBytes  int64                  `gorm:"column:available_memory_bytes;not null;default:0" json:"availableMemoryBytes" doc:"Agent-reported available memory capacity in bytes"`
	AvailableStorageBytes int64                  `gorm:"column:available_storage_bytes;not null;default:0" json:"availableStorageBytes" doc:"Agent-reported available storage capacity in bytes"`
	Conditions            RawJSON                `gorm:"column:conditions;type:text" json:"conditions,omitempty" doc:"Agent-reported diagnostic details, including the sandboxEdge credential verdict. What the agent checked of its host is healthConditions"`
	// ProvisionProgress is what the provider driver is doing to bring this host
	// up, for a client whose sandbox is waiting for a pool to take it. Unlike
	// Conditions it is not agent-reported: the phases it names — fetching a VM
	// image, booting the machine, pulling the pool's image — all happen
	// before there is an agent to report anything.
	ProvisionProgress   RawJSON    `gorm:"column:provision_progress;type:text" json:"provisionProgress,omitempty" doc:"Latest provisioning progress reported by the provider driver, such as a VM image fetch or an image pull in flight"`
	ProvisionProgressAt *time.Time `gorm:"column:provision_progress_at" json:"provisionProgressAt,omitempty" doc:"When ProvisionProgress was observed" format:"date-time"`
	// Resources is what this pool is consuming, reported by its agent every
	// resource-report interval (ADR 0071, resource accounting). It is the pool's own totals plus its
	// disk, and it is telemetry rather than a scheduling input: what placement
	// reads is the Available* fields above.
	//
	// Overhead — the load that is not any sandbox — is `cpu.vcpus` here minus
	// the sum of the sandboxes' own, and is derived by whoever reads it rather
	// than stored, so it can never disagree with its operands.
	Resources           RawJSON    `gorm:"column:resources;type:text" json:"resources,omitempty" doc:"Latest pool-wide CPU, memory and disk consumption reported by the pool agent. Telemetry, not a scheduling input."`
	ResourcesReportedAt *time.Time `gorm:"column:resources_reported_at" json:"resourcesReportedAt,omitempty" doc:"When Resources was reported" format:"date-time"`
	RuntimeState        RawJSON    `gorm:"column:runtime_state;type:text" json:"-" doc:"Internal provider runtime state; may contain boot material and must not be serialized"`
	// HostCredential is the provider credential the pool's host holds, which
	// its provider writes when it places one (ADR 26-10-23-551 §4, 0126's
	// Consequence): a pool whose host can reach the provider's account says
	// so, and how far. Nil is a host that holds none.
	HostCredential *PoolHostCredential `gorm:"column:host_credential;type:text;serializer:json" json:"hostCredential,omitempty" doc:"The provider credential the pool's host holds, and what it reaches. Absent when it holds none."`
	// PoolMachineSize is the size the pool's own machine was made at, which
	// its provider writes with its record of the machine (ADR 26-11-23-445
	// §8), so a size asked since shows as waiting rather than in force. Nil
	// is no machine of its own, or one made at its driver's default.
	PoolMachineSize *PoolMachineSize `gorm:"column:pool_machine_size;type:text;serializer:json" json:"poolMachineSize,omitempty" doc:"The size the pool's own machine was made at. Absent where it has none, or one made at the provider's default."`
	// LastRestart is the last repair that stopped the host the pool's boxes
	// run in (ADR 26-12-02-200 §2), written by the pool reconciler through
	// Store.RecordPoolRestart alone. The next such repair replaces it and
	// nothing else clears it: it is history, not the pool's state.
	LastRestart *PoolRestart `gorm:"column:last_restart;type:text;serializer:json" json:"lastRestart,omitempty" doc:"The last restart of the pool's host that stopped its boxes. Kept until the next one."`
	// ApplyFailure is the run of reconcile passes that kept the pool's box
	// as it was because what moved in it did not apply (ADR 26-12-08-241
	// §1), written by the pool reconciler alone, with the write its pass
	// ends with. A pass that settles without keeping the box clears it.
	ApplyFailure *PoolApplyFailure `gorm:"column:apply_failure;type:text;serializer:json" json:"applyFailure,omitempty" doc:"The in-place update of the pool's box that has failed on every reconcile since it began: the pool keeps running what it last provisioned. Absent once one applies."`
	// HostMemoryPressure is the server's own machine being critically short
	// of memory, on a pool whose provider runs its VM on that machine
	// (ADR 26-12-02-595 §2). The server's host memory watch is its only
	// writer (store.RecordHostMemoryPressure). The writers that save the
	// whole row (EnrollPool, UpdatePoolStatus) read it under a row lock in
	// the same transaction, as they do for every other telemetry column, so
	// they write back what is there. Nil is no warning.
	HostMemoryPressure *PoolHostMemoryPressure `gorm:"column:host_memory_pressure;type:text;serializer:json" json:"hostMemoryPressure,omitempty" doc:"The machine running the pool's VM, which is the server's own, is critically short of memory. Absent when it is not, and on a pool whose VM runs elsewhere."`
	ResourceLifecycle  `gorm:"embedded"`
	RegisteredAt       *time.Time `gorm:"column:registered_at" json:"registeredAt,omitempty" doc:"Registration timestamp" format:"date-time"`
	LastSeenAt         *time.Time `gorm:"column:last_seen_at;index" json:"lastSeenAt,omitempty" doc:"Last heartbeat timestamp" format:"date-time"`

	// PoolMachineAskedSize is AskedPoolMachineSize, on the pool's read alone
	// and only where its provider declares the pool-machine size fields, so
	// a client compares it with PoolMachineSize without resolving the rule
	// itself (ADR 26-11-29-024 §3). Never stored: the pool service sets it
	// on each read (Service.readPoolMachine). An empty one is a pool asking
	// its driver's default; nil is a provider that makes no pool machine.
	PoolMachineAskedSize *PoolMachineSize `gorm:"-" json:"poolMachineAskedSize,omitempty" doc:"The size the pool asks of its own machine. Absent where its provider makes no machine of its own for it."`

	// Startup invalidates health without discarding identity or the last report.
	HealthCheckStartedAt *time.Time `gorm:"column:health_check_started_at" json:"-"`
	// Only a status heartbeat stamps this; registration only stamps LastSeenAt.
	StatusReportedAt *time.Time `gorm:"column:status_reported_at" json:"-"`
	// When the runtime reconciler last settled an attempt, independent of telemetry.
	ReconciledAt *time.Time `gorm:"column:reconciled_at" json:"-"`

	RevokedAt *time.Time `gorm:"column:revoked_at;index" json:"revokedAt,omitempty" doc:"Revocation timestamp" format:"date-time"`
	CreatedAt time.Time  `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time  `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`

	Project          *Project                 `gorm:"foreignKey:ProjectID" json:"-"`
	ProviderInstance *SandboxProviderInstance `gorm:"foreignKey:ProviderInstanceID" json:"providerInstance,omitempty" doc:"Backing sandbox provider instance"`
	Sandboxes        []Sandbox                `gorm:"foreignKey:PoolID" json:"-"`
}

func (Pool) TableName() string { return "pools" }

// PoolRestart is a repair that stopped the host a pool's boxes run in
// (ADR 26-12-02-200 §2): when it began, why, and the boxes it stopped.
type PoolRestart struct {
	At time.Time `json:"at" doc:"When the restart began" format:"date-time"`
	// Reason is the reconciler's reason for repairing, then the provider's
	// cause for stopping the host.
	Reason string `json:"reason" doc:"Why the pool's host was restarted"`
	// SandboxIDs are the pool's boxes that read starting, running, stopping
	// or suspended when it began.
	SandboxIDs []string `json:"sandboxIds" doc:"The discoboxes the restart stopped"`
}

// PoolApplyFailure is a run of reconcile passes that each kept the pool's
// box as it was, because what moved in it (its bundles, its placement, its
// builder's routing) did not apply (ADR 26-12-08-241 §1).
type PoolApplyFailure struct {
	// Since is when the first pass of the run kept the box.
	Since time.Time `json:"since" doc:"When the first reconcile that kept the pool's box began failing" format:"date-time"`
	// Failures is how many passes in a row kept it.
	Failures int `json:"failures" doc:"How many reconciles in a row kept the pool's box"`
	// Reason is the latest pass's, as its provider reported it, bounded
	// (PoolApplyFailureReasonMax).
	Reason string `json:"reason" doc:"Why the latest reconcile kept the pool's box"`
	// HostSince is, while the latest pass's failure is the host's own (its
	// filesystem refused the box's own tree, sandbox.ErrPoolHostFilesystem),
	// when the passes began failing so: the first of the run's latest
	// stretch of such passes. Nil while the latest is not the host's. A
	// host failure (Pool.HostFailure) is measured from it, never from Since:
	// a run that failed otherwise for a day and then on the host has not
	// failed on the host for a day (ADR 26-12-08-241 §4).
	HostSince *time.Time `json:"hostSince,omitempty" doc:"While the latest failure is the pool host's own (a filesystem in its box refused the box's own files), since when the failures have been. Such a pool is repaired."`
	// RepairedAt is when the reconciler last repaired the pool while the
	// run stood. A host failure's repair bound runs from it, so repairs over
	// one come no closer than the bound (§4).
	RepairedAt *time.Time `json:"repairedAt,omitempty" doc:"When the pool was last repaired while this failure stood" format:"date-time"`
}

// PoolApplyFailureReasonMax bounds a PoolApplyFailure's reason, in bytes: a
// failed apply's error carries the tail of what its command wrote.
const PoolApplyFailureReasonMax = 2000

// SandboxPoolRestart is a pool restart that stopped this sandbox
// (ADR 26-12-02-200 §3, as amended): the pool's record's at, and as reason
// only the provider's cause (sandbox.HostStopped). The pool's reason
// carries the reconciler's, which is pool error text, and a sandbox's record
// reaches every box of its project that may call the API, through its read
// and the event stream, where pool errors are not sent (ADR 26-11-23-743 §2).
type SandboxPoolRestart struct {
	At     time.Time `json:"at" format:"date-time"`
	Reason string    `json:"reason"`
}

func (p *Pool) BeforeCreate(_ *gorm.DB) error {
	if p.ID == "" {
		var err error
		p.ID, err = id.New(id.PrefixPool)
		if err != nil {
			return err
		}
	}
	p.SetDefaults(DesiredStatePresent, PoolStatePending)
	if p.RegisteredAt == nil && !p.Ready && p.State == PoolStatePending && len(p.Bootstrap) == 0 {
		now := time.Now().UTC()
		data, err := json.Marshal(NewPoolBootstrap(p.Generation, now))
		if err != nil {
			return err
		}
		p.Bootstrap = data
	}
	if p.KeyType == "" {
		p.KeyType = "ed25519"
	}
	return nil
}

// EverCreated reports whether the pool's runtime completed its initial create
// and registered at least once. Such pools are stateful (they own runtime
// volumes and assigned sandboxes), so a failed reconcile must be driven back
// to health rather than latched to a terminal failure. Only a pool whose
// runtime never registered may fail terminally.
func (p *Pool) EverCreated() bool {
	return p != nil && p.RegisteredAt != nil
}

// SandboxManifest is the sandbox spec: everything the container is built from.
// It is embedded anonymously in Sandbox, so it is flat in the database and flat
// on the wire — the split is a statement about ownership, not a nesting change
// (ADR 0017 §11).
//
// Membership has one test: **does changing this field require rebuilding the
// container?** Everything here answers yes, which is what makes the fingerprint
// over this struct a sound drift check. Fields that answer no — Name,
// Description, Origin, the derived index columns, and every
// observed or runtime field — belong on Sandbox instead.
//
// Model, ModelServiceTier, ModelReasoningLevel, and Prompt are here because
// they are handed to the runtime at create and baked into the container the
// harness launches from, so a change to any of them only takes effect on a
// rebuild. That they read as session parameters rather than infrastructure does
// not change where they are consumed.
//
// Adding a field here puts it in the fingerprint automatically. That is the
// entire reason the struct exists: a hand-maintained list of spec fields rots
// silently, and the symptom is a container that stops being rebuilt for a
// change that should rebuild it.
type SandboxManifest struct {
	HarnessConfigID     *string  `gorm:"column:harness_config_id;type:text;index" json:"harnessConfigId,omitempty" doc:"Harness config ID"`
	Model               *string  `gorm:"column:model;type:text" json:"model,omitempty" doc:"Model the harness should use"`
	ModelServiceTier    *string  `gorm:"column:model_service_tier;type:text" json:"modelServiceTier,omitempty" doc:"Model service tier the harness should use"`
	ModelReasoningLevel *string  `gorm:"column:model_reasoning_level;type:text" json:"modelReasoningLevel,omitempty" doc:"Model reasoning level the harness should use"`
	Prompt              []string `gorm:"column:prompt;type:text;serializer:json" json:"prompt,omitempty" doc:"Prompt the harness should run, passed as argv to preserve the caller's exact tokens"`
	// Image and ImageDigest are the runnable harness image a sandbox from
	// before bundles ran, kept until it is pinned to its bundles
	// (sandboxes.Service.PinUndeliveredSandboxes), which clears them: they are
	// in the fingerprint such a sandbox's container was built with, so the
	// pool keeps that container until then. Nothing pins a sandbox to an
	// image any more (ADR 26-10-16-423 §10, ADR 26-11-01-122).
	Image       string `gorm:"column:image;type:text" json:"image,omitempty" doc:"The runnable harness image a discobox from before bundles runs, until it is pinned to its bundles"`
	ImageDigest string `gorm:"column:image_digest;not null;type:text;default:''" json:"imageDigest,omitempty" doc:"Digest of the runnable harness image a discobox from before bundles runs, until it is pinned to its bundles"`
	// The bundles a box applies (ADR 26-10-16-423 §§7, 13): its harness
	// config's, and the platform its server's release names, each pinned by
	// digest — at create, by an upgrade or a repair, and for a stopped sandbox
	// when what they were taken from moves — and are what the pool lets the
	// box fetch. Omitted when empty, which keeps the fingerprint of a sandbox
	// from before bundles what it was.
	Bundle       string `gorm:"column:bundle;not null;type:text;default:''" json:"bundle,omitempty" doc:"Harness bundle this sandbox is pinned to"`
	BundleDigest string `gorm:"column:bundle_digest;not null;type:text;default:''" json:"bundleDigest,omitempty" doc:"Manifest digest of the harness bundle this sandbox is pinned to"`
	// HarnessManifestDigest is the harness config's ManifestDigest the
	// sandbox was pinned with: the manifest its container is built with,
	// composed from the harness bundle's labels on the platform's layer. It is
	// in both fingerprints, so a platform-layer edit, which moves no bundle
	// digest, rebuilds the container as a moved harness bundle does.
	HarnessManifestDigest string `gorm:"column:harness_manifest_digest;not null;type:text;default:''" json:"harnessManifestDigest,omitempty" doc:"Digest of the composed harness manifest this sandbox's container is built with"`
	PlatformBundle        string `gorm:"column:platform_bundle;not null;type:text;default:''" json:"platformBundle,omitempty" doc:"Platform bundle this sandbox is pinned to"`
	PlatformBundleDigest  string `gorm:"column:platform_bundle_digest;not null;type:text;default:''" json:"platformBundleDigest,omitempty" doc:"Manifest digest of the platform bundle this sandbox is pinned to"`
	// Bundles is the ordered list of bundles a sandbox pinned since ADR
	// 26-10-24-953 applies (§1): the platform, then its harness's when it has
	// one, the order the server composes them in and the box applies them in.
	// Such a sandbox leaves Bundle and PlatformBundle empty; one pinned before
	// keeps them, and has none here, so its fingerprint is what it was. Read
	// and write them through PlatformPin, HarnessPin, BundlePins and SetPins,
	// never by form. Omitted when empty.
	Bundles []BundlePin `gorm:"column:bundles;type:text;serializer:json" json:"bundles,omitempty" doc:"Bundles this sandbox applies, in order"`
	// AgentBundle and AgentBundleDigest are the agent bundle this sandbox's
	// pool places it with (ADR 26-10-24-953 §2), pinned with the platform.
	// Neither fingerprint includes them: the agent is placed at every start,
	// and what it applies is the bundles.
	AgentBundle          string               `gorm:"column:agent_bundle;not null;type:text;default:''" json:"agentBundle,omitempty" doc:"Agent bundle this sandbox's pool places it with"`
	AgentBundleDigest    string               `gorm:"column:agent_bundle_digest;not null;type:text;default:''" json:"agentBundleDigest,omitempty" doc:"Manifest digest of the agent bundle this sandbox is pinned to"`
	Env                  map[string]string    `gorm:"column:env;type:text;serializer:json" json:"env,omitempty" doc:"Environment variables available to sandbox-agent terminals and execs by default"`
	Source               *GitSource           `gorm:"column:source;type:text;serializer:json" json:"source,omitempty" doc:"Primary Git source to materialize in the sandbox"`
	SourceCodeReferences SourceCodeReferences `gorm:"column:source_code_references;type:text;serializer:json" json:"sourceCodeReferences,omitempty" doc:"Additional Git sources to materialize in the sandbox"`
	UserName             *string              `gorm:"column:user_name;type:text" json:"userName,omitempty" doc:"Username to use inside the sandbox"`
	UserUID              *int                 `gorm:"column:user_uid" json:"userUid,omitempty" doc:"UID to use inside the sandbox"`
	UserGID              *int                 `gorm:"column:user_gid" json:"userGid,omitempty" doc:"Primary group ID to use inside the sandbox"`
	UserGroupName        *string              `gorm:"column:user_group_name;type:text" json:"userGroupName,omitempty" doc:"Primary group name to use inside the sandbox, resolved inside it"`
	UserAdditionalGroups []string             `gorm:"column:user_additional_groups;type:text;serializer:json" json:"userAdditionalGroups,omitempty" doc:"Supplementary groups, each a group name or a numeric GID"`
	HomeDirectory        *string              `gorm:"column:home_directory;type:text" json:"homeDirectory,omitempty" doc:"User home directory to use inside the sandbox"`
	GitUserName          *string              `gorm:"column:git_user_name;type:text" json:"gitUserName,omitempty" doc:"Value for git's user.name inside the sandbox"`
	GitUserEmail         *string              `gorm:"column:git_user_email;type:text" json:"gitUserEmail,omitempty" doc:"Value for git's user.email inside the sandbox"`
	// Skills ride the sandbox's bootstrap, so they are spec: fixed at create
	// and part of the fingerprint. Omitted when empty, which keeps the
	// fingerprint of every sandbox created without them what it was before
	// they existed (ADR 26-10-09-395 §2).
	//
	// They are kept in a row of their own, SandboxSkills, not in the
	// sandbox's: a sandbox's row is written many times a minute, and SQLite
	// rewrites all of a record that changes size, skills included
	// (ADR 26-12-02-624 §1). The store fills this field on a read of one
	// sandbox that has skills, and leaves it empty on a listing.
	Skills sandboxconfig.Skills `gorm:"-" json:"skills,omitempty" doc:"Skills installed into the harness's skill directories on the sandbox's first launch"`
	// SkillsSources are spec for the same reason, and omitted when empty for
	// the same reason (ADR 26-10-14-294 §2).
	SkillsSources []SkillsSource `gorm:"column:skills_sources;type:text;serializer:json" json:"skillsSources,omitempty" doc:"Directories of skills sources whose skills are linked into the harness's skill directories on the sandbox's first launch, in order"`
	// Features ride the bootstrap too, and are omitted when empty for the
	// same reason (ADR 26-10-16-423 §§4, 11).
	Features map[string]sandboxconfig.Feature `gorm:"column:features;type:text;serializer:json" json:"features,omitempty" doc:"The repository's features by name, as its settings.json set them at create; the sandbox provisions every one but those turned off"`
	// CPUVCPUs and MemoryBytes are the box's size as its create resolved it,
	// field by field: its own, else its pool's then, else zero, none (ADR
	// 26-11-23-445 §2). Its pool is sent them as they are, so a later change
	// to the pool's size reaches new boxes only. Spec, fixed at create, and
	// omitted when zero, which keeps the fingerprint of every sandbox created
	// without them what it was before they existed.
	//
	// Their columns are not the cpu_vcpus and memory_bytes ADR 0029 retired,
	// which an upgrade still drops (dropSandboxResourceRequestColumns): a
	// database from before it may hold requests there that were never a box
	// size.
	CPUVCPUs    float64 `gorm:"column:size_cpu_vcpus;not null;default:0" json:"cpuVcpus,omitempty" doc:"The vCPUs the sandbox was made with: its own, else its pool's at its create; zero is none"`
	MemoryBytes int64   `gorm:"column:size_memory_bytes;not null;default:0" json:"memoryBytes,omitempty" doc:"The memory in bytes the sandbox was made with: its own, else its pool's at its create; zero is none"`
}

// Fingerprint is the spec digest the runtime compares a container against
// (ADR 0017 §5). It is recorded as a container label at build time; a container
// whose label no longer matches was built from a different spec and is rebuilt.
//
// Canonical JSON of the manifest is the input, so the digest is stable across
// processes and changes exactly when a spec field changes.
//
// Sandbox secret assignments are intentionally not part of the fingerprint:
// they are sentinels injected at launch, not spec, and folding them in would
// rebuild the container whenever an assignment changes. The corollary is that
// a sandbox must never be launched before its assignments are readable —
// create commits them atomically with the sandbox row and the dirty mark
// (createSandboxIntent), and the reconciler fails rather than launching when
// it cannot read them.
func (m SandboxManifest) Fingerprint() string {
	m.AgentBundle, m.AgentBundleDigest = "", ""
	encoded, err := json.Marshal(m.fingerprinted())
	if err != nil {
		// Marshaling a manifest cannot fail for the types it holds. If it ever
		// does, a fingerprint that matches nothing is the safe answer: it forces
		// a rebuild rather than silently accepting a stale container.
		return "unfingerprintable"
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// DeliveredFingerprint is the spec digest of a sandbox its pool delivers the
// platform to (ADR 26-10-16-423 §7, as amended): Fingerprint without the
// pins such a container is not built from. It runs the provider's sandbox
// base image and applies its bundles at every start, so a moved pin restarts
// it rather than rebuilding it, and it keeps its content store and what it
// provisioned (ADR 26-10-24-953 §1). What its container is built with is the
// composed harness manifest, whose digest stays in, so a manifest-layer edit
// rebuilds it. A sandbox pinned before that ADR keeps its harness bundle pin
// in, as it was, so a moved one rebuilds its container still: dropping it
// would rebuild every such container once. The image pair is left out too,
// which a sandbox from before bundles still carries until it is pinned to
// them.
//
// A field added to SandboxManifest is in it, as in Fingerprint, unless it is
// another pin a box applies at its start.
func (m SandboxManifest) DeliveredFingerprint() string {
	m.Image, m.ImageDigest = "", ""
	m.PlatformBundle, m.PlatformBundleDigest = "", ""
	m.Bundles = nil
	m.AgentBundle, m.AgentBundleDigest = "", ""
	encoded, err := json.Marshal(struct {
		Delivered fingerprintedManifest `json:"delivered"`
	}{m.fingerprinted()})
	if err != nil {
		return "unfingerprintable"
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// fingerprintedManifest is what a fingerprint digests: the manifest, with the
// harness mode it carried until configure was removed (ADR 26-11-02-152 §2)
// in the place it had. Every sandbox's mode was "run" once there was no other,
// and the digests are recorded on containers that outlive the field, so it
// stays in what is hashed — and at its old position, second — so that removing
// it rebuilds no container. encoding/json orders the outer fields before the
// embedded ones, and the outer harnessConfigId shadows the manifest's own.
type fingerprintedManifest struct {
	HarnessConfigID *string `json:"harnessConfigId,omitempty"`
	HarnessMode     string  `json:"harnessMode"`
	SandboxManifest
}

func (m SandboxManifest) fingerprinted() fingerprintedManifest {
	return fingerprintedManifest{HarnessConfigID: m.HarnessConfigID, HarnessMode: "run", SandboxManifest: m}
}

// BundlePin is a bundle by reference and the manifest digest it is pinned to
// (ADR 26-10-16-423 §§7, 13).
type BundlePin struct {
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
}

// Name is the name the asset API addresses the bundle by.
func (p BundlePin) Name() string { return BundleName(p.Reference) }

// BundleName is the name a bundle is addressed by: the last component of its
// reference's repository, so ghcr.io/discobox-ai/discobox-platform:v1 and a
// development build's discobox-platform:dev-<digest> are both
// discobox-platform.
// Empty for a reference that does not parse.
func BundleName(ref string) string {
	parsed, err := name.ParseReference(strings.TrimSpace(ref))
	if err != nil {
		return ""
	}
	return path.Base(parsed.Context().RepositoryStr())
}

// pinnedBefore reports a sandbox pinned before ADR 26-10-24-953, which keeps
// its pins in Bundle and PlatformBundle.
func (m SandboxManifest) pinnedBefore() bool {
	return len(m.Bundles) == 0 && (m.PlatformBundleDigest != "" || m.BundleDigest != "")
}

// PlatformPin is the platform bundle the sandbox applies, whichever form it
// is pinned in; zero when it is pinned to none.
func (m SandboxManifest) PlatformPin() BundlePin {
	if m.pinnedBefore() {
		return BundlePin{Reference: m.PlatformBundle, Digest: m.PlatformBundleDigest}
	}
	if len(m.Bundles) > 0 {
		return m.Bundles[0]
	}
	return BundlePin{}
}

// HarnessPin is the harness bundle the sandbox applies after the platform;
// zero for a sandbox on a harness with no bundle.
func (m SandboxManifest) HarnessPin() BundlePin {
	if m.pinnedBefore() {
		return BundlePin{Reference: m.Bundle, Digest: m.BundleDigest}
	}
	if len(m.Bundles) > 1 {
		return m.Bundles[1]
	}
	return BundlePin{}
}

// BundlePins is every bundle the sandbox applies, in order: what its pool is
// sent, and what keeps their blobs in the server's store.
func (m SandboxManifest) BundlePins() []BundlePin {
	var pins []BundlePin
	for _, pin := range []BundlePin{m.PlatformPin(), m.HarnessPin()} {
		if strings.TrimSpace(pin.Reference) != "" {
			pins = append(pins, pin)
		}
	}
	return pins
}

// AgentPin is the agent bundle the sandbox's pool places it with; zero when
// it is pinned to none.
func (m SandboxManifest) AgentPin() BundlePin {
	return BundlePin{Reference: m.AgentBundle, Digest: m.AgentBundleDigest}
}

// SetPins pins the sandbox to platform and then harness, a zero harness
// being none. A sandbox pinned before ADR 26-10-24-953 keeps its form, so its
// fingerprint changes only as its pins do; any other is pinned as the list.
// A harness with no platform — one re-pinned while the release's platform
// cannot be resolved, which no box can be delivered — is kept in the form
// from before the list too, since the list's first pin is the platform.
func (m *SandboxManifest) SetPins(platform, harness BundlePin) {
	if m.pinnedBefore() || (platform.Reference == "" && harness.Reference != "") {
		m.PlatformBundle, m.PlatformBundleDigest = platform.Reference, platform.Digest
		m.Bundle, m.BundleDigest = harness.Reference, harness.Digest
		return
	}
	m.Bundle, m.BundleDigest, m.PlatformBundle, m.PlatformBundleDigest = "", "", "", ""
	m.Bundles = nil
	if platform.Reference != "" {
		m.Bundles = append(m.Bundles, platform)
	}
	if harness.Reference != "" {
		m.Bundles = append(m.Bundles, harness)
	}
}

// SetAgentPin pins the sandbox to the agent bundle pin, and records that a
// server that saves nothing from a box pinned it.
func (s *Sandbox) SetAgentPin(pin BundlePin) {
	s.AgentBundle, s.AgentBundleDigest = pin.Reference, pin.Digest
	s.NoSaveBackAgentDigest = pin.Digest
}

// BuiltBeforeSaveBackRemoval reports a box whose agent pin no server that
// saves nothing from a box set: one built before the upgrade that removed
// save-back, or re-pinned since by an older server (ADR 26-12-18-506 §6).
// Its agent may still capture in the box and expects the save-back config.
// A sandbox pinned to no agent is not one: it predates the agent bundle,
// and PinUndeliveredSandboxes moves it whatever its project's policy.
func (s *Sandbox) BuiltBeforeSaveBackRemoval() bool {
	return s.AgentBundleDigest != "" && s.AgentBundleDigest != s.NoSaveBackAgentDigest
}

// AgentHonorsSignIns reports whether the sandbox's agent said, in the status
// it last reported, that it takes what its secret metadata says of a sign-in
// (ADR 26-12-15-359 §5). An agent that has not reported counts as one that
// does not. It decodes through a local struct, as primaryTerminalTitleAndMsg
// does, so a field this server does not know fails nothing.
func (s *Sandbox) AgentHonorsSignIns() bool {
	var status struct {
		SignIns bool `json:"signIns"`
	}
	return json.Unmarshal(s.AgentStatus, &status) == nil && status.SignIns
}

// SandboxHarnessChange is a proposed spec, kept separate until the pool has
// reserved the stopped runtime. It survives a server restart (ADR 26-10-24-650).
type SandboxHarnessChange struct {
	ID       string
	Manifest SandboxManifest
}

// Sandbox is the managed runtime/session unit.
const (
	// SandboxPinsStale records an available upgrade at rest. A transition
	// from live to stopped makes the upgrade check due.
	SandboxPinsStale      = "stale"
	SandboxPinsUpgradeDue = "due"
)

type Sandbox struct {
	// PinRefresh is internal admission metadata. It does not affect the spec
	// fingerprint, the runtime, or the computed availability of an upgrade.
	PinRefresh string `gorm:"not null;default:''" json:"-"`

	// UpgradeGeneration identifies a re-pin; prior success is recorded independently.
	UpgradeGeneration    int64 `gorm:"not null;default:0" json:"-"`
	LastSuccessfulCreate int64 `gorm:"not null;default:0" json:"-"`

	// ProvisioningEnded is that the sandbox's first create has ended: it was
	// ready, it failed, or it was archived or deleted before either. It is
	// never unset, so it tells a sandbox that waits for its source again,
	// after a repair or an unarchive, from one that waits for the first time.
	// Only store.EndSandboxProvisioning writes it.
	ProvisioningEnded bool `gorm:"not null;default:false" json:"-"`

	// NoSaveBackAgentDigest is the agent digest a server that saves nothing
	// from a box last pinned the sandbox to (SetAgentPin). It tells a box
	// built before save-back was removed from its pins (ADR 26-12-18-506 §6,
	// BuiltBeforeSaveBackRemoval). A row from before the column has none. An
	// older server in a rolling upgrade does not know the column, so a box it
	// pins keeps the digest it had, which then differs from the agent pin.
	// Outside SandboxManifest, so no fingerprint reads it.
	NoSaveBackAgentDigest string `gorm:"column:no_save_back_agent_digest;type:text;not null;default:''" json:"-"`

	PendingHarnessConfigID *string               `gorm:"type:text;index" json:"-"`
	PendingHarnessConfig   *HarnessConfig        `gorm:"foreignKey:PendingHarnessConfigID" json:"-"`
	HarnessChangeID        string                `gorm:"type:text;not null;default:''" json:"-"`
	PendingHarnessChange   *SandboxHarnessChange `gorm:"type:text;serializer:json" json:"-"`
	HarnessChangeError     string                `gorm:"type:text;not null;default:''" json:"-"`

	ID        string `gorm:"primaryKey;type:text" json:"id" doc:"Stable sandbox ID"`
	ProjectID string `gorm:"column:project_id;not null;type:text;uniqueIndex:idx_sandbox_project_name,priority:1;index:idx_sandbox_project_created,priority:1;index:idx_sandbox_pool_wake,priority:1" json:"projectId" doc:"Project ID"`
	// Warnings are what a create left out, on that create's answer alone.
	Warnings        []string `gorm:"-" json:"warnings,omitempty"`
	CreatedByUserID string   `gorm:"column:created_by_user_id;not null;type:text;index" json:"createdByUserId" doc:"Creating user ID"`
	// CreatedBySandboxID is the sandbox that created this one, when one did
	// (ADR 26-09-24-630 §1). The sandbox role delivers source only into a sandbox the
	// caller created; nothing else reads it for authority.
	CreatedBySandboxID *string `gorm:"column:created_by_sandbox_id;type:text;index" json:"createdBySandboxId,omitempty" doc:"Sandbox that created this one, when a sandbox did (ADR 26-09-24-630). Immutable after create."`
	// ParentSandboxID alone confers authority; the creator remains immutable.
	ParentSandboxID *string `gorm:"column:parent_sandbox_id;type:text;index" json:"parentSandboxId,omitempty" doc:"Sandbox leading this one (ADR 26-11-03-970)."`
	PoolID          string  `gorm:"column:pool_id;not null;type:text;index;index:idx_sandbox_pool_wake,priority:2" json:"poolId" doc:"Pool the sandbox is scheduled into. Resolved at create, immutable after."`
	// Platform is what the sandbox runs on (ADR 0145 §1): its pool's, which
	// its harness rules nothing out of (ADR 26-11-01-122). A sandbox created before its
	// pool's agent declared a platform, or before platforms were recorded, has
	// none until it is next placed, which gives it the pool's. It is outside SandboxManifest because it is not a spec that
	// can change: a sandbox's tree belongs to its platform, so it is placed only
	// on a pool of the same one, and is never moved off it.
	Platform platform.Platform `gorm:"column:platform;not null;type:text;default:''" json:"platform,omitzero" doc:"Platform the sandbox runs on, as os/arch: its pool's. Absent until its pool has declared one; immutable after."`
	Name     string            `gorm:"column:name;not null;type:text;uniqueIndex:idx_sandbox_project_name,priority:2" json:"name" doc:"Sandbox name, unique within its project" maxLength:"200"`
	// Description is a copy of the sandbox's description, which lives with its
	// tags in the meta file inside the sandbox (ADR 0136). Until the sandbox
	// first reports (MetaObservedAt nil) it holds the description the sandbox
	// was created with, which is what seeds that file.
	Description     *string `gorm:"type:text" json:"description,omitempty" doc:"The sandbox's description as it last reported it, or the one it was created with until it has"`
	SandboxManifest `gorm:"embedded"`
	// SkillNames are the names of the manifest's Skills, written when the
	// row is inserted and never after (skills are fixed at create).
	// Ordinary reads expose the names without the bodies. A manifest read
	// that requests skill bodies loads the SandboxSkills row when these
	// name any. Outside the manifest, so the names do not affect its fingerprint.
	SkillNames        []string `gorm:"column:skill_names;type:text;serializer:json" json:"skillNames,omitempty" doc:"Names of the skills the sandbox was created with"`
	ResourceLifecycle `gorm:"embedded"`
	// Egress is the discobox's own level of its egress policy
	// (ADR 26-10-01-032). It is not in the manifest, whose fingerprint rebuilds
	// the container: a policy change converges at the pool proxy.
	Egress egress.Policy `gorm:"column:egress;type:text;serializer:json" json:"egress" doc:"The discobox's own egress policy level"`
	// DiscoboxAPI lets the discobox call the discobox API through its pool,
	// in the sandbox role, on the discoboxes it leads (ADR 26-10-27-880 §9).
	// Like Egress it has its own setter (store.SetSandboxDiscoboxAPI) and is
	// never written by a whole-row save: a person changes it while the
	// reconciler holds a copy of the row.
	DiscoboxAPI bool `gorm:"column:discobox_api;not null;default:false" json:"discoboxApi,omitempty" doc:"The discobox may call the discobox API through its pool, acting only on the discoboxes it leads"`
	// Protected keeps the sandbox from being archived or purged, by anyone,
	// until a person clears it (ADR 26-12-21-993). Whoever may archive the
	// sandbox may set it; only a person clears it. Like DiscoboxAPI it has its
	// own setter (store.SetSandboxProtected) and is never written by a
	// whole-row save: a person clears it while the reconciler holds a copy of
	// the row.
	Protected bool `gorm:"column:protected;not null;default:false" json:"protected,omitempty" doc:"Neither an archive nor a purge reaches the sandbox until a person clears this"`
	// AttachedHarnessConfigIDs are the harness configs, beside its own, whose
	// credentials the discobox was given to run a second harness in it
	// (POST .../harness-secrets): their bindings apply to it, after its own
	// harness config's and before the project's (ADR 26-10-27-880 §2), so a
	// change to them reaches it. Written only by its own setter
	// (store.AttachSandboxHarnessConfig), never by a whole-row save.
	AttachedHarnessConfigIDs []string                        `gorm:"column:attached_harness_config_ids;type:text;serializer:json" json:"-"`
	SourceRoot               *string                         `gorm:"column:source_root;type:text;index" json:"sourceRoot,omitempty" doc:"Normalized repository identity of the primary source: local repository root path, or remote URL. Derived from Source; used to list the sandboxes belonging to a repository."`
	Origin                   *Origin                         `gorm:"column:origin;type:text;serializer:json" json:"origin,omitempty" doc:"Client host the sandbox was created from. Immutable after create."`
	SourceDeliveries         map[string]sourcecache.Delivery `gorm:"column:source_deliveries;type:text;serializer:json" json:"sourceDeliveries,omitempty"`
	SourceDeliveredAt        *time.Time                      `gorm:"column:source_delivered_at" json:"sourceDeliveredAt,omitempty" doc:"When the client reported its push complete for a push-delivered source. Empty while the sandbox is still awaiting it. The commit to check out is the source's Checkout.Commit, fixed at create." format:"date-time"`
	OriginKey                *string                         `gorm:"column:origin_key;type:text;index" json:"-" doc:"Where the sandbox belongs on the client that created it: SandboxOriginKey of its origin and primary source. Indexed; what listings filter on."`
	ProviderState            RawJSON                         `gorm:"column:provider_state;type:text" json:"providerState,omitempty" doc:"Non-secret provider state"`
	// RepairGeneration marks one generation as a repair (ADR 0035): when it
	// equals Generation, ensure tears the runtime down (provider Archive:
	// container and disposable state dropped, durable tree kept) before the
	// ordinary create rebuilds it. Naming exactly one generation is what makes
	// repair one-shot: retries within the generation re-run an idempotent
	// teardown, later generations never tear down again.
	//
	// "Retries within the generation" means the repair has not been observed
	// yet. Once ObservedGeneration reaches it the repair has landed, and the
	// ensures that still arrive on that generation are observation-driven --
	// which must not tear anything down.
	RepairGeneration int64 `gorm:"column:repair_generation;not null;default:0" json:"-" doc:"Generation whose ensure rebuilds from a teardown"`
	// WakeAt is the sandbox's one scheduled start: the wake its last confirmed
	// power-down carried, which the sandbox power reconcile sends a start at
	// (ADR 26-10-16-337 §6), and keeps until its pool takes that start (ADR
	// 26-11-15-829 §1). It is not desired state — a start the pool answered is
	// never sent again — and any power instruction from outside clears it. Null
	// is no wake.
	WakeAt *time.Time `gorm:"column:wake_at;index:idx_sandbox_pool_wake,priority:3" json:"-" doc:"When the sandbox asked to be started again after the power-down it asked for"`
	// WakeEpoch guards WakeAt against a power instruction from outside that
	// lands while the power reconcile is between reading the sandbox and
	// writing it. Every such instruction moves it, wake or no wake; the
	// reconcile's writes are conditional on the value it read.
	WakeEpoch int64 `gorm:"column:wake_epoch;not null;default:0" json:"-" doc:"Moved by every outside power instruction; guards WakeAt"`
	// StoppedBeforeRun is that the last outside power instruction on a sandbox
	// that has yet to run was a stop, so the create still converging it does
	// not start it (#2734). A stop writes it as it is admitted, and a start,
	// a restart or a repair clears it. The first create settling clears it
	// too, and so does an archive or a delete: the stop is of the create it
	// interrupted, and a sandbox taken back to waiting for its source later
	// is not held down by it. Only store.SetSandboxStoppedBeforeRunTx writes
	// it.
	StoppedBeforeRun bool `gorm:"column:stopped_before_run;not null;default:false" json:"-"`
	// PowerDown is the last power-down the sandbox asked for itself and the
	// runtime confirmed: why, and when. The power reconcile writes it with the
	// wake, on the same epoch; every outside power instruction clears it, and
	// so does the pool's report of the sandbox starting or running again, so
	// it is never the reason for a later stop. Read it through
	// CurrentPowerDown, which answers only while the sandbox is down.
	PowerDown               *SandboxPowerDown `gorm:"column:power_down;type:text;serializer:json" json:"-"`
	TeardownError           *string           `gorm:"column:teardown_error;type:text" json:"-"`
	TeardownErrorGeneration int64             `gorm:"column:teardown_error_generation;not null;default:0" json:"-"`
	// PoolWaitSince is when the create of PoolWaitGeneration first found its
	// pool, one that has served before, away (sandbox.PoolComingBack): the
	// start of the time the reconciler goes on retrying that create before it
	// settles it failed (#2281). Generation-keyed, so new intent starts a new
	// wait without clearing it; a create that lands clears it, so a lost
	// container rebuilt on the same generation starts its own. Only
	// store.RecordSandboxPoolWait writes them.
	PoolWaitSince      *time.Time `gorm:"column:pool_wait_since" json:"-"`
	PoolWaitGeneration int64      `gorm:"column:pool_wait_generation;not null;default:0" json:"-"`
	// StallGeneration, StalledSince and StallError are the create or
	// teardown of StallGeneration that the pool answered stalled: it lost
	// sight of the operation and does not know how it ended (ADR 26-12-12-853
	// §4). StalledSince is the first stalled answer in that generation, which
	// no later one moves, and StallError the latest one's message. A stall
	// settles nothing: the generation is left unobserved, or for an observed
	// generation's rebuild unsettled, and retried, until it has stalled for
	// stallSettleAfter. Only store.RecordSandboxStall writes them, and the
	// reconciler clears them (store.ClearSandboxStall) when a create lands or
	// it settles the generation. Read through CurrentStall, which answers
	// only while the row itself says the stall is current.
	StallGeneration int64      `gorm:"column:stall_generation;not null;default:0" json:"-"`
	StalledSince    *time.Time `gorm:"column:stalled_since" json:"-"`
	StallError      *string    `gorm:"column:stall_error;type:text" json:"-"`
	// StallEpoch counts the landings and settles that ended a stall clock
	// (store.ClearSandboxStall bumps it on each, stalled or not), so a stall
	// answered to a reconcile whose copy of the row predates one is not
	// recorded (store.RecordSandboxStall).
	StallEpoch int64 `gorm:"column:stall_epoch;not null;default:0" json:"-"`
	// PowerOperation is the power operation the sandbox's pool reports in
	// flight on it, or stalled (ADR 26-12-12-853 §5), and the three
	// PowerOperationReport columns its own report watermark, compared as the
	// runtime state's is (store.acceptSandboxStateReport) but apart from it,
	// since a delta can carry either list alone. Only
	// store.ApplySandboxStateReports writes them. Read it through
	// CurrentPowerOperation.
	PowerOperation           *SandboxPowerOperation `gorm:"column:power_operation;type:text;serializer:json" json:"-"`
	PowerOperationReportBoot string                 `gorm:"column:power_operation_report_boot;type:text;not null;default:''" json:"-"`
	PowerOperationReportSeq  int64                  `gorm:"column:power_operation_report_seq;not null;default:0" json:"-"`
	PowerOperationReportedAt *time.Time             `gorm:"column:power_operation_reported_at" json:"-"`
	// DeleteError is why the last attempt to remove a sandbox being deleted
	// failed, and DeleteErrorAt when it was made (ADR 26-12-05-146 §1). A purge
	// is never settled, so ErrorMessage stays empty while it retries; this is
	// what says why it has not finished. Only store.RecordSandboxDeleteError
	// writes them, and nothing clears them: a delete is terminal intent, and
	// the row goes once a removal succeeds.
	DeleteError   *string    `gorm:"column:delete_error;type:text" json:"-"`
	DeleteErrorAt *time.Time `gorm:"column:delete_error_at" json:"-"`
	// PoolRestart is the pool restart that stopped this sandbox, when one did
	// (ADR 26-12-02-200 §3). Store.RecordPoolRestart writes it, the next
	// restart replaces it, and the first state report after it that observes
	// the sandbox running clears it. It is a record, not a state: the
	// sandbox is stopped because its container is.
	PoolRestart *SandboxPoolRestart `gorm:"column:pool_restart;type:text;serializer:json" json:"-"`
	// AutomaticRepair is the last repair nobody typed: the one recorded when an
	// action found this sandbox failed with no container (ADR 26-10-12-711).
	// Its generation is what bounds automatic repair to one. A sandbox that
	// failed on that generation has had its repair, so a second is never
	// recorded for it, and any explicit intent moves the generation on. It stays after the repair lands, because landing clears the failure
	// that explains why the container was rebuilt, and is replaced by the next.
	AutomaticRepair *AutomaticRepair `gorm:"column:automatic_repair;type:text;serializer:json" json:"automaticRepair,omitempty" doc:"The last repair recorded automatically for this sandbox, when one has been"`
	SecretState     []byte           `gorm:"column:secret_state" json:"-"`
	LastActiveAt    *time.Time       `gorm:"column:last_active_at;index" json:"lastActiveAt,omitempty" doc:"Last observed activity timestamp" format:"date-time"`
	// RuntimeState is the power axis: what the container is doing, as observed
	// by the pool agent hosting it. Store.ApplySandboxStateReports is its only
	// writer, and Store.UpdateSandbox omits it so no other path can carry a
	// stale value back over an observation (ADR 0034 §2). Empty means no agent
	// has reported on this sandbox since it last ran: not yet, or not since it
	// was archived, whose next complete sync puts the state down
	// (ADR 26-10-29-316). Neither is the same as `stopped`.
	RuntimeState          string     `gorm:"column:runtime_state;not null;type:text;default:''" json:"runtimeState,omitempty" doc:"Observed power state, reported by the pool agent hosting the sandbox. Empty until one has reported, and again once an archived sandbox's pool has synced without it." enum:"starting,running,stopping,stopped,suspended"`
	RuntimeStateChangedAt *time.Time `gorm:"column:runtime_state_changed_at" json:"runtimeStateChangedAt,omitempty" doc:"When RuntimeState last changed to its current value" format:"date-time"`
	// StateReportedAt and StateReportSeq order the runtime's state reports
	// (ADR 0017 §10). A report older than what is already recorded is ignored,
	// so a delayed transition cannot overwrite a newer complete sync.
	StateReportedAt *time.Time `gorm:"column:state_reported_at" json:"stateReportedAt,omitempty" doc:"When the hosting pool agent last reported this sandbox's state" format:"date-time"`
	StateReportBoot string     `gorm:"column:state_report_boot;not null;type:text;default:''" json:"-" doc:"Boot ID of the pool agent that produced the recorded state report"`
	StateReportSeq  int64      `gorm:"column:state_report_seq;not null;default:0" json:"-" doc:"Sequence number of the recorded state report within its reporting agent's boot"`
	// AgentStatus and AgentStatusObservedAt are the sandbox-agent-computed git
	// status, harness session state, and connection counts pushed periodically
	// by the hosting pool-agent (ADR 0030) — a distinct channel from
	// StateReportedAt above, which is pool-agent's own observed container power
	// state (ADR 0017 §10).
	AgentProbeAt          *time.Time `gorm:"column:agent_probe_at" json:"-"`
	AgentUnreachable      *string    `gorm:"column:agent_unreachable;type:text" json:"-"`
	AgentStatus           RawJSON    `gorm:"column:agent_status;type:text" json:"agentStatus,omitempty" doc:"Latest sandbox-agent-reported git/session/connection status, pushed periodically by the hosting pool-agent"`
	AgentStatusObservedAt *time.Time `gorm:"column:agent_status_observed_at" json:"agentStatusObservedAt,omitempty" doc:"When AgentStatus was observed by sandbox-agent" format:"date-time"`
	// AgentStatusEarlierRun is that AgentStatus was sampled in an earlier run
	// of the sandbox: set when it leaves running, cleared by the next status.
	// A status from an earlier run asks for no power-down, so the control
	// plane sends only what the current run asked for (ADR 26-12-09-943 §3).
	AgentStatusEarlierRun bool `gorm:"column:agent_status_earlier_run;not null;default:false" json:"-"`
	// ProvisionProgress is work underway on a sandbox that has no state
	// transition to announce it — an image pull, above all (ADR 0039). It is an
	// observation like the two channels above, reported by the hosting
	// pool-agent, and it exists to be read by a client waiting to attach.
	//
	// It is transient by nature: a pull that finished is history, and the
	// record keeps only the last report rather than a series.
	ProvisionProgress   RawJSON    `gorm:"column:provision_progress;type:text" json:"provisionProgress,omitempty" doc:"Latest provisioning progress reported by the hosting pool-agent, such as an image pull in flight"`
	ProvisionProgressAt *time.Time `gorm:"column:provision_progress_at" json:"provisionProgressAt,omitempty" doc:"When ProvisionProgress was observed" format:"date-time"`
	// Resources is this sandbox's CPU, memory and disk consumption, computed by
	// the hosting pool agent and pushed on its own channel (ADR 0071, resource accounting) — a third
	// observation channel alongside AgentStatus above and RuntimeState.
	//
	// The rates in it are comparable with every other sandbox in the same pool
	// and only with those: one agent polls all of its own sandboxes on one tick
	// and differences them over that same window, while another pool's agent
	// ticks on its own schedule.
	Resources           RawJSON    `gorm:"column:resources;type:text" json:"resources,omitempty" doc:"Latest CPU, memory and disk consumption for this sandbox, computed by the hosting pool agent"`
	ResourcesObservedAt *time.Time `gorm:"column:resources_observed_at" json:"resourcesObservedAt,omitempty" doc:"When Resources was observed" format:"date-time"`
	// StartedFrom is what the sandbox's current container or machine was made
	// from — one of its pool's snapshots, by key, or the sandbox base image —
	// as the pool reported it on the state channel, stored in the API's
	// SandboxStartedFrom shape (ADR 26-11-17-316 §5). It is the pool's record,
	// never the box's word, and nothing decides anything from it. Empty until
	// the pool says; an observation that does not say leaves it as it was.
	StartedFrom RawJSON `gorm:"column:started_from;type:text" json:"startedFrom,omitempty" doc:"What the sandbox's current container or machine was made from, as its pool reported it"`
	// Tags are a copy of the sandbox's tags, which live with its description
	// in the meta file inside the sandbox (ADR 0136). The copy is what a
	// listing filters on and what a stopped sandbox is read as; the file is
	// what is true. Two paths write the copy — the status report, and a meta
	// write the sandbox has answered — and MetaObservedAt orders them: both are
	// stamped on the sandbox's own clock, and only a newer observation replaces
	// an older one, so a status poll read before a write cannot land after it
	// and undo it.
	Tags map[string]string `gorm:"column:tags;type:text;serializer:json" json:"tags,omitempty" doc:"The sandbox's tags as it last reported them"`
	// MetaName is a copy of the name in that same file (ADR 26-10-12-026):
	// what a person or the agent calls the sandbox, and what a listing shows
	// for it when set. It is not Name, the generated handle the sandbox was
	// created with, which a rename leaves alone. Nil on a sandbox nobody has
	// named, which is every row from before the column.
	MetaName       *string    `gorm:"column:meta_name;type:text" json:"metaName,omitempty" doc:"The name in the sandbox's meta as it last reported it"`
	MetaObservedAt *time.Time `gorm:"column:meta_observed_at" json:"metaObservedAt,omitempty" doc:"When the sandbox read or wrote MetaName, Description and Tags, on its own clock" format:"date-time"`
	// EventSeq is the Seq of the sandbox's latest SandboxEvent, which the next
	// change is compared with and retention always keeps (ADR 26-10-29-316
	// §§2, 4). Zero is a sandbox with no event yet. Only the store's event
	// recorder writes it, and UpdateSandbox omits it.
	EventSeq  int64     `gorm:"column:event_seq;not null;default:0;index" json:"-"`
	CreatedAt time.Time `gorm:"autoCreateTime;<-:create;index:idx_sandbox_project_created,priority:2" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`

	Project       *Project       `gorm:"foreignKey:ProjectID" json:"-"`
	CreatedBy     *User          `gorm:"-" json:"createdBy,omitempty" doc:"Creating user"`
	Pool          *Pool          `gorm:"foreignKey:PoolID" json:"pool,omitempty" doc:"Pool the sandbox is scheduled into"`
	HarnessConfig *HarnessConfig `gorm:"foreignKey:HarnessConfigID" json:"harnessConfig,omitempty" doc:"Harness config"`
}

func (Sandbox) TableName() string { return "sandboxes" }

// AutomaticRepair records one automatic repair of a sandbox
// (ADR 26-10-12-711 §4).
type AutomaticRepair struct {
	// Generation is the repair's own: the generation its intent recorded.
	Generation int64     `json:"generation" doc:"Generation the repair was recorded as"`
	StartedAt  time.Time `json:"startedAt" doc:"When the repair was recorded" format:"date-time"`
	// Trigger names the use that found the sandbox without a container, in
	// words a listing can show: "exec attach", "ssh", "start".
	Trigger string `json:"trigger" doc:"The use of the sandbox that triggered the repair"`
	// Failure is the failure the repair answers: what the sandbox had settled
	// on when it was used.
	Failure string `json:"failure,omitempty" doc:"The failure the repair answers"`
	// LandedAt is when the repair's rebuild converged, and is nil for one that
	// is still running or that failed. It is what tells a failure the repair
	// produced from one that came after it: the record outlives the repair,
	// and a sandbox can fail again on the same generation, when a container
	// lost later cannot be rebuilt.
	LandedAt *time.Time `json:"landedAt,omitempty" doc:"When the repair landed. Absent while it runs, and when it failed." format:"date-time"`
}

// Why a sandbox powered itself down: SandboxPowerDown.Reason, the runtime's
// sandbox.PowerDownReason values.
const (
	SandboxPowerDownIdle  = "idle"
	SandboxPowerDownSleep = "sleep"
	SandboxPowerDownExit  = "exit"
	// SandboxPowerDownBlocked is idle while waiting on a person
	// (ADR 26-12-02-054).
	SandboxPowerDownBlocked = "blocked"
)

// SandboxPowerDown is a power-down the sandbox asked for and the runtime
// confirmed: idle for its pool's idle timeout, asleep at an agent's request,
// its primary terminal's shell exited, or idle while waiting on a person.
type SandboxPowerDown struct {
	Reason string    `json:"reason" enum:"idle,sleep,exit,blocked"`
	At     time.Time `json:"at"`
}

// CurrentPowerDown is the power-down the sandbox is down from: its recorded
// one while it is present and stopping, stopped or suspended, and nil
// otherwise. The record is written just before the pool reports the stop, so
// a sandbox still read as running has not gone down yet.
func (s *Sandbox) CurrentPowerDown() *SandboxPowerDown {
	if s.PowerDown == nil || s.DesiredState != DesiredStatePresent {
		return nil
	}
	switch s.RuntimeState {
	case SandboxRuntimeStateStopping, SandboxRuntimeStateStopped, SandboxRuntimeStateSuspended:
		return s.PowerDown
	}
	return nil
}

// CurrentPoolRestart is the pool restart the sandbox is down from: its
// recorded one while it is present and stopping, stopped or suspended, and
// nil otherwise (ADR 26-12-02-200 §3). The record says why the sandbox
// stopped, so it is not reported of one a use is starting again, nor of one
// archived since, whose pool no longer reports on it; the record itself stays
// until a report observes the sandbox running.
func (s *Sandbox) CurrentPoolRestart() *SandboxPoolRestart {
	if s.PoolRestart == nil || s.DesiredState != DesiredStatePresent {
		return nil
	}
	switch s.RuntimeState {
	case SandboxRuntimeStateStopping, SandboxRuntimeStateStopped, SandboxRuntimeStateSuspended:
		return s.PoolRestart
	}
	return nil
}

// AutomaticRepairAllowed reports whether using this sandbox, found to have no
// container, may record an automatic repair: it is meant to exist, it has
// settled as failed, and that failure is not an automatic repair's own
// (ADR 26-10-12-711 §4). Whether it has no container is the pool's to say and
// is not read here.
func (s *Sandbox) AutomaticRepairAllowed() bool {
	if s.DesiredState != DesiredStatePresent || !s.Converged() {
		return false
	}
	if s.State != SandboxStateFailed && s.ErrorMessage == nil {
		return false
	}
	return !s.AutomaticRepairSpent()
}

// AutomaticRepairSpent reports whether the sandbox's current generation is an
// automatic repair that has not landed: one in flight, or one that failed. A
// repair that landed is spent on nothing — a failure after it is a new one,
// and gets its own.
func (s *Sandbox) AutomaticRepairSpent() bool {
	return s.AutomaticRepair != nil && s.AutomaticRepair.Generation == s.Generation && s.AutomaticRepair.LandedAt == nil
}

// AutomaticRepairLandedSince reports whether an automatic repair of the sandbox
// landed at or after t: the repair a use that began at t caused, or waited on.
func (s *Sandbox) AutomaticRepairLandedSince(t time.Time) bool {
	repair := s.AutomaticRepair
	return repair != nil && repair.LandedAt != nil && !repair.LandedAt.Before(t)
}

// Repairing reports whether a repair of this sandbox, typed or automatic, has
// been recorded and has not landed yet.
func (s *Sandbox) Repairing() bool {
	return s.DesiredState == DesiredStatePresent && s.RepairGeneration != 0 &&
		s.RepairGeneration == s.Generation && !s.Converged()
}

// DisplayState renders the small lifecycle vocabulary presented to API
// users: starting, running, stopping, stopped, suspended, repairing, archiving,
// archived, deleting, deleted, error.
//
// It is the one place the two state axes are combined, and it is what clients
// should read: existence is the reconciler's `State`, power is the pool agent's
// `RuntimeState`, and a caller asking "what is this sandbox doing" wants one
// answer composed from both (ADR 0034 §5).
//
// Existence is consulted first and wins, because a sandbox that is being
// archived or deleted is not described by whatever its container was last seen
// doing. A present, running sandbox can retain a reconcile failure as a
// warning (ADR 26-11-07-519); blocking provisioning still qualifies running. A sandbox event carries it (ADR 26-11-01-560 §2), so every client
// reads this one rule.
func (s *Sandbox) DisplayState() string {
	// A repair that has not landed answers before the failure it is repairing:
	// recording it cleared the error, the row still reads `failed` until the
	// reconciler writes, and "error" would name the thing being fixed
	// (ADR 26-10-12-711 §8).
	if s.Repairing() {
		return "repairing"
	}
	// An archive or a purge that has not finished answers before the state it
	// is tearing down, as a repair does: one the pool has not taken yet is left
	// unsettled with nothing recorded while the engine retries it (#1043,
	// #928), so a sandbox archived or purged from `failed` still reads that
	// state, and "error" would name the thing being torn down.
	if !s.Converged() && s.ErrorMessage == nil {
		switch {
		case s.DesiredState == DesiredStateDeleted && s.State != SandboxStateDeleted:
			return "deleting"
		case s.DesiredState == DesiredStateArchived && s.State != SandboxStateArchived:
			return "archiving"
		}
	}
	if s.ErrorMessage != nil || s.State == SandboxStateFailed {
		if s.DesiredState == DesiredStatePresent && s.RuntimeState == SandboxRuntimeStateRunning {
			return s.runningDisplayState()
		}
		return "error"
	}
	if s.DesiredState == DesiredStateDeleted && s.State != SandboxStateDeleted {
		return "deleting"
	}
	if s.DesiredState == DesiredStateArchived && s.State != SandboxStateArchived {
		return "archiving"
	}
	switch s.State {
	case SandboxStatePending, SandboxStateAwaitingSource:
		// Both are a sandbox on its way up for the first time, whatever its
		// container is doing: the agent may already have reported `running`
		// while the reconciler is still finishing the create, and the sandbox
		// the caller asked for is not ready until both are true.
		//
		// Awaiting-source is parked rather than working, but from the caller's
		// side it is the same "not ready yet", and the client that owes it a
		// push is the one that already knows.
		return "starting"
	case SandboxStateReady:
		if s.RuntimeState == "" {
			// Converged, and no agent has reported on it yet. That window is
			// brief — the create publishes what it observed before returning —
			// and "starting" is the honest reading of it: the container exists
			// and nobody has seen it settle.
			return "starting"
		}
		if s.RuntimeState == SandboxRuntimeStateRunning {
			return s.runningDisplayState()
		}
		return s.RuntimeState
	case SandboxStateArchived, SandboxStateDeleted:
		return s.State
	default:
		// Includes the empty state, which is a row that was never given one.
		return "error"
	}
}

// RuntimeMessage is the latest problem relevant to the sandbox's display state.
//
// A stall the reconciler recorded comes after a teardown error, and a stalled
// power operation the pool reports after every other message (ADR
// 26-12-12-853 §§4–5). Neither changes the display state.
func (s *Sandbox) RuntimeMessage() *string {
	if !s.Converged() && s.TeardownErrorGeneration == s.Generation && s.TeardownError != nil {
		return s.TeardownError
	}
	if s.DisplayState() == "degraded" {
		return s.AgentUnreachable
	}
	if stall := s.CurrentStall(); stall != nil {
		return stall
	}
	if s.ErrorMessage != nil {
		return s.ErrorMessage
	}
	return s.stalledPowerOperationMessage()
}

// CurrentStall is the message of the stall the reconciler recorded on the
// sandbox's create or teardown (StallError), or nil unless the row itself says
// that stall is current: recorded for the sandbox's generation, no failure
// settled, and the generation unconverged or, for an observed generation's
// rebuild, the sandbox not running (ADR 26-12-12-853 §4). It relies on no
// writer clearing the columns: a server from before them settles and
// converges rows without touching them.
func (s *Sandbox) CurrentStall() *string {
	if s.StallError == nil || s.StallGeneration != s.Generation || s.ErrorMessage != nil {
		return nil
	}
	if !s.Converged() || s.RuntimeState != SandboxRuntimeStateRunning {
		return s.StallError
	}
	return nil
}

// runningDisplayState qualifies observed running power with blocking provisioning.
func (s *Sandbox) runningDisplayState() string {
	if s.AgentUnreachable != nil {
		return "degraded"
	}
	var status struct {
		Provision *struct {
			Ready bool   `json:"ready"`
			Error string `json:"error"`
		} `json:"provision"`
	}
	if json.Unmarshal(s.AgentStatus, &status) == nil && status.Provision != nil && !status.Provision.Ready {
		if status.Provision.Error != "" {
			return "error"
		}
		return "starting"
	}
	return "running"
}

// SetRuntimeState records an observation of what the container is doing,
// stamping RuntimeStateChangedAt only on an actual change.
//
// It mirrors SetState on the other axis, and for the same reason: a complete
// sync repeats what we already knew every 60 seconds, and restamping the anchor
// each time would make it useless for "how long has this been running".
func (s *Sandbox) SetRuntimeState(state string) {
	if s.RuntimeState == state {
		return
	}
	s.RuntimeState = state
	now := time.Now().UTC()
	s.RuntimeStateChangedAt = &now
}

func (s *Sandbox) BeforeCreate(_ *gorm.DB) error {
	if s.ID == "" {
		var err error
		s.ID, err = id.New(id.PrefixSandbox)
		if err != nil {
			return err
		}
	}
	s.SetDefaults(DesiredStatePresent, SandboxStatePending)
	return nil
}

// SandboxProviderInstance stores configured sandbox provider instances.
//
// Config holds every field but those the provider's definition types secret.
// Those are a JSON object in EncryptedConfig, sealed with the store's sealer,
// which only the server opens, to join them into the config the provider
// decodes (ADR 26-10-31-694).
type SandboxProviderInstance struct {
	ID              string  `gorm:"primaryKey;type:text" json:"id" doc:"Stable provider instance ID"`
	ProjectID       string  `gorm:"column:project_id;not null;type:text;index;uniqueIndex:idx_provider_config_name,priority:1,where:managed_by = 'config'" json:"projectId" doc:"Project ID"`
	Type            string  `gorm:"column:type;not null;type:text;index" json:"type" doc:"Provider type"`
	Name            string  `gorm:"column:name;not null;type:text;uniqueIndex:idx_provider_config_name,priority:2,where:managed_by = 'config'" json:"name" doc:"Provider display name" maxLength:"200"`
	Config          RawJSON `gorm:"column:config;type:text" json:"config,omitempty" doc:"Provider configuration, without its secret fields"`
	EncryptedConfig []byte  `gorm:"column:encrypted_config" json:"-"`
	// SecretFields names the secret fields EncryptedConfig holds a value for.
	// It is not stored: the providers service reads it for an API answer.
	SecretFields []string `gorm:"-" json:"secretFields,omitempty" doc:"The secret fields that have a value. Their values are never returned."`
	// CarriedEndpoints are the config keys of Privileged endpoints the
	// upgrade from the vm type carried from the server's own environment
	// (ADR 26-11-11-080 §8): the operator's values, allowed as an operator's
	// listed endpoint is, when written and at dial. Only that migration sets
	// it; no request can, a write that changes such a field drops its key,
	// and a project copy does not carry it.
	CarriedEndpoints []string `gorm:"column:carried_endpoints;type:text;serializer:json" json:"-"`
	Disabled         bool     `gorm:"column:disabled;not null;default:false" json:"disabled" doc:"Whether this provider is closed to new pools. Creating a pool on a disabled provider is refused. Its existing pools keep working, and deleting one removes what it runs, so disabling alone does not stop what they cost."`
	// DefaultForNewProjects marks a provider the operator copies into every
	// project a person creates (ADR 26-12-14-049 §6). Only the operator
	// writes provider instances, so only the operator marks one.
	DefaultForNewProjects bool `gorm:"column:default_for_new_projects;not null;default:false" json:"defaultForNewProjects" doc:"Whether every project a person creates gets a copy of this provider"`
	// ManagedBy is ProviderManagedByConfig for an instance the server
	// configuration file names, which the API reads and does not change, and
	// ProviderManagedByAPI for any other (ADR 26-12-21-261 §§3, 6). A project
	// has at most one config-managed instance of a name.
	ManagedBy string `gorm:"column:managed_by;not null;type:text;default:'api'" json:"managedBy" doc:"What changes the provider: api, written through these routes, or config, kept by the server configuration file, which refuses an update or delete of it and a create or rename of another provider of the project to its name" enum:"api,config"`
	// ConfigConflict is why the last start did not apply the server
	// configuration file's entry for this instance, or empty when it did
	// (ADR 26-12-21-261 §5). It changes nothing the instance resolves to, so
	// a write of it alone leaves Revision as it is.
	ConfigConflict string `gorm:"column:config_conflict;not null;type:text;default:''" json:"configConflict,omitempty" doc:"Why the server configuration file's entry for this provider was not applied when the server last started. The provider is as it was before."`
	// Warnings is what the answer to a write asks its caller to know. It is
	// not stored.
	Warnings []string `gorm:"-" json:"warnings,omitempty"`
	// CopiedDefault marks a copy made that way. A pool on one that runs on
	// the server's machine reaches only public addresses (§6).
	CopiedDefault bool      `gorm:"column:copied_default;not null;default:false" json:"-"`
	CreatedAt     time.Time `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt     time.Time `gorm:"autoUpdateTime" json:"updatedAt" doc:"Last update timestamp" format:"date-time"`
	// Revision advances on every write that moves updated_at, in the
	// statement itself. It, not updated_at, is the version the servers
	// sharing a database poll to find an instance another changed: a coarse
	// clock (Windows) gives two writes in one tick the same timestamp, and
	// another server's clock may be behind.
	Revision int64 `gorm:"column:revision;not null;default:1" json:"-"`

	Project *Project `gorm:"foreignKey:ProjectID" json:"-"`
	Pools   []Pool   `gorm:"foreignKey:ProviderInstanceID" json:"pools,omitempty" doc:"Pools backed by this provider instance"`
}

func (SandboxProviderInstance) TableName() string { return "sandbox_provider_instances" }

// What changes a provider instance: the API, or the server configuration file.
const (
	ProviderManagedByAPI    = "api"
	ProviderManagedByConfig = "config"
)

func (p *SandboxProviderInstance) BeforeCreate(_ *gorm.DB) error {
	if p.ID == "" {
		var err error
		p.ID, err = id.New(id.PrefixSandboxProvider)
		if err != nil {
			return err
		}
	}
	return nil
}

const (
	// SecretTypeToken is one opaque string. Not "bearer": the proxy swaps the
	// value into whatever header the sandbox put it in — x-api-key,
	// PRIVATE-TOKEN, Authorization — so naming it after one HTTP scheme names a
	// requirement that does not exist.
	SecretTypeToken  = "token"
	SecretTypeSSHKey = "ssh-key"
	// SecretTypeOAuth is a token that rotates: the current access
	// token lives in SecretValue.Token (so the proxy swap is identical to a
	// bearer), while the refresh token, token endpoint, client ID, and access
	// token expiry ride alongside it and never leave the control plane. The
	// server refreshes the access token on resolve when it is near expiry.
	SecretTypeOAuth = "oauth"

	SecretRequestStatusPending  = "pending"
	SecretRequestStatusApproved = "approved"
	SecretRequestStatusDenied   = "denied"

	// SecretRefreshStatusPending and its siblings are where a refresh request
	// stands: asked, answered with a value, or dismissed by a person.
	SecretRefreshStatusPending   = "pending"
	SecretRefreshStatusAnswered  = "answered"
	SecretRefreshStatusDismissed = "dismissed"
	// SecretRefreshCauseStale and SecretRefreshCauseRejected are what opened a
	// refresh request: a resolve of a value past, or nearly past, its
	// lifetime, or an upstream refusing it.
	SecretRefreshCauseStale    = "stale"
	SecretRefreshCauseRejected = "rejected"
	// SecretRefreshViaCommand and its siblings are how a refresh's value was
	// produced, as the answer records it.
	SecretRefreshViaCommand = "command"
	SecretRefreshViaEntered = "entered"
	SecretRefreshViaUpdate  = "update"

	// SecretBindingTargetSandbox and its siblings are what a binding is for
	// (ADR 26-10-27-880 §2): one discobox, every discobox on a harness config,
	// or every discobox in the project. Per variable the narrowest applies.
	SecretBindingTargetSandbox       = "sandbox"
	SecretBindingTargetHarnessConfig = "harnessConfig"
	SecretBindingTargetProject       = "project"

	// SecretPurposeUse and SecretPurposeDelegate are what a binding lets a
	// sandbox do with a credential, as its list of credentials reports it: use
	// it, delivered in a variable, or give it to the discoboxes it leads
	// (ADR 26-10-27-880 §3). A request asks for either or both as its parts
	// (ADR 26-11-02-022 §1).
	SecretPurposeUse      = "use"
	SecretPurposeDelegate = "delegate"

	// SecretBindingEventCreated and its siblings are what happened to a
	// binding, as its append-only history records it (ADR 26-10-27-880 §6).
	SecretBindingEventCreated = "created"
	SecretBindingEventUpdated = "updated"
	SecretBindingEventDeleted = "deleted"
	SecretBindingEventExpired = "expired"
	// SecretBindingEventDelivered is a raw binding's value handed to the
	// pool of a discobox it covers, to deliver there (ADR 26-10-27-840 §5):
	// once per value and discobox, Cause naming the discobox.
	SecretBindingEventDelivered = "delivered"
	// SecretBindingEventRebound is a binding taking a discobox's variable
	// from the discobox's own binding of another secret (ADR 26-11-19-927
	// §8): one event, on the binding taking it, in place of its created or
	// updated, naming the binding replaced as it stood.
	SecretBindingEventRebound = "rebound"
	// SecretBindingActorSystem is the actor of a change nobody made directly:
	// a cascade from a removed parent, an expiry, or the upgrade.
	SecretBindingActorSystem = "system"

	// SecretRejectionReasonUnrefreshable and its siblings are why a credential
	// an upstream refused needs a person rather than another attempt
	// (ADR 0132 §3). They are the control plane's judgment, not the proxy's
	// observation: the proxy reports a rejection, and what is recorded is what
	// this side could or could not do about it.
	//
	// Unrefreshable is a credential with nothing to renew — an API key, or an
	// OAuth secret holding no refresh material. Whatever was stored is what was
	// refused.
	SecretRejectionReasonUnrefreshable = "unrefreshable"
	// SecretRejectionReasonRefreshFailed is an OAuth credential whose renewal
	// was attempted and refused: the refresh token is spent, revoked, or
	// belongs to a session somebody ended elsewhere.
	SecretRejectionReasonRefreshFailed = "refresh-failed"
	// SecretRejectionReasonRejectedAfterRefresh is the one that costs a person
	// the most certainty: the credential renewed, and what came back was
	// refused too.
	SecretRejectionReasonRejectedAfterRefresh = "rejected-after-refresh"
)

// SecretRejectionReasons is every reason a rejection can be recorded under.
var SecretRejectionReasons = []string{
	SecretRejectionReasonUnrefreshable,
	SecretRejectionReasonRefreshFailed,
	SecretRejectionReasonRejectedAfterRefresh,
}

// OAuth token request encodings (SecretValue.TokenRequestEncoding). JSON is the
// empty value because it is what every OAuth secret stored before the field
// existed was refreshed with.
const (
	OAuthTokenRequestJSON = ""
	OAuthTokenRequestForm = "form"
)

// Secret is a project-scoped encrypted credential that can be requested by sandboxes.
type Secret struct {
	ID        string `gorm:"primaryKey;type:text" json:"id" doc:"Stable secret ID"`
	ProjectID string `gorm:"column:project_id;not null;type:text;uniqueIndex:idx_secret_project_name,priority:1;uniqueIndex:idx_secret_sign_in,priority:1,where:sign_in_harness_config_id <> ''" json:"projectId" doc:"Project ID"`
	// Name is what a person, a request and a binding name the secret by, so
	// it is unique in its project.
	Name       string `gorm:"column:name;not null;type:text;uniqueIndex:idx_secret_project_name,priority:2" json:"name" doc:"Secret name"`
	Type       string `gorm:"column:type;not null;type:text" json:"type" doc:"Secret type" enum:"token,oauth,ssh-key"`
	PublicKey  string `gorm:"type:text;not null;default:''" json:"publicKey,omitempty" doc:"Public key of an SSH credential"`
	SSHRawOnly bool   `gorm:"not null;default:false" json:"-"`
	Anonymous  bool   `gorm:"column:anonymous;not null;default:false" json:"anonymous,omitempty" doc:"Sandbox-managed secret created from an inline value; referenced only by ID"`
	Format     string `gorm:"column:format;not null;type:text;default:''" json:"format,omitempty" doc:"Generative format template describing the credential shape; used to mint sentinel placeholders"`
	// FormatSet says Format was written by a person rather than read from the
	// value. A value write re-reads the shape only when it is false, so an
	// override survives the value being replaced — by a person, a refresh, or
	// a harness reconfigure.
	FormatSet bool `gorm:"column:format_set;not null;default:false" json:"formatSet,omitempty" doc:"Format was set explicitly rather than read from the value"`
	// OAuth is what an oauth credential is, without being it: where it renews,
	// which client it belongs to, what it may do, and when the access token
	// goes stale. Never the access token, never the refresh token.
	//
	// It is not a column. The fields live inside the encrypted value, because
	// they were captured with it; this is filled in on read, so a caller can
	// see what a credential is good for without the credential.
	OAuth *SecretOAuth `gorm:"-" json:"oauth,omitempty" doc:"What an OAuth credential is; never the tokens themselves"`
	// PlanUsage is the newest subscription plan windows a response that spent
	// the secret reported (SecretPlanObservation), filled in on read. Plan,
	// below, is the tier's display name a login recorded.
	PlanUsage *SecretPlan `gorm:"-" json:"planUsage,omitempty" doc:"The newest plan windows a response that spent the secret reported"`
	// MaxBindingTTL is the longest a binding of this credential may last, and
	// the lifetime a binding takes when nobody names one. It is a ceiling
	// rather than a suggestion: a longer binding, or one that never lapses, is
	// refused while it stands. Zero lifts it — bindings may then never lapse,
	// which is what an unlimited credential says out loud.
	//
	// It carries no column default, unlike the rest of the not-null scalars
	// here: GORM omits a zero-valued field from an INSERT when the column has
	// one, so a default would quietly turn "no limit" into an hour. The
	// service owns the default a creator who names none receives.
	MaxBindingTTL  int64  `gorm:"column:max_binding_ttl_seconds;not null" json:"maxBindingTTLSeconds" doc:"Longest a binding of this secret may last, in seconds; 0 lets bindings never lapse"`
	EncryptedValue []byte `gorm:"column:encrypted_value" json:"-"`
	// Revision advances on every write that moves updated_at, in the
	// statement itself. It, not updated_at, is the secret's generation: a
	// coarse clock (Windows) gives two writes in one tick the same
	// timestamp, and a check comparing them would miss the second.
	Revision int64 `gorm:"column:revision;not null;default:1" json:"-"`
	// TTL is how long a token's value is good for after it is written, in
	// seconds (ADR 26-09-25-122 §1). Zero never goes stale, which is every
	// token written before the field existed.
	TTL int64 `gorm:"column:ttl_seconds;not null;default:0" json:"ttlSeconds,omitempty" doc:"How long a value is good for after it is written, in seconds; 0 never goes stale"`
	// RefreshCommand is the argument vector a person's client may run to
	// produce a new value. It is advice to that client: nothing on this side
	// runs it, or checks that a value came from it.
	RefreshCommand []string `gorm:"column:refresh_command;type:text;serializer:json" json:"refreshCommand,omitempty" doc:"Command a person's client may run to produce a new value"`
	// Routes are where the credential may be sent, whoever holds it (ADR
	// 26-10-27-880 §4): every request a sentinel for it is swapped into must
	// be allowed by them, and by its binding's and parent's routes. None sends
	// it nowhere; `*` sends it anywhere (ADR 26-10-27-939).
	Routes []SecretRoute `gorm:"column:routes;type:text;serializer:json" json:"routes,omitempty" doc:"Where the credential may be sent; none sends it nowhere"`
	// RouteConstraints are independent lists ANDed with Routes. Bundle policy
	// upgrades only append; no previous denial can become an allowance.
	// NULL on existing rows adds no constraint (ADR 26-11-04-772).
	RouteConstraints [][]SecretRoute `gorm:"column:route_constraints;type:text;serializer:json" json:"routeConstraints,omitempty" doc:"Additional route lists, all of which must allow; maintained by harness policy"`

	// AllowRaw says the value itself may ever be handed to a discobox, by a
	// binding a person makes raw (ADR 26-10-27-840 §1), or a lead hands on
	// under a delegation passing it on raw (ADR 26-12-09-907). It is part of
	// the furthest the secret may go: no binding is raw, and no delegation
	// passes it on raw, unless it is set; clearing it deletes the raw
	// bindings that stand and turns those delegations' DelegateRaw off.
	AllowRaw bool `gorm:"column:allow_raw;not null;default:false" json:"allowRaw,omitempty" doc:"The value itself may be handed to a discobox by a raw binding, which a person makes or a lead hands on under a delegation passing it on raw; clearing it deletes those bindings and stops those delegations passing it on raw"`

	// Account and Plan say whose login the credential is and its tier, for a
	// person to tell credentials apart (ADR 26-11-19-219 §3). Only a person
	// this server signed in reads or sets them; replacing the value clears them.
	Account string `gorm:"column:account;type:text;not null;default:''" json:"account,omitempty" doc:"Display identifier for the account the credential belongs to"`
	Plan    string `gorm:"column:plan;type:text;not null;default:''" json:"plan,omitempty" doc:"Display name for the account's tier"`
	// ValueUpdatedAt is when the current value was written, set by the store
	// on create and on every replaced value.
	ValueUpdatedAt *time.Time `gorm:"column:value_updated_at" json:"valueUpdatedAt,omitempty" doc:"When the current value was written" format:"date-time"`
	// ValueExpiresAt is when the current value goes stale, when that is not
	// TTL after it was written: a value that knew its own lifetime, or one an
	// upstream refused, which is stale from the moment it was refused.
	ValueExpiresAt *time.Time `gorm:"column:value_expires_at" json:"-"`
	// StaleAt is when the current value stops being trusted, derived on read
	// (StaleTime). It is not a column.
	StaleAt *time.Time `gorm:"-" json:"staleAt,omitempty" doc:"When the current value stops being trusted" format:"date-time"`
	// PersonSet records that a person set where the value renews, which a
	// renewal has no caller to ask about (ADR 26-12-14-049 §5): the server
	// dials it only where a person's address may be.
	PersonSet bool `gorm:"column:person_set;not null;default:false" json:"-"`
	// SignInHarnessConfigID and SignInProvider mark a sign-in: the login a
	// person made from a client for that config's provider (ADR 26-12-15-359
	// §2). Both are empty on every other secret. Only the sign-in routes
	// write or remove one; the secret and binding APIs refuse to change its
	// value, routes or raw opt-in, to delete it, or to touch its config
	// binding. idx_secret_sign_in serves store.ListSignIns and holds one
	// sign-in per config and provider.
	SignInHarnessConfigID string `gorm:"column:sign_in_harness_config_id;type:text;not null;default:'';uniqueIndex:idx_secret_sign_in,priority:2,where:sign_in_harness_config_id <> ''" json:"signInHarnessConfigId,omitempty" doc:"The harness config this secret is a client sign-in to; empty for any other secret"`
	SignInProvider        string `gorm:"column:sign_in_provider;type:text;not null;default:'';uniqueIndex:idx_secret_sign_in,priority:3,where:sign_in_harness_config_id <> ''" json:"signInProvider,omitempty" doc:"The provider of the harness config this secret is a client sign-in to"`
	// Claims are the values the sign-in's declaration names beside the token
	// (harness.SignIn.Claims), such as Codex's account ID, read by the client
	// at sign-in. They are a column of their own, not part of the sealed
	// value, so a renewal by a server that knows nothing of them keeps them.
	Claims    map[string]string `gorm:"column:claims;type:text;serializer:json" json:"-"`
	CreatedAt time.Time         `json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time         `json:"updatedAt" doc:"Last update timestamp" format:"date-time"`

	Project *Project `gorm:"foreignKey:ProjectID" json:"-"`
}

func (Secret) TableName() string { return "secrets" }

// SignIn reports whether the secret is a person's sign-in from a client.
func (s *Secret) SignIn() bool { return s.SignInHarnessConfigID != "" }

// SecretRoute is one place a secret may be sent: the route shape of
// pkg/secretroute (ADR 26-10-27-880 §4), stored as that package encodes it.
// Hosts are exact names, `*.suffix` for the hosts strictly beneath a suffix,
// or `*` for every host (ADR 26-10-27-939); methods, path globs and a GraphQL
// or MCP block narrow it. Routes only allow (ADR 26-12-08-015).
type SecretRoute = secretroute.Route

// ReplaceRoutes sets the secret's routes to routes, in order, normalized.
// Repeats collapse. A route secretroute.Normalize refuses is an error.
// changed reports whether anything moved.
func (s *Secret) ReplaceRoutes(routes []SecretRoute) (changed bool, err error) {
	out, err := NormalizeRoutes(routes)
	if err != nil {
		return false, err
	}
	changed = !SameRoutes(out, s.Routes)
	s.Routes = out
	return changed, nil
}

// NormalizeRoutes is a route list as it is stored: each route normalized
// (secretroute.Normalize), in order, repeats collapsed. A route Normalize
// refuses is an error rather than dropped: whoever wrote it meant somewhere.
func NormalizeRoutes(routes []SecretRoute) ([]SecretRoute, error) {
	var out []SecretRoute
	seen := map[string]bool{}
	for _, route := range routes {
		next, err := secretroute.Normalize(route)
		if err != nil {
			return nil, err
		}
		// A normalized route's canonical form is the route: Format of a
		// normalized route round-trips through Parse.
		key := secretroute.Format(next)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, next)
	}
	return out, nil
}

// SameRouteSet reports whether two normalized route lists hold the same
// routes, in any order.
func SameRouteSet(a, b []SecretRoute) bool {
	key := func(routes []SecretRoute) []string {
		out := make([]string, 0, len(routes))
		for _, route := range routes {
			out = append(out, secretroute.Format(route))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(key(a), key(b))
}

// SameRoutes reports whether two normalized route lists are the same routes
// in the same order.
func SameRoutes(a, b []SecretRoute) bool {
	return slices.EqualFunc(a, b, func(x, y SecretRoute) bool { return secretroute.Format(x) == secretroute.Format(y) })
}

// DefaultRefreshTTL is the lifetime a token takes when it names a refresh
// command and no lifetime: a value worth fetching by command is short-lived by
// assumption (ADR 26-09-25-122 §1).
const DefaultRefreshTTL = 300

// ValueWrittenAt is when the current value was written. Every row has one:
// the store stamps it on create and on each replaced value, and the migration
// backfilled the rows written before it existed. A row somehow without one
// reads its creation, which never moves, rather than its last update, which
// moves on every rename.
func (s *Secret) ValueWrittenAt() time.Time {
	if s.ValueUpdatedAt != nil {
		return *s.ValueUpdatedAt
	}
	return s.CreatedAt
}

// ValueGeneration names the current value: the secret it is of, and when it
// was written. It moves when the value is replaced (a saved login, an update,
// an answered refresh request — every write the store stamps), and not when
// the control plane renews it in place. A pool's proxy drops a value it holds
// of another generation, and a report about one is not judged against this
// one (#1022). Naming the secret makes a variable rebound to another secret
// (ADR 26-11-19-927 §5) always deliver another generation, even when the two
// values were written in the same microsecond, so the proxy drops the old
// secret's value. It is opaque outside the control plane. The stamp is read to
// the microsecond, the finest every store keeps, so a row read back names the
// generation the write stamped.
func (s *Secret) ValueGeneration() string {
	return s.ID + "." + strconv.FormatInt(s.ValueWrittenAt().UnixMicro(), 36)
}

// StaleTime is when the current value stops being trusted, and false for one
// that never does. An expiry the value carries wins over the secret's TTL.
func (s *Secret) StaleTime() (time.Time, bool) {
	if s.ValueExpiresAt != nil {
		return *s.ValueExpiresAt, true
	}
	if s.TTL > 0 {
		return s.ValueWrittenAt().Add(time.Duration(s.TTL) * time.Second), true
	}
	return time.Time{}, false
}

// Renewable reports whether a person's client is asked for a new value when
// this one goes stale or is refused: a token that has a lifetime or a command
// to renew it by.
func (s *Secret) Renewable() bool {
	return s.Type == SecretTypeToken && (s.TTL > 0 || len(s.RefreshCommand) > 0)
}

// ValueWritten records that a new value was written at now. expiresAt is the
// value's own expiry, or nil to go stale TTL after now.
// The stamp advances by at least one persisted microsecond, even when the
// clock repeats or moves backwards, so every write has a new generation.
func (s *Secret) ValueWritten(now time.Time, expiresAt *time.Time) {
	if previous := s.ValueWrittenAt(); !previous.IsZero() && now.UnixMicro() <= previous.UnixMicro() {
		now = previous.Truncate(time.Microsecond).Add(time.Microsecond)
	}
	s.ValueUpdatedAt = &now
	s.ValueExpiresAt = expiresAt
}

func (s *Secret) BeforeCreate(_ *gorm.DB) error {
	if s.ID == "" {
		var err error
		s.ID, err = id.New(id.PrefixSecret)
		if err != nil {
			return err
		}
	}
	return nil
}

// SecretOAuth is the non-secret half of an OAuth credential: what it is, what
// it may do, and when it goes stale. It says nothing that could be used as the
// credential.
type SecretOAuth struct {
	TokenURL             string   `json:"tokenUrl,omitempty" doc:"Where the access token is renewed"`
	ClientID             string   `json:"clientId,omitempty" doc:"OAuth client the grant belongs to"`
	Scopes               []string `json:"scopes,omitempty" doc:"What the grant may do, as captured at login"`
	SubscriptionType     string   `json:"subscriptionType,omitempty" doc:"The plan or account kind the grant belongs to"`
	AccessTokenExpiresAt int64    `json:"accessTokenExpiresAt,omitempty" doc:"When the access token goes stale, unix milliseconds"`
	Refreshable          bool     `json:"refreshable,omitempty" doc:"Whether it carries what it needs to renew itself"`
}

// SecretValue holds the type-specific plaintext credential fields.
// Only fields relevant to the secret type will be populated.
type SecretValue struct {
	// Token is the credential: one opaque string, whatever header it ends up
	// in.
	Token string `json:"token,omitempty"`
	// oauth. Token above holds the current access token, so the proxy swap is
	// identical either way; these are used only server-side to refresh it and
	// are never emitted to the pool (the resolve handler sends Token alone).
	RefreshToken         string `json:"refreshToken,omitempty"`
	TokenURL             string `json:"tokenUrl,omitempty"`
	ClientID             string `json:"clientId,omitempty"`
	AccessTokenExpiresAt int64  `json:"accessTokenExpiresAt,omitempty"` // unix milliseconds; 0 means unknown
	// ClientSecret is a confidential client's secret, which must authenticate
	// each refresh as it did the code exchange (RFC 6749 §6). Empty for a
	// public client, which refreshes with its client ID alone. Whoever ran the
	// sign-in supplies it (ADR 26-10-07-005 §4); it is sealed with the rest of
	// the value and, like the refresh token, never leaves the server.
	ClientSecret string `json:"clientSecret,omitempty"`
	// TokenRequestEncoding is how the refresh request's body is encoded:
	// empty for JSON, OAuthTokenRequestForm for application/x-www-form-urlencoded.
	// It is a property of the authorization server, not of the grant, and it is
	// not negotiable after the fact — a refresh token rotates on use, so a
	// request an endpoint rejects for its encoding cannot be retried in the
	// other one without risking a spent token.
	TokenRequestEncoding string `json:"tokenRequestEncoding,omitempty" enum:"form"`
	// Scopes and SubscriptionType describe what the grant is, not what it is —
	// non-secret metadata the authorization server returned alongside the token.
	// They are recorded because a client may gate features on them locally: Claude
	// Code refuses Remote Control unless the credential it reads carries the
	// `user:profile` scope, so a sandbox handed only a token is limited to
	// inference regardless of what the token is actually good for.
	//
	// They are captured at login rather than assumed. Which scopes a login yields
	// depends on the account and the flow, and claiming one the token does not
	// have trades a clear client-side refusal for an opaque upstream 401. A
	// rotation carries them forward untouched — a refresh returns a new token for
	// the same grant, not a new grant.
	Scopes           []string `json:"scopes,omitempty"`
	SubscriptionType string   `json:"subscriptionType,omitempty"`
}

// SecretRequest is a sandbox asking for a binding (ADR 26-10-27-880 §1): the
// approval-inbox item an agent files through the agent credentials protocol,
// naming the credential, the hosts it will send it to, the variable it wants
// it in for a use, and why. The decision is recorded on it, fixed once made;
// approving one makes a binding on the sandbox that asked, which is what was
// approved, since the approver may edit the ask.
type SecretRequest struct {
	SSHIdentity bool   `gorm:"not null;default:false" json:"sshIdentity,omitempty"`
	ID          string `gorm:"primaryKey;type:text" json:"id" doc:"Stable request ID"`
	ProjectID   string `gorm:"column:project_id;not null;type:text;index:idx_secret_request_sandbox_status,priority:1" json:"projectId" doc:"Project ID"`
	RequestedBy string `gorm:"column:requested_by;not null;type:text" json:"requestedBy" doc:"Principal ID of the requestor"`
	SandboxID   string `gorm:"column:sandbox_id;not null;type:text;default:'';index:idx_secret_request_sandbox_status,priority:2" json:"sandboxId,omitempty" doc:"The discobox that asked, and the binding's target if approved"`
	// SecretID is the secret approved, set when the request is; Name is the
	// credential the agent asked for, which the approver answers with one.
	SecretID      string `gorm:"column:secret_id;not null;type:text;default:''" json:"secretId,omitempty" doc:"The secret approved; set when approved"`
	Name          string `gorm:"column:name;not null;type:text;default:''" json:"name,omitempty" doc:"Credential name the agent asked for"`
	EnvName       string `gorm:"column:env_name;not null;type:text;default:''" json:"envName,omitempty" doc:"Environment variable the credential is wanted in, for the use part"`
	Justification string `gorm:"column:justification;not null;type:text;default:''" json:"justification,omitempty" doc:"Why the agent says it needs the credential"`
	// TTL is how long the agent asked the binding to last, in seconds. It is
	// what an approval starts from, never what it is held to: the approver
	// chooses the lifetime. Zero is "nothing in particular", not forever.
	TTL int64 `gorm:"column:ttl_seconds;not null;default:0" json:"ttlSeconds,omitempty" doc:"How long the requester asks the binding to last, in seconds"`
	// Use and Delegate are the request's parts (ADR 26-11-02-022 §1): to use
	// the credential, delivered in EnvName, and to give it to the discoboxes
	// the asking one creates. A request has at least one; a part it does not
	// have is the zero value, and absent from the API.
	Use       SecretRequestPart `gorm:"embedded;embeddedPrefix:use_" json:"use,omitzero"`
	Delegate  SecretRequestPart `gorm:"embedded;embeddedPrefix:delegate_" json:"delegate,omitzero"`
	Status    string            `gorm:"column:status;not null;type:text;default:'pending';index:idx_secret_request_sandbox_status,priority:3" json:"status" doc:"Request status" enum:"pending,approved,denied"`
	DecidedBy string            `gorm:"column:decided_by;not null;type:text;default:''" json:"decidedBy,omitempty" doc:"Who answered the request"`
	DecidedAt *time.Time        `gorm:"column:decided_at" json:"decidedAt,omitempty" doc:"When it was answered" format:"date-time"`
	// Message is what the answerer said to the asking discobox with a denial
	// (ADR 26-12-04-993): why, and what to do instead.
	Message   string    `gorm:"column:message;not null;type:text;default:''" json:"message,omitempty" doc:"What the person who denied the request said to the discobox that asked: why, and what to do instead"`
	CreatedAt time.Time `json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time `json:"updatedAt" doc:"Last update timestamp" format:"date-time"`

	Project *Project `gorm:"foreignKey:ProjectID" json:"-"`
}

// SecretRequestPart is one part of a request. Asked is whether the request
// has it. Routes are what it asks for, resolved; Policies, when it was asked
// by policy files, are what each resolved to, kept for display only — they
// grant nothing (ADR 26-11-02-022 §3). Outcome is its answer, empty while the
// request is pending, and BindingID the binding approving it made or
// replaced.
type SecretRequestPart struct {
	Receipt       *SecretGrantReceipt   `gorm:"type:text;serializer:json" json:"receipt,omitempty"`
	ApprovedScope string                `gorm:"column:approved_scope;not null;type:text;default:''" json:"approvedScope,omitempty" enum:"routes,hosts,anywhere,legacy-unknown"`
	Grant         *SecretRequestGrant   `gorm:"column:grant;type:text;serializer:json" json:"grant,omitempty"`
	Asked         bool                  `gorm:"column:asked;not null;default:false" json:"-"`
	Routes        []SecretRoute         `gorm:"column:routes;type:text;serializer:json" json:"routes,omitempty" doc:"Where the part asks for the credential to be sent, resolved"`
	Policies      []SecretRequestPolicy `gorm:"column:policies;type:text;serializer:json" json:"policies,omitempty" doc:"The policy files the part was asked by, for display"`
	Outcome       string                `gorm:"column:outcome;not null;type:text;default:''" json:"outcome,omitempty" doc:"The part's answer" enum:"approved,denied"`
	BindingID     string                `gorm:"column:binding_id;not null;type:text;default:''" json:"bindingId,omitempty" doc:"The binding approving the part made or replaced"`
	// Add and ApprovedAs are the use part's alone (ADR 26-11-03-329 §4): a
	// delegate part is always a replacement, and its columns stay unset.
	// Add is what the discobox asked — its routes in addition to what it
	// holds — and ApprovedAs what the person granted, which they may change.
	Add        bool   `gorm:"column:add;not null;default:false" json:"add,omitempty" doc:"Use part only: the discobox asks for these routes in addition to what it holds, as an addition, rather than as its whole use of the credential"`
	ApprovedAs string `gorm:"column:approved_as;not null;type:text;default:''" json:"approvedAs,omitempty" doc:"Use part only: how an approved part was granted, as an addition beside what the discobox held or replacing it" enum:"add,replace"`
}

// SecretRequestGrant retains consent independently of the mutable binding.
type SecretRequestGrant struct {
	SecretID        string                        `json:"secretId"`
	SecretRevision  int64                         `json:"secretRevision"`
	ParentBindingID string                        `json:"parentBindingId,omitempty"`
	ExpiresAt       *time.Time                    `json:"expiresAt,omitempty"`
	Delivery        string                        `json:"delivery"`
	Mode            string                        `json:"mode"`
	RouteLists      []SecretRequestGrantRouteList `json:"routeLists"`
}

type SecretRequestGrantRouteList struct {
	SourceID string        `json:"sourceId"`
	Source   string        `json:"source"`
	Routes   []SecretRoute `json:"routes"`
}

// How an approved use part was granted (ADR 26-11-03-329 §4).
const (
	SecretRequestApprovedAsAdd     = "add"
	SecretRequestApprovedAsReplace = "replace"
)

// SecretRequestPolicy is one policy file a part was asked by, as the server
// resolved it (ADR 26-11-02-022 §3). Name and Description are the asking
// discobox's words; Routes and UnusedArgs are what the server worked out.
type SecretRequestPolicy struct {
	File        string            `json:"file"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Args        map[string]string `json:"args,omitempty"`
	Digest      string            `json:"digest"`
	UnusedArgs  []string          `json:"unusedArgs,omitempty"`
	Routes      []SecretRoute     `json:"routes"`
}

// Outcomes of a request part.
const (
	SecretRequestPartApproved = "approved"
	SecretRequestPartDenied   = "denied"
)

func (SecretRequest) TableName() string { return "secret_requests" }

func (r *SecretRequest) BeforeCreate(_ *gorm.DB) error {
	if r.ID == "" {
		var err error
		r.ID, err = id.New(id.PrefixSecretRequest)
		if err != nil {
			return err
		}
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	return nil
}

// PrefixSecretRefreshRequest identifies a refresh request. It sits here rather
// than in github.com/discobox-ai/x/id, which carries no prefix for it.
const PrefixSecretRefreshRequest = "sref"

// SecretRefreshRequest asks for a new value of a token the project holds,
// which went stale or was refused (ADR 26-09-25-122 §4). It is not a request
// for access: it is answered by writing a value, or dismissed, and never
// approved. One is pending per secret, which the database holds.
type SecretRefreshRequest struct {
	ID        string `gorm:"primaryKey;type:text" json:"id" doc:"Refresh request ID"`
	ProjectID string `gorm:"column:project_id;not null;type:text;index;uniqueIndex:idx_secret_refresh_open,priority:1,where:status = 'pending'" json:"projectId" doc:"Project ID"`
	SecretID  string `gorm:"column:secret_id;not null;type:text;index;uniqueIndex:idx_secret_refresh_open,priority:2,where:status = 'pending'" json:"secretId" doc:"The secret a new value is asked for"`
	// SecretName is filled in on read, while the secret exists.
	SecretName string               `gorm:"-" json:"secretName,omitempty" doc:"Its name"`
	SandboxID  string               `gorm:"column:sandbox_id;not null;type:text;default:''" json:"sandboxId,omitempty" doc:"The discobox that most recently needed the value"`
	Cause      string               `gorm:"column:cause;not null;type:text" json:"cause" doc:"What opened the request" enum:"stale,rejected"`
	Status     string               `gorm:"column:status;not null;type:text;default:'pending'" json:"status" doc:"Whether it is still asked" enum:"pending,answered,dismissed"`
	Answer     *SecretRefreshAnswer `gorm:"column:answer;type:text;serializer:json" json:"answer,omitempty" doc:"How it was answered, once it was"`
	// CreatedAt and ClosedAt are stamped in UTC: the refresh trail bounds its
	// reads by them, and SQLite compares a time as text carrying its offset.
	CreatedAt time.Time  `gorm:"column:created_at;index" json:"createdAt" doc:"When it was asked" format:"date-time"`
	ClosedAt  *time.Time `gorm:"column:closed_at;index" json:"closedAt,omitempty" doc:"When it was answered or dismissed" format:"date-time"`

	Project *Project `gorm:"foreignKey:ProjectID" json:"-"`
}

func (SecretRefreshRequest) TableName() string { return "secret_refresh_requests" }

func (r *SecretRefreshRequest) BeforeCreate(_ *gorm.DB) error {
	if r.ID == "" {
		var err error
		if r.ID, err = id.New(PrefixSecretRefreshRequest); err != nil {
			return err
		}
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	return nil
}

// SecretRefreshAnswer is how a refresh request was answered: who wrote the
// value, from where, and how the client says it produced it. Never the value.
// Everything but the principal and the time is the client's own account
// (ADR 26-09-25-122 §6).
type SecretRefreshAnswer struct {
	AnsweredAt    time.Time `json:"answeredAt" doc:"When the new value was written" format:"date-time"`
	AnsweredBy    string    `json:"answeredBy,omitempty" doc:"Principal that wrote it"`
	Via           string    `json:"via" doc:"How the value was produced" enum:"command,entered,update"`
	Command       []string  `json:"command,omitempty" doc:"The command the client says it ran"`
	CommandDigest string    `json:"commandDigest,omitempty" doc:"Digest of that command"`
	Session       bool      `json:"session,omitempty" doc:"Whether a session permission answered it"`
	ClientHost    string    `json:"clientHost,omitempty" doc:"Host ID of the client that wrote it"`
}

// SecretRefreshEvent is one thing that happened to a refresh request, as the
// refresh audit trail serves it (ADR 26-09-25-122 §6): it was asked for, and
// later answered with a value or dismissed. A request is two events rather
// than one record because the trail is read forward by time, and a record that
// changed after a reader passed it would never be read again.
type SecretRefreshEvent struct {
	ID           string               `json:"id" doc:"The refresh request's ID"`
	Event        string               `json:"event" doc:"What happened" enum:"asked,answered,dismissed"`
	At           time.Time            `json:"at" doc:"When it happened" format:"date-time"`
	ProjectID    string               `json:"projectId" doc:"Project ID"`
	SecretID     string               `json:"secretId" doc:"Secret a new value was asked for"`
	SecretName   string               `json:"secretName,omitempty" doc:"Its name, while it exists"`
	SandboxID    string               `json:"sandboxId,omitempty" doc:"The discobox that most recently needed the value"`
	RefreshCause string               `json:"refreshCause,omitempty" doc:"What opened the request" enum:"stale,rejected"`
	Answer       *SecretRefreshAnswer `json:"answer,omitempty" doc:"How it was answered, on an answered event"`
}

const (
	SecretRefreshEventAsked     = "asked"
	SecretRefreshEventAnswered  = "answered"
	SecretRefreshEventDismissed = "dismissed"
)

// PrefixSecretBinding identifies a binding. The x/id package names the same
// string for the harness-config binding this replaced; the name here is what
// it is now.
const PrefixSecretBinding = "bind"

// SecretBinding is a secret made available to a target (ADR 26-10-27-880 §1):
// existing and unexpired, it is the whole of the permission. Use delivers the
// credential's sentinel in EnvName to every discobox the target covers;
// Delegate lets those discoboxes give it, to use, to the discoboxes they
// create (§3). Routes narrow the secret's for this binding; a binding handed
// on under a delegation records it as ParentID, is held to its routes and its
// expiry too, and goes with it. An addition (Adds) stacks on the plain use
// binding of its variable rather than shadowing it (ADR 26-11-03-329).
// A use of an SSH key by sentinel is an SSH identity (ADR 26-12-12-398 §4):
// it delivers no variable, so it fills a slot of its own secret instead
// (UseSlot).
type SecretBinding struct {
	// SSHIdentity makes the use an SSH identity: the pool's proxy
	// authenticates with the key when it terminates the discobox's SSH, and
	// the discobox is given no variable, so EnvName is empty. A target holds
	// one plain SSH identity per key (idx_secret_binding_ssh_identity).
	SSHIdentity bool                `gorm:"column:ssh_identity;not null;default:false" json:"sshIdentity,omitempty" doc:"The binding is an SSH identity: the pool authenticates with its key when it terminates the sandbox's SSH, and the sandbox is given no variable."`
	Receipt     *SecretGrantReceipt `gorm:"type:text;serializer:json" json:"receipt,omitempty"`
	ID          string              `gorm:"primaryKey;type:text" json:"id" doc:"Stable binding ID"`
	ProjectID   string              `gorm:"column:project_id;not null;type:text;index" json:"projectId" doc:"Project ID"`
	SecretID    string              `gorm:"column:secret_id;not null;type:text;index;uniqueIndex:idx_secret_binding_delegate,priority:3,where:delegate;uniqueIndex:idx_secret_binding_ssh_identity,priority:3,where:use AND ssh_identity AND NOT adds" json:"secretId" doc:"Bound secret ID"`
	SecretName  string              `gorm:"-" json:"secretName,omitempty" doc:"Bound secret's name"`
	TargetKind  string              `gorm:"column:target_kind;not null;type:text;index:idx_secret_binding_target,priority:1;uniqueIndex:idx_secret_binding_variable,priority:1,where:use AND NOT adds AND NOT ssh_identity;uniqueIndex:idx_secret_binding_ssh_identity,priority:1,where:use AND ssh_identity AND NOT adds;uniqueIndex:idx_secret_binding_delegate,priority:1,where:delegate" json:"targetKind" doc:"What the binding is for" enum:"project,harnessConfig,sandbox"`
	TargetID    string              `gorm:"column:target_id;not null;type:text;index:idx_secret_binding_target,priority:2;uniqueIndex:idx_secret_binding_variable,priority:2,where:use AND NOT adds AND NOT ssh_identity;uniqueIndex:idx_secret_binding_ssh_identity,priority:2,where:use AND ssh_identity AND NOT adds;uniqueIndex:idx_secret_binding_delegate,priority:2,where:delegate" json:"targetId" doc:"The project, harness config or discobox ID the binding is for"`
	Use         bool                `gorm:"column:use;not null;default:false" json:"use" doc:"The target may send the credential: it is delivered in envVar"`
	Delegate    bool                `gorm:"column:delegate;not null;default:false" json:"delegate" doc:"A discobox the binding covers may give the credential, to use, to the discoboxes it leads"`
	EnvName     string              `gorm:"column:env_name;not null;type:text;default:'';uniqueIndex:idx_secret_binding_variable,priority:3,where:use AND NOT adds AND NOT ssh_identity" json:"envVar,omitempty" doc:"Environment variable the credential's sentinel is delivered in; set when use is, unless sshIdentity is"`
	// Adds makes the binding an addition (ADR 26-11-03-329 §1): a use, on a
	// sandbox, by sentinel, with an expiry, that stacks on the plain use
	// binding applying in EnvName instead of shadowing it. A target holds
	// one plain use binding per variable and any number of additions.
	Adds bool `gorm:"column:adds;not null;default:false" json:"adds,omitempty" doc:"An addition: a use on a discobox, with or without expiry, that stacks on the binding delivering envVar instead of replacing or shadowing it"`
	// Routes narrow the secret's for this binding; none inherits them.
	Routes []SecretRoute `gorm:"column:routes;type:text;serializer:json" json:"routes,omitempty" doc:"Routes that narrow the secret's for this binding; empty inherits the secret's"`
	// Raw hands the discobox the value itself rather than a sentinel (ADR
	// 26-10-27-840): sandboxconfig.RawDeliveryEnv or RawDeliveryFile, empty
	// for a sentinel. Only for a use of a secret that allows it, made by a
	// person, or handed on under a delegation that passes the value on raw
	// (PassesOnRaw, ADR 26-12-09-907).
	Raw string `gorm:"column:raw;not null;type:text;default:''" json:"raw,omitempty" doc:"Hand the discobox the value itself: env puts it in envVar, file puts the path of a file holding it there; empty delivers a sentinel" enum:"env,file"`
	// DelegateRaw lets a discobox the delegation covers hand the value itself
	// on to the discoboxes it leads (ADR 26-12-09-907 §1). It is the
	// delegation's, apart from Raw: a lead may pass the value on raw while it
	// holds only a sentinel, or nothing, itself. Only a person sets it, only
	// on a delegation of a secret that allows raw.
	DelegateRaw bool       `gorm:"column:delegate_raw;not null;default:false" json:"delegateRaw,omitempty" doc:"A discobox the binding covers may hand the value itself on to the discoboxes it leads; needs delegate and a secret that allows raw"`
	ExpiresAt   *time.Time `gorm:"column:expires_at;index" json:"expiresAt,omitempty" doc:"When the binding lapses; absent never" format:"date-time"`
	ParentID    string     `gorm:"column:parent_id;not null;type:text;default:'';index" json:"parentId,omitempty" doc:"The delegate binding this one was handed on under"`
	RequestID   string     `gorm:"column:request_id;not null;type:text;default:''" json:"requestId,omitempty" doc:"The request this binding answered, when one did"`
	CreatedBy   string     `gorm:"column:created_by;not null;type:text;default:''" json:"createdBy,omitempty" doc:"Principal that made the binding"`
	CreatedAt   time.Time  `json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt   time.Time  `json:"updatedAt" doc:"Last update timestamp" format:"date-time"`
	// Revision advances on every write that moves updated_at, in the
	// statement itself (store.UpdateSecretBinding). It, not updated_at, is
	// the binding's generation: a coarse clock (Windows) gives two writes in
	// one tick the same timestamp, and a grant marked with it would read as
	// delivered at the older routes.
	Revision int64 `gorm:"column:revision;not null;default:1" json:"-"`

	Project *Project `gorm:"foreignKey:ProjectID" json:"-"`
}

// UseSlot is what a use fills on its target, and what everything that keys
// uses keys them by: the variable it delivers in, or, for an SSH identity,
// which delivers none, its key's secret. A target holds one plain use
// binding per slot, the narrowest binding per slot applies to a discobox
// (ADR 26-10-27-880 §2), additions stack per slot (ADR 26-11-03-329 §2), and
// a discobox holds one assignment row per slot.
type UseSlot struct {
	EnvName string
	// SSHKey is the secret of an SSH identity's slot; empty for a variable's.
	SSHKey string
}

// Compare orders slots: variables by name, then SSH identities by secret.
func (s UseSlot) Compare(o UseSlot) int {
	if c := strings.Compare(s.SSHKey, o.SSHKey); c != 0 {
		return c
	}
	return strings.Compare(s.EnvName, o.EnvName)
}

// UseSlot is the slot the binding's use fills.
func (b SecretBinding) UseSlot() UseSlot {
	if b.SSHIdentity {
		return UseSlot{SSHKey: b.SecretID}
	}
	return UseSlot{EnvName: b.EnvName}
}

// ClearUse takes the binding's use away, and with it the variable or SSH
// identity it delivered and its raw delivery.
func (b *SecretBinding) ClearUse() {
	b.Use, b.EnvName, b.Raw, b.SSHIdentity = false, "", "", false
}

func (SecretBinding) TableName() string { return "secret_bindings" }

func (b *SecretBinding) BeforeCreate(_ *gorm.DB) error {
	if b.ID == "" {
		var err error
		if b.ID, err = id.New(PrefixSecretBinding); err != nil {
			return err
		}
	}
	return nil
}

// RevisionMark is the binding's revision as a grant is marked with it (ADR
// 26-12-04-514 §2): what the pool is sent, and what a request's status and the
// listing name, each read from the stored row.
func (b *SecretBinding) RevisionMark() string {
	return strconv.FormatInt(b.Revision, 10)
}

// PassesOnRaw reports whether a discobox the binding covers may hand the
// value on raw under it (ADR 26-12-09-907 §1): it delegates, and a person
// let it pass the value on raw. Whether that discobox holds the value raw
// itself has no part in it.
func (b *SecretBinding) PassesOnRaw() bool {
	return b.Delegate && b.DelegateRaw
}

// Live reports whether the binding stands at now: present and unexpired. A
// binding handed on is live only while its parent is too, which the caller
// checks with the parent.
func (b *SecretBinding) Live(now time.Time) bool {
	return b.ExpiresAt == nil || now.Before(*b.ExpiresAt)
}

// PrefixSecretBindingEvent identifies one change in a binding's history.
const PrefixSecretBindingEvent = "bev"

// SecretBindingEvent is one change to a binding, as the append-only history
// records it (ADR 26-10-27-880 §6): written in the transaction that made the
// change, with who made it, why, and the binding as it then stood. Bindings
// are deleted outright, so this is what says, later, who could send a
// credential where and who allowed it.
type SecretBindingEvent struct {
	ID        string        `gorm:"primaryKey;type:text" json:"id" doc:"Event ID"`
	ProjectID string        `gorm:"column:project_id;not null;type:text;index" json:"projectId" doc:"Project ID"`
	BindingID string        `gorm:"column:binding_id;not null;type:text;index" json:"bindingId" doc:"The binding changed"`
	SecretID  string        `gorm:"column:secret_id;not null;type:text;index" json:"-"`
	Event     string        `gorm:"column:event;not null;type:text" json:"event" doc:"What happened; delivered is a raw binding's value reaching the discobox it covers, once per value; rebound is a binding taking a variable from a binding of another secret" enum:"created,updated,deleted,expired,delivered,rebound"`
	Actor     string        `gorm:"column:actor;not null;type:text" json:"actor" doc:"Who did it, or system"`
	Cause     string        `gorm:"column:cause;not null;type:text;default:''" json:"cause,omitempty" doc:"Why, when something caused it"`
	Binding   SecretBinding `gorm:"column:binding;type:text;serializer:json" json:"binding" doc:"The binding after the change; before it, for a delete or an expiry"`
	// Replaced is, for a rebound, the binding whose variable this one took,
	// as it stood before (ADR 26-11-19-927 §8). ReplacedBindingID and
	// ReplacedSecretID index it, so the event is in that binding's history,
	// and its secret's, too.
	Replaced          *SecretBinding `gorm:"column:replaced;type:text;serializer:json" json:"replaced,omitempty" doc:"For rebound, the binding replaced, as it stood before"`
	ReplacedBindingID string         `gorm:"column:replaced_binding_id;not null;type:text;default:'';index" json:"-"`
	ReplacedSecretID  string         `gorm:"column:replaced_secret_id;not null;type:text;default:'';index" json:"-"`
	// Seq orders the events of one binding's history, where At ties: the
	// binding's own and the rebounds that replaced it. A rebound's follows
	// both bindings' histories.
	Seq int64     `gorm:"column:seq;not null;default:0" json:"-"`
	At  time.Time `gorm:"column:at;not null;index" json:"at" doc:"When it happened" format:"date-time"`
}

func (SecretBindingEvent) TableName() string { return "secret_binding_events" }

func (e *SecretBindingEvent) BeforeCreate(_ *gorm.DB) error {
	if e.ID == "" {
		var err error
		if e.ID, err = id.New(PrefixSecretBindingEvent); err != nil {
			return err
		}
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	return nil
}

// SandboxSecretResolution is the result of resolving a sandbox sentinel: either a
// live grant (value populated) or a pending request awaiting approval.
type SandboxSecretResolution struct {
	Status    string
	Value     *SecretValue
	ExpiresAt *time.Time
	// SecretID is the secret an approved value is, which the pool's proxy
	// records on the request it swapped it into (ADR 26-10-01-240 §1).
	SecretID string
	// BindingID is, for a raw binding's value, the binding it was handed out
	// under (ADR 26-10-27-840).
	BindingID string
	// Revision is the secret's revision the value is of.
	Revision int64
	// ValueGeneration is the value's (Secret.ValueGeneration).
	ValueGeneration string
	// ReportScope is the rejection scope the sandbox's harness declares for
	// the variable the sentinel is bound to, which the pool's proxy holds its
	// reports to (ADR 26-10-13-595). Empty is every request.
	ReportScope []HarnessSecretRejectionRule
}

// SandboxSkills are the skills a sandbox was created with
// (SandboxManifest.Skills), one row a sandbox, and none for a sandbox created
// without any. They are a row of their own because the sandbox's row is
// written many times a minute and they never change: in it, SQLite would
// rewrite them with every write (ADR 26-12-02-624 §1). The row is inserted
// with its sandbox and deleted with it. It has no foreign key, since SQLite
// rebuilds the sandboxes table for some schema changes, and a cascade would
// empty this one.
type SandboxSkills struct {
	SandboxID string               `gorm:"primaryKey;column:sandbox_id;type:text"`
	Skills    sandboxconfig.Skills `gorm:"column:skills;not null;type:text;serializer:json"`
}

func (SandboxSkills) TableName() string { return "sandbox_skills" }

// SandboxInventory is what a sandbox's list reads last answered — its execs,
// services, tools, and each terminal's visible screen — as its sandbox agent
// posted it (ADR 26-10-11-657). The control plane answers those reads from it
// while the sandbox is not running.
//
// It is a row of its own rather than a column on Sandbox because it is large
// and read only for one sandbox at a time: on the sandbox row it would be
// loaded and returned by every listing. It is deleted with its sandbox.
type SandboxInventory struct {
	SandboxID string `gorm:"primaryKey;column:sandbox_id;type:text" json:"sandboxId" doc:"Sandbox the inventory is of"`
	ProjectID string `gorm:"column:project_id;not null;type:text;index" json:"projectId" doc:"Project ID"`
	// Digest is the sandbox agent's hash of the inventory's parts. The pool
	// agent reports an unchanged inventory by it alone.
	Digest string `gorm:"column:digest;not null;type:text" json:"digest" doc:"Sandbox-agent digest of the inventory's parts"`
	// Document is the inventory as the sandbox agent sent it, sealed: it holds
	// terminal content and the environment exec records carry.
	Document []byte `gorm:"column:document" json:"-"`
	// ObservedAt is when the sandbox last had this inventory, on its own
	// clock: when it was taken, or the last poll that found it unchanged.
	ObservedAt time.Time `gorm:"column:observed_at;not null" json:"observedAt" doc:"When the sandbox last had this inventory" format:"date-time"`
}

// SandboxModelUsage is the latest running total a pool's proxy reported for
// one sandbox and model, in one series (ADR 26-12-01-953 §5). The proxy's
// series names its rollup, which starts again as a new series when the pool
// is rebuilt or the sandbox's trail is purged, so the sandbox's total is the
// sum over its series: a sandbox moved to another pool keeps what the first
// one counted. It is deleted with its sandbox.
type SandboxModelUsage struct {
	SandboxID        string    `gorm:"primaryKey;column:sandbox_id;type:text" json:"sandboxId"`
	SeriesID         string    `gorm:"primaryKey;column:series_id;type:text" json:"seriesId"`
	Model            string    `gorm:"primaryKey;column:model;type:text" json:"model"`
	ProjectID        string    `gorm:"column:project_id;not null;type:text;index" json:"projectId"`
	Requests         int64     `gorm:"column:requests;not null;default:0" json:"requests"`
	InputTokens      int64     `gorm:"column:input_tokens;not null;default:0" json:"inputTokens"`
	CacheReadTokens  int64     `gorm:"column:cache_read_tokens;not null;default:0" json:"cacheReadTokens"`
	CacheWriteTokens int64     `gorm:"column:cache_write_tokens;not null;default:0" json:"cacheWriteTokens"`
	OutputTokens     int64     `gorm:"column:output_tokens;not null;default:0" json:"outputTokens"`
	ReasoningTokens  int64     `gorm:"column:reasoning_tokens;not null;default:0" json:"reasoningTokens"`
	ReportedAt       time.Time `gorm:"column:reported_at;not null" json:"reportedAt"`
}

// SandboxModelUsageTotal is one sandbox's model tokens as the API serves them:
// its SandboxModelUsage rows summed over their series, the task its pool last
// reported, and the time of that report (ADR 26-12-01-953 §5). Every report
// writes it, so it is a narrow row of its own and not a column of the wide
// sandboxes row. A sandbox that never had a usage has no row, and one whose
// usage emptied has a row with no model and no task. Locking the row puts one
// sandbox's reports in order (Store.RecordSandboxModelUsage). It is deleted
// with its sandbox.
type SandboxModelUsageTotal struct {
	SandboxID string `gorm:"primaryKey;column:sandbox_id;type:text" json:"sandboxId"`
	// Usage is a modelusage.Usage.
	Usage RawJSON `gorm:"column:usage;not null;type:text" json:"usage"`
}

// SecretPlanObservation is the newest subscription plan windows a response
// that spent the secret reported, across every pool (ADR 26-12-01-953 §8).
// The windows are the account's, shared by every sandbox signed in with it,
// so they are kept on the secret and never divided among sandboxes. A report
// replaces it only with a newer observation. It is deleted with its secret.
type SecretPlanObservation struct {
	SecretID   string                  `gorm:"primaryKey;column:secret_id;type:text" json:"secretId"`
	ProjectID  string                  `gorm:"column:project_id;not null;type:text;index" json:"projectId"`
	ObservedAt time.Time               `gorm:"column:observed_at;not null" json:"observedAt"`
	Windows    []modelusage.PlanWindow `gorm:"column:windows;type:text;serializer:json" json:"windows"`
}

// SecretPlan is a secret's plan windows as the API serves them.
type SecretPlan struct {
	ObservedAt time.Time               `json:"observedAt"`
	Windows    []modelusage.PlanWindow `json:"windows"`
}

// SandboxSecret is one sentinel a sandbox is delivered: the materialized form
// of a use binding that applies to it, never edited by a person. The sandbox is provisioned with the sentinel value; the
// proxy swaps it for the real value resolved from the referenced secret. The
// sentinel is non-secret but is not exposed through the API.
type SandboxSecret struct {
	ID        string `gorm:"primaryKey;type:text" json:"id" doc:"Stable assignment ID"`
	ProjectID string `gorm:"column:project_id;not null;type:text;index" json:"projectId" doc:"Project ID"`
	SandboxID string `gorm:"column:sandbox_id;not null;type:text;uniqueIndex:idx_sandbox_secret_variable,priority:1,where:NOT ssh_identity;uniqueIndex:idx_sandbox_secret_ssh_identity,priority:1,where:ssh_identity" json:"sandboxId" doc:"Sandbox ID"`
	// BindingID is the binding the row delivers: the narrowest use binding
	// for the row's slot that covers the sandbox (ADR 26-10-27-880 §2).
	BindingID string `gorm:"column:binding_id;not null;type:text;default:'';index" json:"bindingId" doc:"The binding delivered"`
	SecretID  string `gorm:"column:secret_id;not null;type:text;index;uniqueIndex:idx_sandbox_secret_ssh_identity,priority:2,where:ssh_identity" json:"secretId" doc:"Assigned secret ID"`
	EnvName   string `gorm:"column:env_name;not null;type:text;uniqueIndex:idx_sandbox_secret_variable,priority:2,where:NOT ssh_identity" json:"envName" doc:"Environment variable name injected into the sandbox"`
	// SSHIdentity is the row of an SSH identity binding, copied from it: its
	// sentinel is the pool's handle for the key its proxy authenticates with,
	// delivered nowhere in the sandbox, and EnvName is empty. Its slot is its
	// secret (UseSlot).
	SSHIdentity bool   `gorm:"column:ssh_identity;not null;default:false" json:"-"`
	Sentinel    string `gorm:"column:sentinel;not null;type:text;uniqueIndex" json:"-"`
	// Format is the template the sentinel was minted from. A rebind compares it
	// against the replacement secret's format to decide whether the sentinel can
	// be kept, which it must be able to do after the old secret row is gone.
	Format string `gorm:"column:format;type:text" json:"-"`
	// Raw is the delivery of a raw binding's row, copied from the binding
	// (ADR 26-10-27-840): its sentinel is then only the pool's handle for the
	// value and is never delivered into the sandbox.
	Raw string `gorm:"column:raw;not null;type:text;default:''" json:"-"`
	// RawDeliveredRevision is the secret revision whose value this row last
	// handed its pool, so the delivered event is recorded once per value.
	RawDeliveredRevision int64     `gorm:"column:raw_delivered_revision;not null;default:0" json:"-"`
	CreatedAt            time.Time `gorm:"autoCreateTime" json:"createdAt" doc:"Creation timestamp" format:"date-time"`
}

func (SandboxSecret) TableName() string { return "sandbox_secrets" }

// UseSlot is the slot the row delivers (SecretBinding.UseSlot).
func (s SandboxSecret) UseSlot() UseSlot {
	if s.SSHIdentity {
		return UseSlot{SSHKey: s.SecretID}
	}
	return UseSlot{EnvName: s.EnvName}
}

func (s *SandboxSecret) BeforeCreate(_ *gorm.DB) error {
	if s.ID == "" {
		var err error
		s.ID, err = id.New(id.PrefixSandboxSecret)
		if err != nil {
			return err
		}
	}
	return nil
}

// SecretRejection records a credential an upstream refused, which the proxy's
// retry could not save and this side cannot renew (ADR 0132 §4). It is live
// state rather than history: one row per secret and destination, cleared when
// the credential is replaced or starts working again.
//
// Its key is that pair rather than a generated ID. Nothing addresses a
// rejection — the window reads them as a list and acts on the secret — and a
// surrogate key would let the same credential be condemned twice for the same
// host, which is the one thing the table must not hold.
type SecretRejection struct {
	ProjectID string `gorm:"column:project_id;primaryKey;type:text" json:"projectId" doc:"Project ID"`
	SecretID  string `gorm:"column:secret_id;primaryKey;type:text;index" json:"secretId" doc:"Secret whose value was refused"`
	// Host is the destination that refused it, normalized the way every other
	// host on this model is. A credential good for one host and dead at another
	// is two different facts, and the row says which one this is.
	Host string `gorm:"column:host;primaryKey;type:text" json:"host" doc:"Destination host that refused the credential"`
	// Reason is why a person is needed: see SecretRejectionReasons.
	Reason string `gorm:"column:reason;not null;type:text" json:"reason" doc:"Why the rejection needs a person rather than another attempt" enum:"unrefreshable,refresh-failed,rejected-after-refresh"`
	// SandboxID is where it was last seen, kept for the report rather than
	// for matching: a harness credential fails in every sandbox on that
	// harness, and naming the most recent one is how somebody finds their way
	// to it.
	SandboxID string `gorm:"column:sandbox_id;not null;type:text;default:'';index" json:"sandboxId,omitempty" doc:"Sandbox that most recently saw the rejection"`
	// Count is how many times this has been reported. The proxy coalesces its
	// reports, so this counts minutes of failure rather than requests.
	Count       int64     `gorm:"column:count;not null;default:0" json:"count" doc:"How many times the rejection has been reported"`
	FirstSeenAt time.Time `gorm:"column:first_seen_at;not null" json:"firstSeenAt" doc:"When the credential was first refused" format:"date-time"`
	LastSeenAt  time.Time `gorm:"column:last_seen_at;not null" json:"lastSeenAt" doc:"When it was most recently refused" format:"date-time"`

	// Secret, HarnessConfigID and the rest are filled in on read: what the
	// window needs to name the credential and offer the remedy that fits it.
	// They are derived rather than stored for the reason the harness is not a
	// column — the answer belongs to the secret and its bindings, and a copy
	// here would be a second writer of it.
	SecretName        string `gorm:"-" json:"secretName,omitempty" doc:"Name of the refused secret"`
	SecretType        string `gorm:"-" json:"secretType,omitempty" doc:"Type of the refused secret" enum:"token,oauth,ssh-key"`
	EnvName           string `gorm:"-" json:"envName,omitempty" doc:"Environment variable the credential is delivered in, when one names it"`
	HarnessConfigID   string `gorm:"-" json:"harnessConfigId,omitempty" doc:"A harness config that binds this credential at a variable it declares for one, or whose sign-in holds it, when one does"`
	HarnessConfigName string `gorm:"-" json:"harnessConfigName,omitempty" doc:"Display name of that harness config"`
	// HarnessConfigIDs is every config that owns the secret, in ID order,
	// HarnessConfigID first, when more than one does: a refusal shows on the
	// boxes of each (ADR 26-12-18-506 §4), in the console as in the event
	// stream. With one owner it is left out, since a client from before the
	// field refuses a response carrying it.
	HarnessConfigIDs []string `gorm:"-" json:"harnessConfigIds,omitempty" doc:"Every harness config that binds this credential at a variable it declares for one, or whose sign-in holds it, when more than one does"`

	Project *Project `gorm:"foreignKey:ProjectID" json:"-"`
}

func (SecretRejection) TableName() string { return "secret_rejections" }

// SandboxSuspendReceipt makes completion idempotent even when a pool loses
// its callback response. Receipts live until the sandbox is purged.
type SandboxSuspendReceipt struct {
	SandboxID string `gorm:"primaryKey"`
	RequestID string `gorm:"primaryKey"`
}

// VerifiedBundle records a successful whiteout check of one immutable image.
// The index digest of a multi-platform bundle is not a verification key.
type VerifiedBundle struct {
	Digest string `gorm:"primaryKey"`
}

// AllModels returns all persisted model types.
func AllModels() []any {
	return []any{
		&User{},
		&Project{},
		&ProjectMember{},
		&ServerState{},
		&VerifiedBundle{},
		&EncryptionKey{},
		&HarnessConfig{},
		&Sandbox{},
		&SandboxProviderInstance{},
		&Pool{},
		&Secret{},
		&SecretRequest{},
		&SecretRefreshRequest{},
		&SecretBinding{},
		&SecretBindingEvent{},
		&SandboxSecret{},
		&SandboxInventory{},
		&SandboxSkills{},
		&SandboxManagedSkills{},
		&SandboxSkillRevision{},
		&SandboxSourceReset{},
		&SandboxModelUsage{},
		&SandboxModelUsageTotal{},
		&SecretPlanObservation{},
		&SandboxSuspendReceipt{},
		&SSHKey{},
		&ProjectSkillsSource{},
		&ProjectGateway{},
		&Peer{},
		&OIDCIssuer{},
		&OIDCRule{},
		&SecretRejection{},
		&HostTrustRequest{},
		&AdoptionRequest{},
		&APIAccessRequest{},
		&HostTrust{},
		&SandboxEvent{},
		&SandboxEventLog{},
	}
}

// SecretGrantReceipt is the immutable decision snapshot, with no credential
// material. It preserves attribution and effective limits after later edits.
type SecretGrantReceipt struct {
	BindingID  string `json:"bindingId"`
	RequestID  string `json:"requestId,omitempty"`
	SecretID   string `json:"secretId"`
	SecretName string `json:"secretName"`
	SandboxID  string `json:"sandboxId"`
	EnvVar     string `json:"envVar"`
	// Raw is the delivery when the grant handed over the value itself
	// (ADR 26-12-09-907 §4), empty for a sentinel.
	Raw        string          `json:"raw,omitempty" enum:"env,file"`
	ParentID   string          `json:"parentId"`
	Actor      string          `json:"actor"`
	At         time.Time       `json:"at"`
	ExpiresAt  *time.Time      `json:"expiresAt,omitempty"`
	RouteLists [][]SecretRoute `json:"routeLists"`
}
