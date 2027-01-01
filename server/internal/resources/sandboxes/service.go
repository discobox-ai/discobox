package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"

	"golang.org/x/sync/semaphore"

	"github.com/discobox-ai/discobox/pkg/sourcecache"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/randomname"
	"github.com/discobox-ai/discobox/pkg/requestprogress"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/reconcile"

	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/x/id"

	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// Service owns sandbox API behavior, orchestration, provider catalog state, and
// sandbox auth dependencies.
type Service struct {
	powerLocks       sync.Map // Per-sandbox admission and retry dispatch, released between attempts.
	store            *store.Store
	engine           *reconcile.Engine
	sandboxProviders *sandbox.ProviderManager
	defaultUserID    string
	// archiveRetention is the server-wide default retention for archived
	// sandboxes; zero leaves DefaultArchiveRetention in force.
	archiveRetention time.Duration
	// serverPeerID is this server's own peer ID, the <server> of the
	// discobox://<server>/<discobox> address a sandbox is started with. Empty
	// when the server is not reachable at it, and then no address is given.
	serverPeerID string
	// secrets prepares the bindings a create gives the new discobox, which
	// holds a discobox giving them to what it was delegated (ADR
	// 26-10-27-880 §3).
	secrets *resourcesecrets.Service
	// release answers the bundles the release names that every delivered
	// sandbox is pinned to: the platform and the agent (ADR 26-10-16-423 §7,
	// ADR 26-10-24-953 §2). Nil pins none.
	release ReleaseBundles
	// childHolds is every open request of a sandbox to its child, ended when
	// the authority it was admitted under changes.
	childHolds *auth.Holds
}

// ReleaseBundles is what the release's bundles are pinned to.
type ReleaseBundles interface {
	// CurrentRelease resolves the release's references, at most as stale as
	// the resolver keeps them; each zero when the server names none.
	CurrentRelease(ctx context.Context) (services.ReleasePins, error)
	// LatestRelease is what the references last resolved to, without asking
	// again; each zero when it has not resolved.
	LatestRelease() services.ReleasePins
}

func NewService(store *store.Store, manager *sandbox.ProviderManager, defaultUserID string, engine *reconcile.Engine) *Service {
	svc := &Service{
		store:            store,
		engine:           engine,
		sandboxProviders: manager,
		defaultUserID:    defaultUserID,
		childHolds:       auth.NewHolds(childAuthorities{store: store}, childRecheckInterval),
	}
	return svc
}

// JobConcurrency caps the reconcile types that carry a box's own operations,
// each on one server: Sandbox its create, start, stop, delete and repair,
// Power its idle power-down and scheduled wake. Each runs once per box and
// spends most of its time on the box's provider, so a provider call that hangs
// holds a slot until it returns. Zero leaves a type at the engine's
// DefaultConcurrency.
type JobConcurrency struct {
	Sandbox int
	Power   int
}

// RegisterJobs installs the sandbox reconciler, and the one that delivers a
// sandbox's sentinels when a secret's routes change, on the level-triggered
// reconcile engine.
func (s *Service) RegisterJobs(concurrency JobConcurrency) error {
	if s.engine == nil {
		return errors.New("reconcile engine is required")
	}
	// A create waits out a pool that does not answer, retried for up to
	// createPoolWaitCap on one that has served before and with no ceiling
	// otherwise, and each attempt holds its slot for the provider's wait for the host.
	// Partitioned by pool, one pool's boxes take at most half the slots, so a
	// pool that stays down cannot stall every other pool's boxes. A single
	// slot has no other half to keep, and the engine refuses to partition it.
	sandboxOptions := []reconcile.RegisterOption{reconcile.WithConcurrency(concurrency.Sandbox), reconcile.WithErrorType(sandbox.ReconcileErrorType)}
	if concurrency.Sandbox != 1 {
		sandboxOptions = append(sandboxOptions, reconcile.WithPartitionKey(store.SandboxPoolKey))
	}
	if err := s.engine.Register(SandboxResourceType, &sandboxReconcileJob{SandboxReconciler: s.NewSandboxReconciler(), service: s}, sandboxOptions...); err != nil {
		return err
	}
	if err := s.engine.Register(SentinelsResourceType, s.NewSentinelReconciler(), reconcile.WithPartitionKey(store.SandboxPoolKey), reconcile.WithErrorType(sandbox.ReconcileErrorType)); err != nil {
		return err
	}
	if err := s.engine.Register(SandboxProxyPolicyResourceType, &sandboxProxyPolicyReconciler{store: s.store, providers: s.sandboxProviders}, reconcile.WithPartitionKey(store.SandboxPoolKey), reconcile.WithErrorType(sandbox.ReconcileErrorType)); err != nil {
		return err
	}
	if err := s.engine.Register(SandboxPowerResourceType, &sandboxPowerReconciler{store: s.store, providers: s.sandboxProviders, now: time.Now}, reconcile.WithConcurrency(concurrency.Power), reconcile.WithErrorType(sandbox.ReconcileErrorType)); err != nil {
		return err
	}
	// Applies the sandbox events' retention (ADR 26-10-29-316 §4).
	if err := s.engine.Register(SandboxEventPruneResourceType, &sandboxEventPruneReconciler{store: s.store, now: time.Now}); err != nil {
		return err
	}
	// Moves and merges the sandboxes' reports and corrects their events
	// (ADR 26-12-31-025 §5).
	return s.engine.Register(SandboxReportsResourceType, &sandboxReportsReconciler{store: s.store})
}

// SetArchiveRetention records the server-wide default retention for archived
// sandboxes. Projects that have set their own are unaffected; see
// WithArchiveRetention.
func (s *Service) SetArchiveRetention(retention time.Duration) {
	s.archiveRetention = retention
}

// SetServerPeerID records this server's peer ID, which names it in the address
// a sandbox is started with; see WithServerPeerID.
func (s *Service) SetServerPeerID(id string) {
	s.serverPeerID = strings.TrimSpace(id)
}

// SetSecrets gives the service the credential broker a create's bindings
// are prepared by.
func (s *Service) SetSecrets(secrets *resourcesecrets.Service) {
	s.secrets = secrets
}

// SetReleaseBundles gives the service what pins a sandbox to the release's
// bundles.
func (s *Service) SetReleaseBundles(release ReleaseBundles) {
	s.release = release
}

// SandboxProviderCatalogItem describes a registered sandbox provider type.
type SandboxProviderCatalogItem struct {
	ID           string
	Name         string
	Icon         string
	Description  string
	Capabilities ProviderStatus
	ConfigFields []ProviderConfigField
}

// ListSandboxes answers with the project's discoboxes.
func (s *Service) ListSandboxes(ctx context.Context, projectID, sourceRoot string, originKeys []string, tags []sandboxmeta.Selector, parent string) ([]model.Sandbox, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	sandboxes, err := s.store.ListSandboxes(ctx, projectID, sourceRoot, originKeys, parent)
	if err != nil {
		return nil, err
	}
	return matchingTags(sandboxes, tags), nil
}

// generatedNameAttempts bounds the handles a create that names none draws
// before giving up with 503: each is refused only by a sandbox already holding
// it, which is rare even in a crowded project (ADR 26-11-19-859).
const generatedNameAttempts = 8

func (s *Service) CreateSandbox(ctx context.Context, projectID string, input services.CreateSandboxBody) (*model.Sandbox, error) {
	// An omitted config is an empty one (ADR 26-11-19-859).
	config := input.Config.Value
	if principal, _ := auth.PrincipalFromContext(ctx); principal.Type == auth.PrincipalTypeWorkload && (len(input.Bindings) > 0 || len(config.Secrets) > 0 || input.DiscoboxApi.Set) {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "a workload cannot set sandbox secrets, bindings or DiscoboxAPI")
	}
	if err := refuseMoreAccess(ctx,
		accessAsked{"secrets", len(config.Secrets) > 0},
		accessAsked{"secret bindings", len(input.Bindings) > 0},
		accessAsked{"discobox API access", input.DiscoboxApi.Or(false)},
		accessAsked{"egress level and passthrough", config.Egress.Set},
	); err != nil {
		return nil, err
	}
	// The name, description and tags the sandbox is created with are its meta
	// file's first content, so they are checked as a meta change is, the name
	// normalized as a change's is, before anything is created (ADR 0136,
	// ADR 26-11-16-207 §3). The name is the meta name, not config.Name, the
	// handle, and is not checked against any other box's.
	metaName := sandboxmeta.NormalizeName(config.MetaName.Or(""))
	tags := map[string]string(config.Tags.Or(nil))
	if err := (sandboxmeta.Meta{Name: metaName, Description: config.Description.Or(""), Tags: tags}).Validate(); err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if len(tags) == 0 {
		tags = nil
	}
	var metaNamePtr *string
	if metaName != "" {
		metaNamePtr = &metaName
	}
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	poolID := services.OptStringPtr(input.PoolId)
	if poolID == nil && project.DefaultPoolID != "" {
		id := project.DefaultPoolID
		poolID = &id
	}
	if poolID == nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "sandbox pool is required")
	}
	pool, err := s.store.GetPool(ctx, projectID, *poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	providerInstance, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, apperrors.NotFound(err, "provider instance not found")
	}
	// A pool whose provider type this server cannot build is never converged,
	// so a sandbox placed on it would never be built: it takes none, as its
	// provider takes no new pools (ADR 26-12-03-800 §3).
	if s.sandboxProviders != nil && !s.sandboxProviders.Buildable(providerInstance.Type) {
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("pool %q is on provider instance %q of type %q, which this server does not run, and takes no new sandboxes", pool.Name, providerInstance.Name, providerInstance.Type))
	}
	cpuVCPUs, memoryBytes, err := s.resolveSandboxSize(providerInstance, pool, config.CpuVcpus.Or(0), config.MemoryBytes.Or(0))
	if err != nil {
		return nil, err
	}
	harnessConfigID, err := s.resolveHarnessConfigID(ctx, project, config.HarnessConfigId, input.HarnessName)
	if err != nil {
		return nil, err
	}

	// A create that names no handle is given one the server draws, and draws
	// again when the index refuses it (ADR 26-11-19-859); a named one is kept
	// as given, and checked as an update's is.
	name, named := config.Name.Get()
	if named {
		if err := s.checkSandboxName(ctx, projectID, name); err != nil {
			return nil, err
		}
	} else if name, err = randomname.Generate(); err != nil {
		return nil, fmt.Errorf("draw sandbox name: %w", err)
	}
	// A discobox a sandbox creates is created as the user who created that
	// sandbox (ADR 0140 §4).
	userID := s.defaultUserID
	if actingUserID, err := auth.ActingUserID(ctx); err == nil {
		userID = actingUserID
	}
	// The sandbox creating this one, when a sandbox is (ADR 26-09-24-630 §1).
	var createdBySandboxID *string
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox {
		if len(config.Secrets) > 0 {
			// Inline secrets put a value inside the new discobox where anything
			// in it can read it. A sandbox gives another discobox a secret it
			// was delegated, as a binding and a sentinel (bindings, below).
			return nil, apperrors.NewStatusError(http.StatusForbidden,
				"a discobox gives a new discobox a secret through bindings, never its value")
		}
		createdBySandboxID = &principal.SandboxID
	}
	sandboxID, err := id.New(id.PrefixSandbox)
	if err != nil {
		return nil, err
	}
	sourceCodeReferences := model.SourceCodeReferences(nil)
	if refs, ok := config.SourceCodeReferences.Get(); ok {
		sourceCodeReferences = services.SourceCodeReferencesToModel(refs)
	}
	var source *model.GitSource
	if inputSource, ok := config.Source.Get(); ok {
		converted := services.GitSourceToModel(inputSource)
		source = &converted
	}
	features, err := services.SandboxFeaturesToModel(config.Features.Value)
	if err != nil {
		return nil, err
	}
	skillsSources := services.SandboxSkillsSourcesToModel(config.SkillsSources)
	if err := validateSkillsSources(source, sourceCodeReferences, skillsSources); err != nil {
		return nil, err
	}
	services.DefaultGitSourceSlugs(source, sourceCodeReferences)
	var sourceRoot *string
	if root := source.Root(); root != "" {
		sourceRoot = &root
	}
	origin := services.OriginToModel(input.Origin)
	var originKey *string
	if key := model.SandboxOriginKey(origin, source); key != "" {
		originKey = &key
	}
	if err := resolveSourceDelivery(sandboxID, source, sourceCodeReferences, origin); err != nil {
		return nil, err
	}
	ownSourceCaches(ctx, userID, source, sourceCodeReferences)
	git := services.SandboxGitToModel(config.Git)
	skills, err := services.SandboxSkillsToModel(config.Skills)
	if err != nil {
		return nil, err
	}
	harnessConfig, err := s.store.GetHarnessConfig(ctx, projectID, harnessConfigID)
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	// The sandbox runs on its pool's platform and is the kind of box its pool
	// runs: a harness is a bundle, whose steps select the platform they run
	// on, and rules no pool out (ADR 26-10-16-423 §2, ADR 26-11-01-122). A
	// pool whose agent has not declared its platform yet answers none, and
	// the sandbox takes it when it is placed (store.SchedulablePoolForSandbox).
	sandboxPlatform := pool.Platform
	// The account boot creates, and the one the pool agent chowns a source tree
	// to before the sandbox exists; a user it cannot create with a usable uid
	// is refused here rather than failing, or landing on root, later (ADR 0141).
	// The ids are the sandbox's guest's: Linux's, or macOS's from 501 (ADR
	// 26-11-12-060); a platform whose account has no ids refuses any user but
	// its one account (ADR 0145 §5). A pool that has not declared its platform
	// is judged as Linux, as the CLI judges it.
	accountOS := sandboxPlatform.OS
	if accountOS == "" {
		accountOS = platform.Linux
	}
	user := services.SandboxUserToModel(config.User)
	if !sandboxuser.Named(user.User()) {
		// No account named, or one naming nothing (empty, or only blank
		// strings, which boot reads as no user): an ordinary account, never the
		// image's own user, which is root on the built-in image (ADR
		// 26-11-19-859). Which one is the guest's, so a pool that has not said
		// what its sandboxes run is waited for rather than judged as Linux:
		// a Linux account recorded on a box placed on another platform would
		// be refused there.
		if sandboxPlatform.OS == "" {
			return nil, apperrors.NewStatusError(http.StatusServiceUnavailable,
				"the pool has not yet said which operating system its sandboxes run, which decides the account a sandbox with no user is given; try again shortly, or name the user")
		}
		if account, ok := sandboxuser.DefaultAccount(sandboxPlatform.OS); ok {
			user = services.SandboxUserFieldsFrom(account)
		}
	}
	if err := user.ValidateAccount(accountOS); err != nil {
		return nil, err
	}
	if err := validateSourceWorkingDirectory(source, sandboxPlatform); err != nil {
		return nil, err
	}
	if err := validateSourceDirectories(source, sourceCodeReferences, sandboxPlatform); err != nil {
		return nil, err
	}
	// Every registered harness can run (ADR 26-11-02-152 §1). A sandbox is
	// pinned to its harness config's bundle, by digest: the tag is rebuilt in
	// place by dev workflows, so it alone does not say which bundle this
	// sandbox applies (ADR 0016 §1).
	harnessPins, err := createHarnessPins(harnessConfig)
	if err != nil {
		return nil, err
	}
	// Every box applies the platform, whatever its harness, and is placed
	// with the agent: both are pinned here and moved only by a re-pin (ADR
	// 26-10-16-423 §7, ADR 26-10-24-953 §2). A bundle the server names and
	// cannot resolve fails the create rather than leave a box pinned to none,
	// and a box on a bundle needs both.
	release, err := s.currentRelease(ctx)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadGateway, err.Error())
	}
	if harnessPins.Bundle.Reference != "" && release.Platform.Digest == "" {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "this server names no platform bundle, which every discobox on a harness bundle applies")
	}
	if harnessPins.Bundle.Reference != "" && release.Agent.Digest == "" {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "this server names no agent bundle, which every discobox on a harness bundle is placed with")
	}
	sandbox := &model.Sandbox{
		ID:                 sandboxID,
		ProjectID:          projectID,
		CreatedByUserID:    userID,
		CreatedBySandboxID: createdBySandboxID,
		PoolID:             pool.ID,
		Platform:           sandboxPlatform,
		Name:               name,
		Description:        services.OptStringPtr(config.Description),
		// Recorded from the start, so the first listing and the created event
		// carry them. Left unobserved, which the sandbox's first report of its
		// meta file replaces.
		Tags:     tags,
		MetaName: metaNamePtr,
		SandboxManifest: model.SandboxManifest{
			HarnessConfigID:       &harnessConfigID,
			Model:                 services.OptStringPtr(config.Model),
			ModelServiceTier:      services.OptStringPtr(config.ModelServiceTier),
			ModelReasoningLevel:   services.OptStringPtr(config.ModelReasoningLevel),
			Prompt:                config.Prompt,
			HarnessManifestDigest: harnessPins.ManifestDigest,
			Env:                   map[string]string(config.Env.Or(nil)),
			Source:                source,
			SourceCodeReferences:  sourceCodeReferences,
			UserName:              user.Name,
			UserUID:               user.UID,
			UserGID:               user.GID,
			UserGroupName:         user.GroupName,
			UserAdditionalGroups:  user.AdditionalGroups,
			HomeDirectory:         user.HomeDirectory,
			GitUserName:           git.UserName,
			GitUserEmail:          git.UserEmail,
			Skills:                skills,
			SkillsSources:         skillsSources,
			Features:              features,
			CPUVCPUs:              cpuVCPUs,
			MemoryBytes:           memoryBytes,
		},
		SourceRoot: sourceRoot,
		Origin:     origin,
		OriginKey:  originKey,
	}
	sandbox.SetPins(release.Platform, harnessPins.Bundle)
	if release.Platform.Digest != "" {
		sandbox.SetAgentPin(release.Agent)
	}
	if level, ok := config.Egress.Get(); ok {
		if sandbox.Egress, err = services.EgressPolicyToModel(level); err != nil {
			return nil, err
		}
	}
	// Whether the new discobox may call the discobox API (ADR 26-10-27-880
	// §9). A discobox creating one passes on only what it has. The flag is not
	// confined to credentials it holds: a discobox with it may create children
	// on any harness config in the project, and each runs with its harness
	// config's credentials.
	if sandbox.DiscoboxAPI = input.DiscoboxApi.Or(false); sandbox.DiscoboxAPI && createdBySandboxID != nil {
		creator, err := s.store.GetSandbox(ctx, projectID, *createdBySandboxID)
		if err != nil {
			return nil, apperrors.NotFound(err, "the creating discobox was not found")
		}
		if !creator.DiscoboxAPI {
			return nil, apperrors.NewStatusError(http.StatusForbidden,
				"a discobox gives the discobox API only when it has it itself")
		}
	}
	// Any caller allowed to create the sandbox may create it protected
	// (ADR 26-12-21-993 §2): a discobox creating one would be its parent.
	sandbox.Protected = input.Protected.Or(false)
	if createdBySandboxID != nil {
		if err := s.refuseWiderThanCreator(ctx, *createdBySandboxID, sandbox); err != nil {
			return nil, err
		}
	}
	var prepared resourcesecrets.SandboxBindings
	if len(input.Bindings) > 0 {
		if s.secrets == nil {
			return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "this server cannot give a new discobox bindings")
		}
		if prepared, err = s.secrets.PrepareSandboxBindings(ctx, projectID, sandbox, input.Bindings); err != nil {
			return nil, err
		}
	}
	// The variables the create gives the sandbox itself, which a binding of
	// the harness config or the project for the same variable gives way to
	// (ADR 26-10-27-880 §2).
	ownEnvs := map[string]struct{}{}
	for _, binding := range prepared.Bindings {
		if binding.Use && !binding.SSHIdentity {
			ownEnvs[binding.EnvName] = struct{}{}
		}
	}
	for _, in := range config.Secrets {
		env := strings.TrimSpace(in.Env)
		if _, dup := ownEnvs[env]; dup {
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				fmt.Sprintf("%s is given to the new discobox twice; one environment variable carries one credential", env))
		}
	}
	inlineSecrets, inline, err := inlineSandboxBindings(ctx, projectID, sandbox, config.Secrets)
	if err != nil {
		return nil, err
	}
	sandbox.SourceDeliveries = map[string]sourcecache.Delivery{}
	for _, entry := range clientDeliveredSources(sandbox) {
		if entry.source.CacheKey != nil && strings.HasPrefix(*entry.source.CacheKey, "remote/") && entry.source.Slug != nil {
			sandbox.SourceDeliveries[*entry.source.Slug] = sourcecache.Delivery{Status: "pending"}
		}
	}
	var followed *sandboxconfig.SkillMutation
	if initial, ok := config.FollowedSkills.Get(); ok {
		converted, err := services.Convert[sandboxconfig.SkillMutation](&initial)
		if err != nil {
			return nil, err
		}
		zero := int64(0)
		converted.Operation, converted.ExpectedRevision = "follow", &zero
		if _, err := (sandboxconfig.ManagedSkillSet{}).Mutate(converted); err != nil {
			return nil, apperrors.NewStatusError(http.StatusUnprocessableEntity, err.Error())
		}
		followed = &converted
	}
	for attempt := 1; ; attempt++ {
		// Each attempt records its own copy: a refused one rolled back its
		// transaction but not what it did to the row it was handed (its
		// generation).
		row := *sandbox
		created, err := s.createSandboxIntent(ctx, &row, inlineSecrets, inline, prepared, followed)
		if !errors.Is(err, store.ErrSandboxNameTaken) {
			if err == nil {
				err = s.warnRawWithheld(ctx, created)
				created.Warnings = append(created.Warnings, s.signedOutWarnings(ctx, created, harnessConfig)...)
			}
			return created, err
		}
		if named {
			// Taken since the check above, by a create that raced this one.
			return nil, sandboxNameTaken(sandbox.Name)
		}
		if attempt == generatedNameAttempts {
			return nil, apperrors.NewStatusError(http.StatusServiceUnavailable,
				"every sandbox name drawn for this sandbox is taken in this project; try again, or name it")
		}
		if sandbox.Name, err = randomname.Generate(); err != nil {
			return nil, fmt.Errorf("draw sandbox name: %w", err)
		}
	}
}

// warnRawWithheld says which of a new discobox's secrets it starts without
// because its creator, or one leading it, is not the project's admin and the
// secret is delivered as the value itself (ADR 26-12-14-049 §3). The handover
// is what refuses it; this is how whoever made it hears.
func (s *Service) warnRawWithheld(ctx context.Context, created *model.Sandbox) error {
	may, err := s.store.WithPrimaryRead().MayHoldRawValue(ctx, created)
	if err != nil || may {
		return err
	}
	assignments, err := s.store.WithPrimaryRead().ListSandboxSecrets(ctx, created.ProjectID, created.ID)
	if err != nil {
		return err
	}
	for _, assignment := range assignments {
		if assignment.Raw != "" {
			created.Warnings = append(created.Warnings, assignment.EnvName+" is left out: a discobox of a project member is never given a secret's value itself")
		}
	}
	return nil
}

// signedOutWarnings is what the answer to a create or an import says when the
// new discobox's harness needs a sign-in and nothing delivers it one (ADR
// 26-12-22-640 §5): one warning, or none. It is not stored. The discobox
// exists by now, so a check that fails is logged, never the request's failure.
func (s *Service) signedOutWarnings(ctx context.Context, created *model.Sandbox, config *model.HarnessConfig) []string {
	primary := s.store.WithPrimaryRead()
	bindings, err := primary.ResolveSandboxBindings(ctx, created, time.Now())
	if err == nil {
		var mayHoldRaw bool
		if mayHoldRaw, err = primary.MayHoldRawValue(ctx, created); err == nil {
			delivered := services.DeliveredVariables(bindings, mayHoldRaw)
			for name, value := range created.Env {
				if value != "" {
					delivered = append(delivered, name)
				}
			}
			if signIn := services.JudgeHarnessSignIn(config, delivered); signIn.SignedOut() {
				return []string{signIn.Warning()}
			}
			return nil
		}
	}
	slog.WarnContext(ctx, "cannot tell whether a new discobox's harness has a login",
		"sandboxId", created.ID, "harnessConfigId", config.ID, "error", err)
	return nil
}

// sandboxNameTaken is the 409 a create or an update naming a handle another
// sandbox in the project holds is refused with.
func sandboxNameTaken(name string) error {
	return apperrors.NewStatusError(http.StatusConflict,
		fmt.Sprintf("a sandbox named %q already exists in this project", name))
}

// createHarnessPins is what a sandbox created on config is pinned to: its
// bundle (services.HarnessConfigPins). A config with none was registered
// before bundles, and one whose bundle has no digest
// is a development bundle no pool has built yet: no box can apply either.
func createHarnessPins(config *model.HarnessConfig) (services.HarnessPins, error) {
	pins, ok := services.HarnessConfigPins(config)
	switch {
	case ok:
		return pins, nil
	case pins.Bundle.Reference != "":
		return services.HarnessPins{}, apperrors.NewStatusError(http.StatusServiceUnavailable,
			fmt.Sprintf("harness %q's bundle %s has not been built yet: a pool's daemon builds a development bundle once the pool is ready, and the harness follows it then", config.Slug, pins.Bundle.Reference))
	default:
		return services.HarnessPins{}, apperrors.NewStatusError(http.StatusConflict,
			fmt.Sprintf("harness %q was registered before bundles, and no harness runs as an image any more: register its bundle with `discobox admin harness update %s --bundle <reference>`", config.Slug, config.Slug))
	}
}

// refuseOtherPlatform refuses a sandbox of sandboxPlatform on a pool that
// hosts another, with the platforms as the reason (ADR 0145 §1). It is the
// placement check as import makes it, for a sandbox whose platform its tree
// already fixed, before anything is written. A pool that has not declared
// what it hosts is not refused here: one whose agent has not reported yet — a
// new machine's, which is where a transfer usually goes — is waited for by
// the provider's placement (store.SchedulablePoolForSandbox), which checks the
// platform once it is declared, and refuses a pool that never declares one,
// before the tree is read (ADR 0145 §8).
func refuseOtherPlatform(sandboxPlatform platform.Platform, pool *model.Pool) error {
	if pool.Platform.IsZero() {
		return nil
	}
	if err := platform.Place(sandboxPlatform, pool.Platform); err != nil {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("pool %q: %v", pool.Name, err))
	}
	return nil
}

// resolveHarnessConfigID is which harness a sandbox runs: what the request
// names, else the project default, else nothing — which is an error (ADR 0048).
//
// The chain does not end at the built-in `shell`. Ending there would answer a
// project with a harness configured and no default set with a shell, which is
// indistinguishable from a working setup until you are inside the sandbox
// wondering where the harness went.
func (s *Service) resolveHarnessConfigID(ctx context.Context, project *model.Project, harnessConfigID, harnessName services.OptString) (string, error) {
	if project == nil {
		return "", fmt.Errorf("project is required")
	}
	if id, ok := harnessConfigID.Get(); ok && id != "" {
		config, err := s.store.GetHarnessConfig(ctx, project.ID, id)
		if err != nil {
			return "", apperrors.NotFound(err, "harness config not found")
		}
		return config.ID, nil
	}
	name, ok := harnessName.Get()
	if ok && strings.TrimSpace(name) != "" {
		config, err := s.store.GetHarnessConfigBySelector(ctx, project.ID, strings.TrimSpace(name))
		if err != nil {
			return "", apperrors.NotFound(err, "harness config not found")
		}
		return config.ID, nil
	}
	// No explicit selector: pin the project default so the sandbox always carries a
	// concrete harness config. Resolving the harness at create time is what makes its
	// required-secret gate and binding materialization apply to `run .`.
	if strings.TrimSpace(project.DefaultHarnessConfigID) != "" {
		config, err := s.store.GetHarnessConfig(ctx, project.ID, project.DefaultHarnessConfigID)
		if err == nil {
			return config.ID, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return "", apperrors.NotFound(err, "harness config not found")
		}
		// The default was deleted. That is an absent default like any other.
	}
	return "", apperrors.NewStatusError(http.StatusConflict,
		"no harness given and this project has no default; pass --harness, or set one with `discobox admin harness set-default <harness>`")
}

// GetSandbox reads every committed write, never a lagging replica: the answer
// carries the power revision a later start is conditional on, and an old one
// would have that start refused over an instruction older than the read.
func (s *Service) GetSandbox(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	sandbox, err := s.store.GetSandbox(ctx, projectID, sandboxID, store.SandboxFromCurrentRead())
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	return sandbox, nil
}

// SandboxModelUsage reads the usage totals the pools' reports write.
func (s *Service) SandboxModelUsage(ctx context.Context, sandboxIDs ...string) (map[string]model.RawJSON, error) {
	return s.store.SandboxModelUsageTotals(ctx, sandboxIDs...)
}

// SandboxReports reads on the handle GetSandbox reads the sandbox on. A replica
// that lags could hold a report from before the sandbox's facts, and the answer
// would show a failure without the reason the report gives.
func (s *Service) SandboxReports(ctx context.Context, sandboxID string) (model.SandboxReports, error) {
	reports, err := s.store.OnCurrentRead().SandboxReports(ctx, sandboxID)
	return reports[sandboxID], err
}

// ListSandboxReports reads on the handle ListSandboxes reads the sandboxes on.
func (s *Service) ListSandboxReports(ctx context.Context, sandboxIDs ...string) (map[string]model.SandboxReports, error) {
	return s.store.SandboxReports(ctx, sandboxIDs...)
}

// AcquireSandboxHTTPClient leases an HTTP client onto the sandbox for the
// caller's scopes. It is the choke point every route into a sandbox goes
// through, and use is what the route is for (ADR 26-10-12-711 §1).
//
// A read or an observe answers now: the sandbox exists, and its pool is up.
// Whether the sandbox is started for it is the pool agent's to carry out, by
// the mark the lease puts on every token.
//
// An action is brought to a sandbox that can take it before the lease is
// handed out (acquireForAction): it waits for one still being provisioned, has
// the pool start it, and repairs it once if it failed and has no container.
// Nothing has been forwarded at that point, so nothing has to be replayed.
func (s *Service) AcquireSandboxHTTPClient(ctx context.Context, projectID, sandboxID string, scopes []string, use services.SandboxUse) (*services.HTTPClientLease, *model.Sandbox, error) {
	if err := authorizeRequestedScopes(ctx, scopes); err != nil {
		return nil, nil, err
	}
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox {
		if projectID != principal.ProjectID {
			return nil, nil, apperrors.NewStatusError(http.StatusForbidden, "a discobox may only act in its own project")
		}
		write := use.Attach
		for _, scope := range scopes {
			switch scope {
			case poolagentauth.ScopeExecWrite, poolagentauth.ScopeFilesWrite, poolagentauth.ScopeSandboxWrite, poolagentauth.ScopeSandboxHTTP:
				write = true
			}
		}
		if _, err := (auth.SandboxRoleAuthorizer{Store: s.store}).AuthorizeChild(ctx, principal, sandboxID, write, strings.Join(scopes, ", ")); err != nil {
			return nil, nil, err
		}
	}
	if err := s.refuseAnothers(ctx, projectID, sandboxID); err != nil {
		return nil, nil, err
	}
	// The caller is the principal authorized above, fixed for the lease (ADR
	// 26-12-21-903 §1).
	principal, _ := auth.PrincipalFromContext(ctx)
	lease, sb, err := s.acquireForUse(ctx, projectID, sandboxID, scopes, use, principal.ExecCaller(use.Trigger))
	if err != nil {
		return lease, sb, err
	}
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox && lease != nil && lease.Client != nil {
		write := use.Attach
		for _, scope := range scopes {
			switch scope {
			case poolagentauth.ScopeExecWrite, poolagentauth.ScopeFilesWrite, poolagentauth.ScopeSandboxWrite, poolagentauth.ScopeSandboxHTTP:
				write = true
			}
		}
		client := *lease.Client
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		client.Transport = &childTransport{base: base, service: s, principal: principal, target: sandboxID, write: write}
		lease.Client = &client
	}
	return lease, sb, nil
}

// AcquireSandboxHTTPClientForServer is the same acquire for a call Discobox
// makes itself rather than on behalf of somebody. Its lease names the server as
// the caller, with the use's Trigger as the reason (ADR 26-12-21-903). There
// are no caller scopes to check, because there is no caller. The scopes are
// this code's own, and the route they reach is the one they name. Nothing in
// the server calls it since save-back was removed (ADR 26-12-18-506): it is
// the one way a call the server makes on its own account gets its caller.
//
// As an action it waits: a sandbox on a pool the server has not heard from
// since it started is the ordinary state for the first heartbeat after a
// restart. The caller bounds the wait with its context.
func (s *Service) AcquireSandboxHTTPClientForServer(ctx context.Context, projectID, sandboxID string, scopes []string, use services.SandboxUse) (*services.HTTPClientLease, *model.Sandbox, error) {
	return s.acquireForUse(ctx, projectID, sandboxID, scopes, use, execcaller.Server(use.Trigger))
}

func (s *Service) acquireForUse(ctx context.Context, projectID, sandboxID string, scopes []string, use services.SandboxUse, caller execcaller.Caller) (*services.HTTPClientLease, *model.Sandbox, error) {
	if use.Kind == sandbox.UseAction {
		return s.acquireForAction(ctx, projectID, sandboxID, scopes, use, caller)
	}
	return s.acquireSandboxHTTPClient(ctx, projectID, sandboxID, scopes, use.Kind, caller)
}

// acquireSandboxHTTPClient is one look: the row, its pool, and a lease marked
// with use, for caller. It waits for nothing and starts nothing.
func (s *Service) acquireSandboxHTTPClient(ctx context.Context, projectID, sandboxID string, scopes []string, use sandbox.Use, caller execcaller.Caller) (*services.HTTPClientLease, *model.Sandbox, error) {
	sandboxModel, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return nil, nil, apperrors.NotFound(err, "sandbox not found")
	}
	if sandboxModel.DesiredState == model.DesiredStateDeleted {
		return nil, sandboxModel, apperrors.NewStatusError(http.StatusConflict, "sandbox is being deleted")
	}
	// An action is not forwarded into a sandbox archived by intent, and says
	// what undoes that. A read or an observe is left to the pool agent, which
	// refuses it in its own words.
	if use == sandbox.UseAction && sandboxModel.DesiredState == model.DesiredStateArchived {
		return nil, sandboxModel, apperrors.NewStatusError(http.StatusConflict, "sandbox is archived; unarchive it first")
	}
	pool, err := s.store.WithPrimaryRead().GetPool(ctx, projectID, sandboxModel.PoolID)
	if err != nil {
		return nil, sandboxModel, apperrors.NotFound(err, "sandbox pool not found")
	}
	// The gate is liveness, not convergence: `offline` is the reconciler's
	// verdict that the pool agent stopped answering, and Ready is the agent's
	// own word on taking work. A pool whose reconcile is failing for other
	// reasons (State active, ErrorMessage set) still serves the sandboxes it
	// already hosts, so traffic onto them must not be refused for it.
	if !pool.IsReady() {
		if use == sandbox.UseAction {
			if b := pool.BootstrapFacts(); b != nil && pool.RegisteredAt == nil && b.Generation == pool.Generation {
				if reason := b.Expired(time.Now()); reason != "" {
					return nil, sandboxModel, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("pool %s bootstrap %s: %s", pool.ID, b.Operation, reason))
				}
			}
			if pool.Converged() && pool.State == model.PoolStateFailed && pool.ErrorMessage != nil {
				return nil, sandboxModel, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("pool %s: %s", pool.ID, *pool.ErrorMessage))
			}
		}
		return nil, sandboxModel, apperrors.StatusError{
			Status:  http.StatusConflict,
			Message: fmt.Sprintf("%s: pool=%s state=%s ready=%t", poolNotReachableRefusal, pool.ID, pool.State, pool.IsReady()),
			// A pool that is not up yet is a condition a wait can resolve, and
			// the sentinel is how an action's wait tells it apart from the
			// refusals that are answers.
			Cause: sandbox.ErrPoolNotReachable,
		}
	}
	if s.sandboxProviders == nil {
		return nil, nil, fmt.Errorf("sandbox provider manager is required")
	}
	provider, err := s.sandboxProviders.ResolveForSandbox(ctx, sandboxModel)
	if err != nil {
		return nil, nil, err
	}
	lease, err := provider.AcquireHTTPClient(ctx, sandboxRefFromSandbox(sandboxModel), sandboxModel.ProviderState, scopes, use, caller)
	if err != nil {
		// The row outlives the host: a pool whose container is being replaced,
		// or whose agent has not passed its healthcheck yet, still reads ready
		// until its agent is noticed gone. The driver that can see that says
		// so, and it is the same condition as the gate above, begun with the
		// same words: a client waiting out the pool (discobox wait) knows the
		// two by them alone, since the pool still reads ready (ADR 26-12-02-200 §6).
		if errors.Is(err, sandbox.ErrPoolNotReachable) {
			return nil, sandboxModel, apperrors.StatusError{Status: http.StatusConflict, Message: poolNotReachableRefusal + ": " + err.Error(), Cause: err}
		}
		return nil, nil, err
	}
	return lease, sandboxModel, nil
}

// poolNotReachableRefusal begins the 409 a call into a sandbox is refused with
// while its pool's agent is not there to ask. Clients match it: keep it.
const poolNotReachableRefusal = "sandbox pool is not reachable"

func authorizeRequestedScopes(ctx context.Context, scopes []string) error {
	if len(scopes) == 0 {
		return nil
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if ok && (principal.Type == auth.PrincipalTypeSandbox || principal.Type == auth.PrincipalTypeWorkload) {
		// Sandboxes and workloads hold no scopes. Their role admits these kinds of
		// call of its that reach into a discobox in its project: the push
		// into its origin (ADR 26-09-24-630 §2), its terminals and services
		// (ADR 26-10-01-397 §1, ADR 26-10-14-320 §3), writing its meta file
		// (ADR 26-10-08-447 §1), HTTP to one of its ports (ADR
		// 26-10-14-320 §3), and its status (ADR 26-12-31-025 §6). Those scopes are all this allows, so a route added
		// to the role by mistake reaches no legacy terminal or tunnel.
		// Attaching is refused before this (AcquireSandboxHTTPClient).
		for _, scope := range scopes {
			switch scope {
			case poolagentauth.ScopeSandboxWrite, poolagentauth.ScopeExecRead, poolagentauth.ScopeExecWrite, poolagentauth.ScopeSandboxHTTP, poolagentauth.ScopeFilesRead, poolagentauth.ScopeFilesWrite, poolagentauth.ScopeStatusRead:
			default:
				return apperrors.NewStatusError(http.StatusForbidden, "scope is outside the principal’s role: "+scope)
			}
		}
		return nil
	}
	if ok && principal.Type == auth.PrincipalTypePerson {
		// A person holds no scopes either: reaching into a discobox takes
		// project_member, and which discoboxes is checked beside this.
		if principal.Lacks(model.ProjectRoleMember) {
			return apperrors.NewStatusError(http.StatusForbidden, "reaching into a discobox takes project_member")
		}
		return nil
	}
	if !ok || principal.Type != auth.PrincipalTypeUser || principal.UserID == "" {
		return apperrors.NewStatusError(http.StatusForbidden, "user access required")
	}
	for _, scope := range scopes {
		if !principal.HasScope(scope) {
			return apperrors.NewStatusError(http.StatusForbidden, "user scope required: "+scope)
		}
	}
	return nil
}

// checkSandboxName refuses a handle (config.name) a create, or an update that
// edits it, would give a box: a blank one, one services.CheckName refuses, and
// one another box of the project already answers to. A create that gives none is drawn one instead. A box's meta name is not this handle and is not checked.
// Names are unique within a project (idx_sandbox_project_name) because they
// are an addressable handle, not just a label: the CLI takes one wherever it
// takes a discobox, so a second box answering to the same name would make it
// mean either. This check gives the common case a readable 409; the index is
// the authority that closes the race between two concurrent writes.
func (s *Service) checkSandboxName(ctx context.Context, projectID, name string) error {
	if strings.TrimSpace(name) == "" {
		return apperrors.NewStatusError(http.StatusBadRequest, "sandbox name must not be blank")
	}
	if err := services.CheckName("sandbox", name); err != nil {
		return err
	}
	taken, err := s.store.SandboxNameTaken(ctx, projectID, name)
	if err != nil {
		return err
	}
	if taken {
		return sandboxNameTaken(name)
	}
	return nil
}

func (s *Service) UpdateSandbox(ctx context.Context, projectID, sandboxID string, input services.UpdateSandboxBody) (*model.Sandbox, error) {
	sandbox, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox {
		if err := s.refuseSandboxRoleUpdate(ctx, principal.SandboxID, sandbox, input); err != nil {
			return nil, err
		}
	}

	if err := refuseMoreAccess(ctx,
		accessAsked{"discobox API access", input.DiscoboxApi.Set},
		accessAsked{"egress level and passthrough", input.Config.Value.Egress.Set},
	); err != nil {
		return nil, err
	}

	var change *model.SandboxHarnessChange
	if config, ok := input.Config.Get(); ok {
		change, err = s.prepareHarnessChange(ctx, sandbox, config)
		if err != nil {
			return nil, err
		}
	}
	egressChanged := false
	if config, ok := input.Config.Get(); ok {
		if name, ok := config.Name.Get(); ok && name != sandbox.Name {
			if err := s.checkSandboxName(ctx, projectID, name); err != nil {
				return nil, err
			}
			sandbox.Name = name
		}
		if level, ok := config.Egress.Get(); ok {
			if sandbox.Egress, err = services.EgressPolicyToModel(level); err != nil {
				return nil, err
			}
			egressChanged = true
		}
	}
	// Whether the discobox may call the discobox API is a person's to change
	// (ADR 26-10-27-880 §9); the sandbox role reaches no update anyway.
	discoboxAPI, discoboxAPIChanged := input.DiscoboxApi.Get()
	if discoboxAPIChanged {
		if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox {
			return nil, apperrors.NewStatusError(http.StatusForbidden, "whether a discobox may call the discobox API is a person's to change")
		}
		sandbox.DiscoboxAPI = discoboxAPI
	}

	wanted := *sandbox
	if err := s.store.RestartingTransaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		*sandbox = wanted
		var joining []string
		if change != nil && change.Manifest.HarnessConfigID != nil {
			joining = append(joining, *change.Manifest.HarnessConfigID)
		}
		if err := txStore.LockSandbox(ctx, projectID, sandbox.ID, joining...); err != nil {
			return err
		}
		if change == nil {
			if err := txStore.UpdateSandbox(ctx, sandbox, store.WithGeneration(sandbox.Generation)); err != nil {
				return err
			}
		}

		if change != nil {
			if s.engine == nil {
				return errors.New("reconcile engine is required")
			}
			previous := sandbox.Generation
			sandbox.IncrementGeneration()
			sandbox.RecordIntent(model.DesiredStatePresent)
			sandbox.PendingHarnessChange = change
			sandbox.PendingHarnessConfigID = change.Manifest.HarnessConfigID
			sandbox.HarnessChangeError = ""
			if err := txStore.UpdateSandbox(ctx, sandbox, store.WithGeneration(previous)); err != nil {
				return err
			}
			if err := s.engine.MarkDirtyTx(ctx, txDB, SandboxResourceType, SandboxDirtyID(projectID, sandboxID)); err != nil {
				return err
			}
		}
		// Its own write, as the egress level's is: UpdateSandbox never writes
		// it (store.SetSandboxDiscoboxAPI). The server's sandbox role reads it
		// on every call, so nothing is delivered.
		if discoboxAPIChanged {
			if err := txStore.SetSandboxDiscoboxAPI(ctx, projectID, sandboxID, discoboxAPI); err != nil {
				return err
			}
		}
		if !egressChanged {
			return nil
		}
		// Its own write: UpdateSandbox never writes the level, so no reconcile
		// that loaded the row earlier can write it back (store.SetSandboxEgress).
		if err := txStore.SetSandboxEgress(ctx, projectID, sandboxID, sandbox.Egress); err != nil {
			return err
		}
		if sandbox.DesiredState != model.DesiredStatePresent {
			return nil
		}
		// Delivered as any level's change is, by the egress reconcile
		// (ADR 26-10-01-032 §5).
		if s.engine == nil {
			return errors.New("reconcile engine is required")
		}
		return s.engine.MarkDirtyTx(ctx, txDB, SandboxProxyPolicyResourceType, SandboxDirtyID(projectID, sandboxID))
	}); err != nil {
		return nil, err
	}
	if change != nil {
		if err := s.reconcileInline(ctx, projectID, sandboxID); err != nil {
			if waiting := waitingOnPool("harness change", sandbox.PoolID, err); waiting != nil {
				return nil, waiting
			}
			return nil, err
		}
		updated, err := s.store.GetSandbox(ctx, projectID, sandboxID)
		if err != nil {
			return nil, err
		}
		if updated.HarnessChangeError != "" {
			return nil, apperrors.NewStatusError(http.StatusConflict, updated.HarnessChangeError)
		}
		return updated, nil
	}
	return s.store.GetSandbox(ctx, projectID, sandboxID)
}

// DeleteSandbox archives the sandbox: its runtime goes, its data is kept, and
// it can be brought back with UnarchiveSandbox until its project's retention
// runs out (ADR 0022 §2). Getting a sandbox out of the way is the common
// request and the recoverable one, so it is what the unqualified verb does.
//
// It answers with that retention and when it purges this sandbox, resolved by
// the rule the reconciler purges by, so whoever archived it is told how long
// they have to change their mind (#1549).
//
// Destroying the data is PurgeSandbox, which has to be asked for. A sandbox
// already being deleted is left to its delete, which gets it out of the way
// further than an archive would: the archive is accepted and records nothing,
// since recorded over the delete it would take it back (recordSandboxIntent).
// It answers with no purge time, since the purge is already under way.
func (s *Service) DeleteSandbox(ctx context.Context, projectID, sandboxID string) (services.SandboxArchive, error) {
	recorded, err := s.recordSandboxIntent(ctx, projectID, sandboxID, model.DesiredStateArchived, false, "")
	if err != nil && !errors.Is(err, errSandboxBeingDeleted) {
		return services.SandboxArchive{}, apperrors.NotFound(err, "sandbox not found")
	}
	archive := services.SandboxArchive{Retention: projectArchiveRetention(ctx, s.store, s.archiveRetention, projectID)}
	if err == nil {
		archive.PurgeAt = archivePurgeAt(recorded, archive.Retention, time.Now().UTC())
	}
	return archive, nil
}

// UnarchiveSandbox asks for the sandbox to exist as a runtime again. The
// reconciler recreates its container against the data that was retained, and
// leaves it stopped: a container that has run before stays stopped until
// something uses it (ADR 0017 §13), and the pool agent starts it on demand at
// first real use. Unarchiving is not itself use.
func (s *Service) UnarchiveSandbox(ctx context.Context, projectID, sandboxID string) error {
	sandbox, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return apperrors.NotFound(err, "sandbox not found")
	}
	if sandbox.DesiredState != model.DesiredStateArchived {
		return apperrors.NewStatusError(http.StatusConflict, "sandbox is not archived")
	}
	if _, err := s.recordSandboxIntent(ctx, projectID, sandboxID, model.DesiredStatePresent, false, ""); err != nil {
		return apperrors.NotFound(err, "sandbox not found")
	}
	return nil
}

// PurgeSandbox destroys the sandbox and its data, and does not return success
// until the pool agent confirms both are gone (ADR 0022 §3).
//
// It records delete intent transactionally and then drives that sandbox's
// reconcile inline, in this request. Doing the work here is not a second
// deletion path: it is the same reconcile the engine would run, called early so
// the caller learns the outcome. Whatever happens to this request, the intent
// and its dirty mark are already durable — so a purge that fails, times out, or
// loses its client still converges in the background, and the only thing lost
// is the synchronous answer.
//
// A 202 would have been a promise the server could not keep and could not later
// verify: the row it would check against is the thing being deleted.
func (s *Service) PurgeSandbox(ctx context.Context, projectID, sandboxID string) error {
	if _, err := s.recordSandboxIntent(ctx, projectID, sandboxID, model.DesiredStateDeleted, false, ""); err != nil {
		return apperrors.NotFound(err, "sandbox not found")
	}
	// The Result is discarded rather than honored: a delete converges to the row
	// being gone and never arms a timer, and this call is outside the engine, so
	// there is no claimed row to arm one on.
	//
	// A removal that fails is never settled: the reconcile leaves the purge
	// unobserved and returns why, and the engine retries it until the pool
	// confirms (ADR 0022 §3). The row is the proof either way: the purge
	// deletes it, so a sandbox still present is one whose removal has not
	// completed.
	//
	// The removal is reported as a phase for as long as it runs, as repair's
	// rebuild is.
	requestprogress.Report(ctx, "removing "+sandboxID)
	err := s.reconcileInline(ctx, projectID, sandboxID)
	requestprogress.Report(ctx, "")
	if err != nil {
		return purgePending(err.Error(), err)
	}
	if remaining, err := s.store.GetSandbox(ctx, projectID, sandboxID); err == nil {
		cause := "its removal has not been confirmed"
		if remaining.ErrorMessage != nil {
			cause = *remaining.ErrorMessage
		}
		return purgePending(cause, nil)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// purgePending is the answer to a purge whose removal has not completed. Its
// leading text is matched by test/ux-smoke to wait for the background purge.
func purgePending(cause string, err error) error {
	return apperrors.StatusError{Status: http.StatusConflict,
		Message: fmt.Sprintf("sandbox purge did not complete; it will be retried in the background (%s)", cause), Cause: err}
}

// StartSandbox, StopSandbox, and RestartSandbox forward an instruction to the
// pool agent hosting the sandbox and return the sandbox as it currently reads.
//
// They write no lifecycle state. A stop of a sandbox that has yet to run is
// recorded, so that its first create does not start it
// (model.Sandbox.StoppedBeforeRun). The returned sandbox is therefore a snapshot from
// *before* the instruction takes effect, and deliberately so: the state that
// results arrives on the pool agent's reporting channel a moment later. A
// caller that needs to know the outcome re-reads the sandbox rather than
// believing this response (ADR 0017 §§9–10).
//
// A start that names the power revision its caller read is taken only while
// nobody has asked for anything else since (ADR 26-12-22-301 §3).
func (s *Service) StartSandbox(ctx context.Context, projectID, sandboxID string, input services.StartSandboxBody) (*model.Sandbox, error) {
	var expected *int64
	if revision, ok := input.IfPowerRevision.Get(); ok {
		epoch, err := strconv.ParseInt(revision, 10, 64)
		if err != nil {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "ifPowerRevision is not a powerRevision read from a sandbox")
		}
		expected = &epoch
	}
	return s.instructSandbox(ctx, projectID, sandboxID, sandboxStart, nil, expected)
}

func (s *Service) StopSandbox(ctx context.Context, projectID, sandboxID string, _ services.StopSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(ctx, projectID, sandboxID, sandboxStop, nil, nil)
}

func (s *Service) RestartSandbox(ctx context.Context, projectID, sandboxID string, _ services.RestartSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(ctx, projectID, sandboxID, sandboxRestart, nil, nil)
}

// SuspendSandbox has the pool freeze the sandbox whole (ADR 26-10-16-420 §3).
// It is an instruction like a stop, and it never becomes one: a pool that
// cannot freeze the sandbox refuses it, and nothing changes. Any start, or any
// use, thaws it.
func (s *Service) SuspendSandbox(ctx context.Context, projectID, sandboxID string, _ services.SuspendSandboxBody) (*model.Sandbox, error) {
	return s.instructSandbox(ctx, projectID, sandboxID, sandboxSuspend, nil, nil)
}

// RepairSandbox rebuilds the sandbox in place, on its harness config's current
// image, and starts it (ADR 0035, ADR 0064) — unless the rebuild leaves it
// owed its client's delivery, when it stays parked (ADR 26-11-03-618 §2).
//
// It is one existence intent, not a workflow: the recorded generation carries
// RepairGeneration, which makes the reconciler's ensure tear the runtime down
// (provider Archive — container and disposable state dropped, durable tree
// kept) before the ordinary create rebuilds it. Recording intent is also what
// clears a latched ErrorMessage, so repair is the way out of a settled failure
// (ADR 0017 §4).
//
// The same intent carries the re-pin an upgrade would (ADR 0064 §1). The
// teardown has already discarded everything a re-pin costs, so rebuilding on
// the older of two images buys nothing — and a stale image is itself a way for
// a sandbox to be wedged (ADR 0016), which a repair that kept the pin would
// rebuild verbatim and report as fixed. No target is not an error here, unlike
// upgrade: the re-pin is a rider on the rebuild, not the thing asked for.
//
// Like purge, the request then drives that sandbox's reconcile inline so the
// caller learns whether the rebuild landed. A request that dies loses only the
// synchronous answer — the intent and its dirty mark are already durable, the
// rebuild converges in the background, and on-demand start covers first use.
// After a clean converge the service forwards the same start instruction an
// explicit start would; power stays unorchestrated (ADR 0017 §9), so a repair
// whose rebuild landed but whose start failed is a healthy stopped sandbox.
func (s *Service) RepairSandbox(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	sandbox, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	if sandbox.DesiredState == model.DesiredStateDeleted {
		return nil, apperrors.NewStatusError(http.StatusConflict, "sandbox is being deleted")
	}
	if sandbox.DesiredState == model.DesiredStateArchived {
		return nil, apperrors.NewStatusError(http.StatusConflict, "sandbox is archived; unarchive it instead")
	}
	repin, err := s.currentRepin(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	// The teardown is what a box built before save-back was removed cannot
	// come back from on its older agent (ADR 26-12-18-506 §6).
	if err := refuseOlderAgentRebuild(sandbox, repin); err != nil {
		return nil, err
	}
	admitted, err := s.recordSandboxIntent(ctx, projectID, sandboxID, model.DesiredStatePresent, true, repin.HarnessConfigID, func(sb *model.Sandbox) {
		sb.RepairGeneration = sb.Generation
		repin.apply(sb)
	})
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	// The Result is discarded rather than honored: this call is outside the
	// engine, so there is no claimed row to arm a timer on, and the background
	// engine re-arms whatever the next reconcile of this row returns.
	//
	// The rebuild can outlast a relay's silence bound (the pool agent's gate,
	// for a repair asked from inside a sandbox), so it is reported as a phase,
	// which the request repeats until it ends.
	requestprogress.Report(ctx, "rebuilding "+sandboxID)
	err = s.reconcileInline(ctx, projectID, sandboxID)
	requestprogress.Report(ctx, "")
	if err != nil {
		if waiting := waitingOnPool("sandbox repair", sandbox.PoolID, err); waiting != nil {
			return nil, waiting
		}
		return nil, fmt.Errorf("repair sandbox: %w", err)
	}
	// Reconcile settles rather than returning an error when it records a
	// failure on the resource (ADR 0017 §4), so read the verdict off the row.
	sandbox, err = s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	if sandbox.ErrorMessage != nil {
		return nil, apperrors.NewStatusError(http.StatusConflict,
			fmt.Sprintf("sandbox repair failed: %s", *sandbox.ErrorMessage))
	}
	// A sandbox still owed its client's delivery is parked again by the
	// rebuild, with a fresh deadline, and stays parked: starting it would run
	// the harness on a workspace missing its source (ADR 26-11-03-618 §2).
	// Its delivery comes first, from an attach or `discobox push` on its origin
	// host. If the sandbox is still down after that, it needs a start.
	if awaitingSourcePush(sandbox) {
		// The answer carries this repair's own epoch, not the one the row has
		// now: a stop taken while the rebuild ran must still win over the
		// start a client sends once it has delivered (ADR 26-12-22-301 §3).
		sandbox.WakeEpoch = admitted.WakeEpoch
		return sandbox, nil
	}
	return s.instructSandbox(ctx, projectID, sandboxID, sandboxStart, &admitted.WakeEpoch, nil)
}

// reconcileInline runs the sandbox's reconcile in this request, outside the
// engine, for a caller that has recorded the intent and its mark already. A
// failure is counted as the engine counts its own: one recorded on the
// resource here is settled, so no engine run would meet it again. A run that
// returned an error once the request was over is not counted: the client left
// or the server is stopping, and the mark is kept, so the engine runs it again
// and counts what comes of that.
func (s *Service) reconcileInline(ctx context.Context, projectID, sandboxID string) error {
	result, err := s.NewSandboxReconciler().Reconcile(ctx, SandboxDirtyID(projectID, sandboxID))
	failure := err
	if failure == nil {
		failure = result.Failure
	}
	if err == nil || ctx.Err() == nil {
		s.engine.CountFailure(ctx, SandboxResourceType, failure)
	}
	return err
}

// waitingOnPool is err, from a reconcile a request ran itself, as the 409 that
// says what the request asked for (what) is waiting for its pool (poolID), or
// nil when err is not that. Three conditions are the pool not answering, and
// a fourth the pool answering that it lost sight of the operation (a stall). A
// create whose pool, one that has served before, is away (PoolComingBack) is
// not settled: the engine goes on retrying it under its cap (#2281). A
// teardown or harness change reservation whose pool's agent is away
// (sandbox.ErrPoolNotReachable: its container paused, replaced or restarting),
// or older than this server (ErrPoolAgentUnsupported), until the pool's
// reconcile replaces it, is not settled either: the engine goes on retrying it
// (teardownNotAnswered, applyHarnessChange). None is a fault of the server's
// and the work is not over, so the caller hears that and why rather than a
// bare 500 (#2339). Nor is a create whose start the pool did not find current
// (ErrStartNotAuthorized): the engine sends it again on the row as it is by
// then. The error type is enough because only an unsettled
// reconcile returns one: a create whose pool, one that has served before, is
// still away past its cap settles the sandbox failed, with the same error, and
// reconcileLoaded answers that as converged, so the request reads the failure
// off the row instead. The pool's error does not always name the pool, so the row's does.
func waitingOnPool(what, poolID string, err error) error {
	var waitingFor string
	switch {
	// An older agent comes first: a pool wait that ended on one is also
	// PoolComingBack, and what it waits for is the upgrade, not the pool.
	case errors.Is(err, ErrPoolAgentUnsupported):
		waitingFor = ", whose agent is older than this server, and goes on in the background once the pool's agent is upgraded"
	case errors.As(err, new(*PoolComingBack)):
		waitingFor = " to come back and goes on in the background"
	case errors.Is(err, sandbox.ErrPoolNotReachable):
		waitingFor = ", whose agent cannot be reached, and goes on in the background once it is back"
	case errors.Is(err, sandbox.ErrPoolOperationStalled):
		// The pool answered, and lost sight of the operation: the engine
		// asks again, and settles it only once it has stalled for as long
		// as the pool's ceiling (ADR 26-12-12-853 §4).
		waitingFor = ", which lost sight of it, and goes on in the background"
	case errors.Is(err, ErrStartNotAuthorized):
		// The pool refused the create's start, or a start took a stop back
		// while a create without one was under way. The engine sends the
		// create again on what the row says by then.
		waitingFor = ", which did not take its start because a later instruction overtook it or the pool could not check it, and goes on in the background"
	default:
		return nil
	}
	return apperrors.StatusError{
		Status:  http.StatusConflict,
		Message: fmt.Sprintf("%s is waiting for pool %s%s: %v", what, poolID, waitingFor, err),
		Cause:   err,
	}
}

// powerLock orders admission with retry dispatch and successful suspend. No
// database transaction spans a runtime call. The pool checks admitted starts
// again under its own power lock, covering an unanswered dispatch.
func (s *Service) powerLock(projectID, sandboxID string) *semaphore.Weighted {
	lock, _ := s.powerLocks.LoadOrStore(SandboxDirtyID(projectID, sandboxID), semaphore.NewWeighted(1))
	gate, _ := lock.(*semaphore.Weighted)
	return gate
}

// errStartSuperseded refuses a start that a newer instruction replaced. Its
// type is what a client tells it from a start's other conflicts by.
var errStartSuperseded error = apperrors.StatusError{
	Status:  http.StatusConflict,
	Type:    apimodel.ErrorTypeStartSuperseded,
	Message: "start was superseded by a later instruction",
}

// instructSandbox sends one power instruction. epoch is the wake epoch of an
// instruction admitted already (a repair's start), which is not admitted
// again. expected is the epoch a start's caller read, which admission requires
// the row to still have.
func (s *Service) instructSandbox(ctx context.Context, projectID, sandboxID string, instruction sandboxInstruction, epoch, expected *int64) (*model.Sandbox, error) {
	suspendID := ""
	if instruction == sandboxSuspend {
		var err error
		suspendID, err = id.New("suspend")
		if err != nil {
			return nil, err
		}
	}
	var upgradeGeneration int64
	var checkedAutomaticUpgrade, tookBackStop bool
	policy := waitOnceRebuilding
	if instruction == sandboxStart {
		policy = waitForStartPool
	}
	attempt := func(ctx context.Context, budget *useWaitBudget) (*model.Sandbox, error) {
		lock := s.powerLock(projectID, sandboxID)
		if err := lock.Acquire(ctx, 1); err != nil {
			return nil, err
		}
		defer lock.Release(1)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sb, err := s.store.GetSandbox(ctx, projectID, sandboxID, store.SandboxFromPrimary())
		if err != nil {
			return nil, apperrors.NotFound(err, "sandbox not found")
		}
		if epoch != nil && sb.WakeEpoch != *epoch {
			return sb, errStartSuperseded
		}
		if sb.DesiredState != model.DesiredStatePresent {
			return sb, apperrors.NewStatusError(http.StatusConflict, "sandbox is archived or being deleted")
		}
		// Before admission, so that a start refused here changes nothing. Moved
		// after it, a refused start would move the epoch, and so cancel the
		// start that a client on the origin host is waiting to send once it has
		// delivered the source (ADR 26-12-22-301 §3).
		if instruction == sandboxStart || instruction == sandboxRestart {
			if err := owedSourceRefusal(sb); err != nil {
				return sb, err
			}
		}
		// Admission happens once, even when provider resolution finds an absent
		// pool. A failed later stop still supersedes this request.
		if epoch == nil && instruction != sandboxSuspend {
			admitted, err := s.cancelSandboxWake(ctx, projectID, sandboxID, instruction, expected)
			if err != nil {
				return sb, err
			}
			epoch = &admitted.WakeEpoch
			tookBackStop = sb.StoppedBeforeRun && !admitted.StoppedBeforeRun
			sb.WakeEpoch, sb.StoppedBeforeRun = admitted.WakeEpoch, admitted.StoppedBeforeRun
		}
		if instruction == sandboxStart && !checkedAutomaticUpgrade {
			sb, err = s.maybeRepinStoppedSandbox(ctx, sb, automaticRepinStart)
			if err != nil {
				return sb, err
			}
			checkedAutomaticUpgrade = true
			if sb.WakeEpoch != *epoch {
				return sb, errStartSuperseded
			}
			if sb.DesiredState != model.DesiredStatePresent {
				return sb, apperrors.NewStatusError(http.StatusConflict, "sandbox is archived or being deleted")
			}
		}
		provider, err := s.resolveProvider(ctx, sb)
		if err != nil {
			return sb, err
		}
		if instruction == sandboxStart {
			if upgradeGeneration != 0 && sb.Generation != upgradeGeneration {
				return sb, apperrors.NewStatusError(http.StatusConflict, "sandbox upgrade was superseded by newer intent")
			}
			if pendingUpgradeStart(sb) {
				ctx, cancel := budget.enterPoolTransition(ctx)
				defer cancel()
				upgradeGeneration = sb.Generation
				if provider != nil {
					if err := provider.CheckCreateCompatibility(ctx, sandboxRefFromSandbox(sb)); err != nil {
						if ctx.Err() != nil {
							err = fmt.Errorf("pool %s compatibility probe did not finish: %w: %w", sb.PoolID, sandbox.ErrPoolProtocolTransition, err)
						}
						return sb, runtimeRefusal(err, instruction.String(), sb)
					}
				}
				return sb, apperrors.StatusError{Status: http.StatusConflict, Message: "sandbox upgrade is still being provisioned", Cause: ErrSandboxProvisioning}
			}
			if upgradeGeneration != 0 && sb.Converged() && sb.ErrorMessage != nil {
				return sb, apperrors.NewStatusError(http.StatusConflict, "sandbox upgrade failed: "+*sb.ErrorMessage)
			}
		}
		var startEpoch *int64
		if instruction == sandboxStart {
			startEpoch = epoch
		}
		if err := instructSandbox(ctx, s.store, provider, sb, instruction, startEpoch, nil, suspendID); err != nil {
			// The pool asks again whether a start is still current just before
			// it runs it. It gives one refusal for a start that is not and for
			// a check that failed, so the row says which this was.
			if instruction == sandboxStart && errors.Is(err, sandbox.ErrStartNotAuthorized) {
				current, readErr := s.store.GetSandbox(ctx, projectID, sandboxID, store.SandboxFromPrimary())
				if readErr == nil && current.WakeEpoch != *epoch {
					return current, errStartSuperseded
				}
			}
			// The pool holds nothing to stop yet, and the create that makes it
			// will not start it (startsOnCreate): the sandbox is stopped as
			// asked.
			if instruction == sandboxStop && sb.StoppedBeforeRun && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoContainer)) {
				return sb, nil
			}
			// Nor does it hold anything to start, but a start that took back a
			// stop has done what it was sent for: the create that makes the
			// sandbox starts it, and admission made that create due. A create
			// sent without a start before then is sent again
			// (ensureSandboxCreated). Any other start of a sandbox still being
			// created is refused.
			if instruction == sandboxStart && sandboxHasNeverRun(sb.State) && tookBackStop && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoContainer)) {
				return sb, nil
			}
			return sb, runtimeRefusal(err, instruction.String(), sb)
		}
		if instruction == sandboxSuspend {
			return sb, s.CompleteSandboxSuspend(ctx, projectID, sandboxID, suspendID, sb.WakeEpoch)
		}
		return sb, nil
	}
	if instruction == sandboxStop || instruction == sandboxSuspend {
		return attempt(ctx, &useWaitBudget{})
	}
	return s.awaitUsable(ctx, projectID, sandboxID, services.SandboxAction(instruction.String()), policy, attempt)
}

// runtimeRefusal gives a refusal for want of a runtime the status it means,
// for a power instruction or for the ensure an action makes before it is
// forwarded; verb is what was being done ("start", "use"), and sb the row as
// the caller read it. The row is here, so none of these is the sandbox
// missing: each says its runtime is not there, and why. Left as plain errors
// they went out as a 500 naming nothing the caller could do.
func runtimeRefusal(err error, verb string, sb *model.Sandbox) error {
	var message string
	switch {
	case errors.Is(err, sandbox.ErrPoolProtocolTransition):
		message = fmt.Sprintf("cannot %s sandbox: %v", verb, err)
	case errors.Is(err, sandbox.ErrStartNotAuthorized):
		message = fmt.Sprintf("cannot %s sandbox: %v", verb, err)
	case errors.Is(err, ErrNoContainer):
		message = fmt.Sprintf("cannot %s sandbox: it has no container on its pool; it is being rebuilt, or repair it to give it one", verb)
	case errors.Is(err, ErrArchived):
		// The row is present here — an archived row was refused before the
		// pool was asked — so this is an unarchive the pool has not caught up
		// with, or one that failed and settled, and unarchiving again would be
		// refused. Repair is the way out of the second.
		message = fmt.Sprintf("cannot %s sandbox: it is still archived on its pool; try again shortly while its unarchive converges, or repair it if the unarchive failed", verb)
	case errors.Is(err, ErrNotRunning):
		message = fmt.Sprintf("cannot %s sandbox: it is not running", verb)
	case errors.Is(err, sandbox.ErrPoolAgentUnsupported):
		message = fmt.Sprintf("cannot %s sandbox: its pool's agent does not support it; upgrade the pool", verb)
	case errors.Is(err, sandbox.ErrPoolOperationStalled):
		// The pool answered: it lost sight of the operation and does not
		// know how it ended, so the box may yet come up, or go down. Asked
		// again, the pool may know (ADR 26-12-12-853 §3).
		message = fmt.Sprintf("cannot %s sandbox: %v; try again shortly", verb, err)
	case errors.Is(err, sandbox.ErrPoolBehindOperation):
		// A stop, or any call that is one attempt, queued behind a start the
		// pool accepted and is still running, and nothing of it was done. The
		// person stops it again once the start ends (ADR 26-12-12-825 §3).
		message = fmt.Sprintf("cannot %s sandbox: an operation the pool accepted is still running on it, and the %s was not done; %s it again once it ends", verb, verb, verb)
	case errors.Is(err, sandbox.ErrPoolOperationRunning):
		// A restart is not sent again: it never joins, so a second one would
		// queue behind the first and restart the box twice (ADR
		// 26-12-12-825 §3).
		message = fmt.Sprintf("the %s of sandbox goes on on its pool, which finishes it whether or not this request waits; the sandbox comes up there on its own", verb)
	case errors.Is(err, sandbox.ErrPoolNotReachable):
		// The pool's agent is not there to ask: its container is being
		// replaced or restarted, as every pool's is by a server upgrade, or
		// its healthcheck has not passed yet. It comes back on its own, and
		// explicit starts wait for it within their request (ADR 26-11-04-167).
		message = fmt.Sprintf("cannot %s sandbox: its pool's agent is not answering, as while it is being replaced or restarted; try again shortly (%v)", verb, err)
	case errors.Is(err, ErrNotFound) && sb.State == model.SandboxStateFailed && sb.Converged() && sb.ErrorMessage != nil:
		// The row's last intent failed and settled, and the pool holds
		// nothing of it: most often a create that failed before the pool
		// held anything. The recorded failure is the one account of it this
		// side has, which the pool's not-found alone does not give.
		message = fmt.Sprintf("cannot %s sandbox: it failed (%s), and has no runtime on its pool; repair it", verb, *sb.ErrorMessage)
	case errors.Is(err, ErrNotFound):
		// Not only the pool's 404: a sandbox whose create has not placed it on
		// a pool yet reads the same way.
		message = fmt.Sprintf("cannot %s sandbox: it has no runtime on its pool, either not yet created or lost; if it is not being created, repair it", verb)
	default:
		return err
	}
	return apperrors.StatusError{Status: http.StatusConflict, Message: message, Cause: err}
}

func (s *Service) resolveProvider(ctx context.Context, sb *model.Sandbox) (Provider, error) {
	if s.sandboxProviders == nil {
		return nil, nil
	}
	return s.sandboxProviders.ResolveForSandbox(ctx, sb)
}

// UpgradeSandbox re-pins the sandbox to its harness config's current image
// (ADR 0021 §1).
//
// The re-pin is the whole operation. It changes the spec, so the ordinary
// reconcile delivers it, and the pool agent replaces any container that no
// longer matches — restarting it into the new image if it was running, leaving
// it stopped if it was not (ADR 0021 §3). Upgrading never powers a sandbox on.
// A separate upgrade operation, with its own generation counters, would be a
// second way to say "converge this sandbox".
//
// Availability is the only thing checked here. Whether the target image can be
// obtained on the sandbox's pool is not knowable from the control plane, and is
// deliberately left to fail where it is observable — the pool agent's create
// (ADR 0021 §5).
//
// The sandbox ID, its history, and its pool-host volumes survive; anything
// written to the container's own filesystem outside those volumes does not.
// That cost buys nothing when the sandbox is already on the current image, so
// an upgrade with no target is refused rather than performed as a recreate.
//
// The target is read here rather than supplied by the caller: the reconciler
// re-reads it anyway when it runs, and an expected-digest parameter would turn
// a continuously rebuilt dev image into a retry loop against a target that was
// never wrong.
//
// Like repair, it is refused on an archived sandbox: its intent is present,
// and recorded over an archive it would be an unarchive, which the discoboxes
// that may upgrade the ones they created may not ask for (ADR 26-11-03-724
// §4). One being deleted, recordSandboxIntent refuses.
func (s *Service) UpgradeSandbox(ctx context.Context, projectID, sandboxID string, _ services.UpgradeSandboxBody) (*model.Sandbox, error) {
	existing, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	if existing.DesiredState == model.DesiredStateArchived {
		return nil, apperrors.NewStatusError(http.StatusConflict, "sandbox is archived; unarchive it first")
	}
	repin, err := s.currentRepin(ctx, existing)
	if err != nil {
		return nil, err
	}
	// A harness pin that moved alone would rebuild a box built before
	// save-back was removed on its older agent (ADR 26-12-18-506 §6).
	if err := refuseOlderAgentRebuild(existing, repin); err != nil {
		return nil, err
	}
	if !repin.Available {
		// Distinguish "nothing newer" from "nothing to move to". A config-mode
		// sandbox, one whose harness config was deleted or has no bundle, and
		// one whose bundle has no digest yet all have nothing to move to, and
		// telling their owner they are running "the current bundle" asserts
		// something that is not true of them.
		if repin.Empty() {
			return nil, apperrors.NewStatusError(http.StatusConflict,
				"sandbox has no bundle to upgrade to")
		}
		return nil, apperrors.NewStatusError(http.StatusConflict,
			"sandbox is already running its current bundles")
	}
	// The re-pin is the whole instruction: a changed pin changes the spec
	// fingerprint, and the pool host rebuilds any container that does not
	// match it (ADR 0017 §5). There is no restart counter to bump.
	sandbox, err := s.recordSandboxIntent(ctx, projectID, sandboxID, model.DesiredStatePresent, false, repin.HarnessConfigID, repin.applyUpgrade)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	return sandbox, nil
}

// UpgradeHarnessConfigSandboxes handles a harness pin move. Healthy stopped
// sandboxes are marked stale; settled failures retry immediately (ADR 0121).
func (s *Service) UpgradeHarnessConfigSandboxes(ctx context.Context, projectID, harnessConfigID string) error {
	harnessConfigID = strings.TrimSpace(harnessConfigID)
	if harnessConfigID == "" {
		return nil
	}
	return s.upgradeStoppedSandboxes(ctx, projectID, harnessConfigID)
}

// UpgradeReleaseSandboxes handles a release bundle move for every project.
func (s *Service) UpgradeReleaseSandboxes(ctx context.Context) error {
	projects, err := s.store.WithPrimaryRead().ListProjects(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, project := range projects {
		if err := s.upgradeStoppedSandboxes(ctx, project.ID, ""); err != nil {
			failures = append(failures, fmt.Errorf("project %s: %w", project.ID, err))
		}
	}
	return errors.Join(failures...)
}

// undeliveredPinInterval is how often a sandbox from before bundles that has
// stopped since the last pass is looked for (KeepPinningUndelivered).
const undeliveredPinInterval = 10 * time.Minute

// KeepPinningUndelivered runs PinUndeliveredSandboxes now and then every
// undeliveredPinInterval until ctx ends: a sandbox from before bundles that was
// running at the server's start is pinned once it stops, rather than at the
// next start, so its next container and an export of it have bundles to be
// built from. Once every such sandbox is pinned, each pass is one query that
// finds none.
func (s *Service) KeepPinningUndelivered(ctx context.Context) {
	ticker := time.NewTicker(undeliveredPinInterval)
	defer ticker.Stop()
	for {
		if err := s.PinUndeliveredSandboxes(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "pin sandboxes from before bundles", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// PinUndeliveredSandboxes moves every sandbox from before bundles onto its
// harness config's bundle and the bundles its server's release names (ADR
// 26-10-16-423 §§7, 10): it was pinned to a runnable harness image, which no
// release builds any more, so its pool has nothing to build its next
// container from until it is pinned to the bundles a box applies. It runs on
// every start, each time the release's bundles move, and every
// undeliveredPinInterval (KeepPinningUndelivered), and takes every such
// sandbox it finds settled with no container running
// (store.ListUndeliveredSandboxes).
//
// Unlike an upgrade it is not the project's policy to refuse: the image the
// sandbox ran is gone either way. A stopped or failed one is recorded intent,
// as a re-pin is, so it is reconciled and its pool rebuilds its container
// onto the sandbox base image; an archived one is pinned in place, for the
// unarchive that builds one. A running one keeps the container it has until
// it stops, or an upgrade or a repair re-pins it, and reports its available
// upgrade until then. One whose config has no bundle with a digest to pin, or whose
// release bundles cannot be resolved now, is left for a later pass.
//
// A sandbox pinned to a platform from before the agent was a bundle of its
// own (ADR 26-10-24-953 §2), running or not, is pinned to the release's agent
// in place: neither fingerprint includes it, so nothing is rebuilt, and its
// pool places it at the sandbox's next start.
func (s *Service) PinUndeliveredSandboxes(ctx context.Context) error {
	if err := s.pinAgentlessSandboxes(ctx); err != nil {
		return err
	}
	candidates, err := s.store.ListUndeliveredSandboxes(ctx)
	if err != nil || len(candidates) == 0 {
		return err
	}
	// Asked once for the pass rather than of each sandbox: with no platform
	// or agent to pin there is nothing to do, which the next pass, or their
	// move, comes back to.
	if release, err := s.currentRelease(ctx); err != nil || release.Platform.Digest == "" || release.Agent.Digest == "" {
		slog.InfoContext(ctx, "sandboxes from before bundles wait for the release's bundles to resolve", "count", len(candidates), "error", err)
		return nil
	}
	for i := range candidates {
		sb := &candidates[i]
		if awaitingSourcePush(sb) {
			continue
		}
		repin, err := s.currentRepin(ctx, sb)
		if err != nil {
			slog.WarnContext(ctx, "skip pinning a sandbox from before bundles; cannot resolve its bundles",
				"projectId", sb.ProjectID, "sandboxId", sb.ID, "error", err)
			continue
		}
		if repin.Harness == (services.HarnessPins{}) || repin.Platform.Digest == "" || repin.Agent.Digest == "" {
			// Its harness has no bundle — registered before bundles, until
			// one is registered for it — which every pass finds again, so it
			// is no warning: create and repair say why to whoever asks.
			slog.DebugContext(ctx, "a sandbox from before bundles waits for its harness to have a bundle",
				"projectId", sb.ProjectID, "sandboxId", sb.ID)
			continue
		}
		pin := func(sb *model.Sandbox) {
			// Read again under the write: a sandbox pinned since is left.
			if sb.PlatformPin().Digest == "" {
				repin.Available = true
				repin.applyUpgrade(sb)
			}
		}
		if sb.DesiredState == model.DesiredStateArchived {
			_, err = s.updateSandboxMetadata(ctx, sb.ProjectID, sb.ID, pin)
		} else {
			_, err = s.recordSandboxIntent(ctx, sb.ProjectID, sb.ID, model.DesiredStatePresent, false, repin.HarnessConfigID, pin)
		}
		if err != nil {
			slog.WarnContext(ctx, "skip pinning a sandbox from before bundles; cannot record it",
				"projectId", sb.ProjectID, "sandboxId", sb.ID, "error", err)
			continue
		}
		slog.InfoContext(ctx, "pinned a sandbox from before bundles to its bundles",
			"projectId", sb.ProjectID, "sandboxId", sb.ID, "previousImage", sb.Image,
			"bundle", repin.Harness.Bundle.Reference, "bundleDigest", repin.Harness.Bundle.Digest,
			"platformBundleDigest", repin.Platform.Digest, "agentBundleDigest", repin.Agent.Digest)
	}
	return nil
}

// pinAgentlessSandboxes pins every sandbox pinned to a platform and to no
// agent to the release's agent, in place (PinUndeliveredSandboxes), and to the
// release's platform with it: the platform an agent ships with is the one it
// provisions. An older platform's features predate the mark that keeps an
// optional one from blocking a box's readiness (ADR 26-10-24-953 §1), so the
// new agent applying it would hold every box's start on all of them, and
// refuse any the repository turns off.
func (s *Service) pinAgentlessSandboxes(ctx context.Context) error {
	candidates, err := s.store.ListAgentlessSandboxes(ctx)
	if err != nil || len(candidates) == 0 {
		return err
	}
	release, err := s.currentRelease(ctx)
	if err != nil || release.Agent.Digest == "" || release.Platform.Digest == "" {
		slog.InfoContext(ctx, "sandboxes pinned to no agent wait for the release's agent and platform to resolve", "count", len(candidates), "error", err)
		return nil
	}
	for i := range candidates {
		sb := &candidates[i]
		_, err := s.updateSandboxMetadata(ctx, sb.ProjectID, sb.ID, func(sb *model.Sandbox) {
			if sb.AgentBundleDigest == "" && sb.PlatformPin().Digest != "" {
				sb.SetAgentPin(release.Agent)
				sb.SetPins(release.Platform, sb.HarnessPin())
			}
		})
		if err != nil {
			slog.WarnContext(ctx, "skip pinning a sandbox to the release's agent; cannot record it",
				"projectId", sb.ProjectID, "sandboxId", sb.ID, "error", err)
			continue
		}
		slog.InfoContext(ctx, "pinned a sandbox to the release's agent and platform",
			"projectId", sb.ProjectID, "sandboxId", sb.ID, "agentBundleDigest", release.Agent.Digest,
			"platformBundleDigest", release.Platform.Digest)
	}
	return nil
}

// upgradeStoppedSandboxes records deferred upgrades and retries settled
// failures after a digest change. Each candidate is independent.
func (s *Service) upgradeStoppedSandboxes(ctx context.Context, projectID, harnessConfigID string) error {
	project, err := s.store.WithPrimaryRead().GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || !model.SandboxUpgradesAutomatically(project) {
		return err
	}
	candidates, err := s.store.WithPrimaryRead().ListStoppedSandboxes(ctx, projectID, harnessConfigID)
	if err != nil {
		return err
	}
	for i := range candidates {
		sb := &candidates[i]
		if awaitingSourcePush(sb) {
			continue
		}
		repin, err := s.repinForRelease(ctx, sb, s.latestRelease())
		if err == nil && repin.Available {
			if sb.State == model.SandboxStateFailed {
				_, err = s.recordAutomaticRepin(ctx, sb, repin, automaticRepinFailure)
			} else {
				err = s.store.MarkSandboxPinsStale(ctx, sb)
			}
		}
		if err != nil {
			slog.WarnContext(ctx, "evaluate automatic sandbox upgrade after digest change",
				"projectId", projectID, "sandboxId", sb.ID, "error", err)
		}
	}
	return nil
}

// sandboxRepin is the change that moves a sandbox onto its harness config's
// current image and bundle and the platform its server's release names now,
// and the harness config a legacy sandbox adopts along with them.
//
// It exists because two operations write it — upgrade, whose whole content it
// is, and repair, which carries it on the rebuild it was already doing
// (ADR 0064 §1). They must not be able to pin differently, and the difference
// between them is only what an unavailable target means, which each decides for
// itself before calling apply.
type sandboxRepin struct {
	services.SandboxPinTarget

	// HarnessConfigID is set only when the re-pin also adopts a config: a
	// sandbox created before every sandbox carried one resolves its target
	// through the fallback `shell` config, and pinning that config's image
	// without adopting the config would leave the row describing an image no
	// config of its own names (ADR 0032 §4). This is the whole migration —
	// explicit, in place, and visible in the listing first.
	HarnessConfigID string

	// Available is whether the target differs from what the sandbox runs now.
	// When it does not, an empty target is "nothing to move to", and any
	// other "already applied".
	Available bool
}

// applyUpgrade marks only upgrade admission, never a repair carrying the same pins.
func (r sandboxRepin) applyUpgrade(sb *model.Sandbox) {
	r.apply(sb)
	if r.Available {
		sb.UpgradeGeneration = sb.Generation
	}
}

// apply writes the re-pin onto the sandbox being recorded. An unavailable
// target writes nothing: the sandbox keeps the pin it has.
func (r sandboxRepin) apply(sb *model.Sandbox) {
	if !r.Available {
		return
	}
	r.Apply(sb)
	if r.HarnessConfigID != "" {
		adopt := r.HarnessConfigID
		sb.HarnessConfigID = &adopt
	}
}

// currentRepin resolves what moving the sandbox onto its harness config's
// current pins would change, without changing anything. It loads the config
// and the platform the shared rule needs; the rule itself lives in
// services.SandboxUpgradeTarget so this and the read path that reports an
// available upgrade cannot answer differently.
func (s *Service) currentRepin(ctx context.Context, sb *model.Sandbox) (sandboxRepin, error) {
	// A release bundle that cannot be resolved now is no move of it: the
	// re-pin still carries the harness's, and the sandbox keeps the platform
	// and agent it has (SandboxPinTarget.Apply). Repair remains available
	// during registry outages.
	release, err := s.currentRelease(ctx)
	if err != nil {
		slog.WarnContext(ctx, "re-pin without the release's bundles; they cannot be resolved",
			"projectId", sb.ProjectID, "sandboxId", sb.ID, "error", err)
		release = services.ReleasePins{}
	}
	return s.repinForRelease(ctx, sb, release)
}

func (s *Service) repinForRelease(ctx context.Context, sb *model.Sandbox, release services.ReleasePins) (sandboxRepin, error) {
	var config *model.HarnessConfig
	var err error
	adopt := ""
	if sb.HarnessConfigID == nil {
		// Not converged yet: it moves to the fallback, adopting it.
		if config, err = s.fallbackHarnessConfig(ctx, sb.ProjectID); err != nil {
			return sandboxRepin{}, err
		}
		if config != nil {
			adopt = config.ID
		}
	} else if config, err = s.store.WithPrimaryRead().GetHarnessConfig(ctx, sb.ProjectID, strings.TrimSpace(*sb.HarnessConfigID)); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return sandboxRepin{}, err
		}
		config = nil
	}
	target, available := services.SandboxUpgradeTarget(sb, config, release)
	if target.Empty() {
		// Nothing to move to, which an empty target tells callers apart from
		// a re-pin that is merely already applied.
		return sandboxRepin{}, nil
	}
	repin := sandboxRepin{SandboxPinTarget: target, Available: available}
	// A config is adopted only with its bundle: a re-pin that moves the
	// platform alone keeps the harness the sandbox applies, and that harness
	// beside another config's command is one that does not start.
	if available && target.Harness != (services.HarnessPins{}) {
		repin.HarnessConfigID = adopt
	}
	return repin, nil
}

// currentRelease is the bundles the release's references resolve to now
// (ADR 26-10-16-423 §7, ADR 26-10-24-953 §2), each zero when the server names
// none.
func (s *Service) currentRelease(ctx context.Context) (services.ReleasePins, error) {
	if s.release == nil {
		return services.ReleasePins{}, nil
	}
	return s.release.CurrentRelease(ctx)
}

// fallbackHarnessConfig is the reserved `shell` built-in, or nil when seeding
// has not created it.
//
// It is not where create's resolution chain ends (ADR 0048): a sandbox
// names its harness or the project does. What still needs it is the migration
// of sandboxes made before every sandbox carried a harness config, which adopt
// this one on upgrade — a legacy path, not a default.
func (s *Service) fallbackHarnessConfig(ctx context.Context, projectID string) (*model.HarnessConfig, error) {
	config, err := s.store.WithPrimaryRead().GetHarnessConfigBySlug(ctx, projectID, harnessdefs.ShellSlug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return config, nil
}

func (s *Service) latestRelease() services.ReleasePins {
	if s.release == nil {
		return services.ReleasePins{}
	}
	return s.release.LatestRelease()
}

// UpgradeBasis exposes what an upgrade is read against to the API mappers,
// which report a sandbox's available upgrade and must give the same answer this
// service applies. The release's bundles are the ones last resolved, never
// asked for afresh: a read is not held up by a registry.
//
// It reads the configs that hold a sign-in too, which a running box built
// before save-back was removed is warned against (ADR 26-12-18-506 §6).
func (s *Service) UpgradeBasis(ctx context.Context, projectID string) (services.SandboxUpgradeBasis, error) {
	basis := services.SandboxUpgradeBasis{Release: s.latestRelease()}
	fallback, err := s.fallbackHarnessConfig(ctx, projectID)
	basis.Fallback = fallback
	signedIn, signedInErr := s.store.SignedInHarnessConfigs(ctx, projectID)
	basis.SignedIn = signedIn
	return basis, errors.Join(err, signedInErr)
}

// CompleteSandboxSourcePush reports that a client finished delivering a
// sandbox's sources, which is what lets the sandbox start on them.
//
// Each report may cover a subset of sources. Delivery is merged per slug;
// only the last delivered source permits the sandbox to start. Repeating a
// report at the same checkout commit is idempotent (ADR 26-10-23-948).
//
// A delivery does not wait for the sandbox (ADR 26-10-10-545 §3): a client
// delivers into its pool's cache while the image is pulled and the sandbox
// boots, so the report usually arrives before the sandbox would have parked
// in awaiting_source, and a sandbox whose source has landed by then never
// parks. One that did park is resumed by it.
//
// The commits are a confirmation, not an instruction. What to check out was
// fixed at create, in each source's Checkout.Commit: the client resolved it
// before the sandbox existed, and the delivery only makes those objects
// reachable. Accepting a different commit here would let a sandbox run
// something other than what its source says it runs, so a mismatch is refused
// rather than recorded.
//
// The server does not verify the commits are present on the pool: that means
// a round trip to the pool agent, and the reconcile that follows fails on a
// missing commit anyway, with a better message than this endpoint could
// produce.
func (s *Service) CompleteSandboxSourcePush(ctx context.Context, projectID, sandboxID string, input services.CompleteSandboxSourcePushBody) (*model.Sandbox, error) {
	existing, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	pending := clientDeliveredSources(existing)
	if len(pending) == 0 {
		return nil, apperrors.NewStatusError(http.StatusConflict,
			"no sandbox source is delivered by a client; nothing is waiting to be delivered")
	}
	// Repeated completion confirms the immutable commit without restarting a
	// sandbox. Reports may cover a subset; only the last source resumes it.
	if len(input.Sources) == 0 {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "no sources reported")
	}
	if existing.SourceDeliveredAt == nil && !sandboxHasNeverRun(existing.State) {
		return nil, apperrors.NewStatusError(http.StatusConflict, "sandbox is not awaiting its source")
	}
	selected := []gitSourceEntry{}
	for _, entry := range pending {
		if entry.source.Slug != nil {
			if _, ok := input.Sources[*entry.source.Slug]; ok {
				selected = append(selected, entry)
			}
		}
	}
	if err := verifySourcePushCommits(selected, input.Sources); err != nil {
		return nil, err
	}
	if existing.SourceDeliveredAt != nil {
		return existing, nil
	}
	return s.recordSandboxIntent(ctx, projectID, sandboxID, model.DesiredStatePresent, false, "", func(sb *model.Sandbox) {
		if sb.SourceDeliveries == nil {
			sb.SourceDeliveries = map[string]sourcecache.Delivery{}
		}
		for slug := range input.Sources {
			sb.SourceDeliveries[slug] = sourcecache.Delivery{Status: sourcecache.Delivered}
		}
		all := true
		for _, entry := range clientDeliveredSources(sb) {
			if entry.source.Slug == nil || sb.SourceDeliveries[*entry.source.Slug].Status != sourcecache.Delivered {
				all = false
			}
		}
		if all {
			now := time.Now().UTC()
			sb.SourceDeliveredAt = &now
		}
	})
}

// verifySourcePushCommits checks the client's report against what the sandbox
// is waiting for: every push-delivered source named, each at the commit its
// checkout fixed at create, and nothing else. A slug the sandbox does not push
// is refused rather than ignored — it means the client pushed into a
// repository this sandbox does not materialize from, so its own report is
// wrong about what was delivered.
func verifySourcePushCommits(pending []gitSourceEntry, reported map[string]string) error {
	expected := make(map[string]string, len(pending))
	for _, entry := range pending {
		slug := ""
		if entry.source.Slug != nil {
			slug = strings.TrimSpace(*entry.source.Slug)
		}
		if slug == "" {
			return apperrors.NewStatusError(http.StatusConflict,
				"sandbox source has no slug to report a push for")
		}
		commit := ""
		if entry.source.Checkout != nil && entry.source.Checkout.Commit != nil {
			commit = strings.ToLower(strings.TrimSpace(*entry.source.Checkout.Commit))
		}
		if commit == "" {
			return apperrors.NewStatusError(http.StatusConflict,
				fmt.Sprintf("sandbox source %q does not name a commit to check out", slug))
		}
		expected[slug] = commit
	}
	for slug := range reported {
		if _, ok := expected[strings.TrimSpace(slug)]; !ok {
			return apperrors.NewStatusError(http.StatusConflict,
				fmt.Sprintf("source %q is not awaiting a push", strings.TrimSpace(slug)))
		}
	}
	for slug, commit := range expected {
		value, ok := reported[slug]
		if !ok {
			return apperrors.NewStatusError(http.StatusConflict,
				fmt.Sprintf("source %q was not reported as pushed", slug))
		}
		if reportedCommit := strings.ToLower(strings.TrimSpace(value)); reportedCommit != commit {
			return apperrors.NewStatusError(http.StatusConflict,
				fmt.Sprintf("pushed commit %q for source %q does not match the source's commit %q", reportedCommit, slug, commit))
		}
	}
	return nil
}

func (s *Service) ReconcileSandbox(ctx context.Context, projectID, sandboxID string) (*model.Sandbox, error) {
	sandbox, err := s.scheduleSandboxReconcile(ctx, projectID, sandboxID)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	return sandbox, nil
}

// RegisterSandboxProvider registers a runtime sandbox provider.
func (s *Service) RegisterSandboxProvider(id string, provider sandbox.Provider) {
	if s.sandboxProviders != nil {
		s.sandboxProviders.RegisterProvider(id, provider)
	}
}

// SandboxProviderManager returns the service-owned provider manager.
func (s *Service) SandboxProviderManager() *sandbox.ProviderManager {
	return s.sandboxProviders
}

// NewSandboxReconciler returns the service-wired sandbox reconciler.
func (s *Service) NewSandboxReconciler() *SandboxReconciler {
	return NewSandboxReconciler(
		s.store,
		WithSandboxProviderManager(s.sandboxProviders),
		WithSandboxReconcileEngine(s.engine),
		WithArchiveRetention(s.archiveRetention),
		WithServerPeerID(s.serverPeerID),
		WithBuiltBeforeRepin(s.repinBuiltBeforeForRebuild),
	)
}

// RegisterSandboxProviderDefinition registers provider metadata without an implementation.
func (s *Service) RegisterSandboxProviderDefinition(id string, definition ProviderDefinition) {
	if s.sandboxProviders != nil {
		s.sandboxProviders.RegisterProviderDefinition(id, definition)
	}
}

// ListSandboxProviderNames returns registered runtime provider IDs.
func (s *Service) ListSandboxProviderNames() []string {
	if s.sandboxProviders == nil {
		return nil
	}
	return s.sandboxProviders.ListProviders()
}

// DefaultSandboxProviderName returns the active process default provider ID.
func (s *Service) DefaultSandboxProviderName() string {
	if s.sandboxProviders == nil {
		return ""
	}
	s.sandboxProviders.EnsureDefaultAvailable()
	return s.sandboxProviders.DefaultProviderName()
}

// ListSandboxProviderStatuses returns statuses for registered runtime providers.
func (s *Service) ListSandboxProviderStatuses() map[string]ProviderStatus {
	if s.sandboxProviders == nil {
		return nil
	}
	return s.sandboxProviders.ListProviderStatuses()
}

// ListSandboxProviderCatalog returns registered provider definitions with status.
func (s *Service) ListSandboxProviderCatalog() []SandboxProviderCatalogItem {
	if s.sandboxProviders == nil {
		return nil
	}
	statuses := s.sandboxProviders.ListProviderStatuses()
	definitions := s.sandboxProviders.ListProviderDefinitions()
	out := make([]SandboxProviderCatalogItem, 0, len(definitions))
	for id, definition := range definitions {
		name := definition.Name
		if name == "" {
			name = id
		}
		description := definition.Description
		if description == "" {
			description = "Built-in " + name + " sandbox driver"
		}
		out = append(out, SandboxProviderCatalogItem{
			ID:           id,
			Name:         name,
			Icon:         definition.Icon,
			Description:  description,
			Capabilities: statuses[id],
			ConfigFields: definition.ConfigFields,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
