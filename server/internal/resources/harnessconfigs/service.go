package harnessconfigs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/devbundles"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"golang.org/x/net/http2"
	"gorm.io/gorm"
)

type Service struct {
	store     *store.Store
	inspector imageInspector
	// verified is shared by every inspector of bundles, whichever reads them.
	verified  *verifiedBundles
	harnesses harnessdefs.References
	// platformFetchBackoff replaces the package's platformFetchBackoff when
	// set, so a test need not wait out the real one.
	platformFetchBackoff []time.Duration
	requireBuiltInImages bool
	sandboxes            SandboxRuntime
	servers              Servers
}

// SetEndpointPolicy says where a bundle a person names may be fetched from.
// Until it is set, only public addresses.
func (s *Service) SetEndpointPolicy(policy sandbox.EndpointPolicy) {
	if inspector, ok := s.inspector.(defaultImageInspector); ok {
		inspector.person = policy.Transport()
		s.inspector = inspector
	}
}

// NewService builds the service. servers is the cluster membership a
// sign-in asks before it is stored (ADR 26-12-15-359 §2).
func NewService(store *store.Store, harnesses harnessdefs.References, requireBuiltInImages bool, servers Servers) *Service {
	if servers == nil {
		panic("harnessconfigs: the cluster's servers are required")
	}
	verified := &verifiedBundles{store: store}
	return &Service{
		store:                store,
		servers:              servers,
		inspector:            defaultImageInspector{verified: verified},
		verified:             verified,
		harnesses:            harnesses,
		requireBuiltInImages: requireBuiltInImages,
	}
}

// SetDevelopmentBundles lets seeding resolve harness metadata from the
// development bundles. They are in no daemon or registry: in copy-mode only
// in the layouts the watcher exported, and in build-mode nowhere until a pool
// builds them, so without this every built-in harness is skipped at startup
// and the project has no harness to run.
func (s *Service) SetDevelopmentBundles(bundles *devbundles.Set) {
	s.inspector = newDevImageInspector(bundles, s.inspector, s.verified)
}

func (s *Service) ListHarnessConfigs(ctx context.Context, projectID string) ([]model.HarnessConfig, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	configs, err := s.store.ListHarnessConfigs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return configs, nil
}

func (s *Service) CreateHarnessConfig(ctx context.Context, projectID string, input services.CreateHarnessConfigBody) (*model.HarnessConfig, error) {
	_, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	if input.Bundle.Set && input.Extends.Set {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "supply either bundle or extends, not both")
	}
	if input.Extends.Set {
		return s.createVariant(ctx, projectID, input)
	}
	// A harness is its bundle (ADR 26-10-16-423 §2, ADR 26-11-01-122).
	bundle := strings.TrimSpace(input.Bundle.Or(""))
	if bundle == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "harness bundle is required")
	}
	// The labels are authoritative. Inspect them once here to snapshot the
	// harness metadata onto the config; nothing re-reads them afterward.
	if s.inspector == nil {
		return nil, apperrors.NewStatusError(http.StatusServiceUnavailable, "bundle inspection is unavailable")
	}
	inspected, err := s.resolveHarness(ctx, s.platformBundle(), bundle)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}

	name := strings.TrimSpace(input.Name.Or(""))
	slug := strings.TrimSpace(input.Slug.Or(""))
	// A manifest may name the harness, and needs not: a bundle that declares
	// none is registered under the name the caller gave (ADR 0086 §5), which is
	// why nothing here dereferences an absent harness block.
	if imageHarness := inspected.Harness; imageHarness != nil {
		if name == "" {
			name = strings.TrimSpace(imageHarness.Name)
		}
		if slug == "" {
			slug = strings.TrimSpace(imageHarness.ID)
		}
	}
	if slug == "" && name != "" {
		slug = harnessdefs.Slugify(name)
	}
	if name == "" {
		name = slug
	}
	if slug == "" || name == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "harness config name or slug is required")
	}
	if err := services.CheckName("harness config", name); err != nil {
		return nil, err
	}
	overrides, err := fileOverridesFromAPI(input.FileOverrides.Or(nil))
	if err != nil {
		return nil, err
	}
	if err := harnessdefs.ValidateSlug(slug); err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if _, err := s.store.GetHarnessConfigBySlug(ctx, projectID, slug); err == nil {
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("harness config slug %q already in use", slug))
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	// The label is the whole snapshot of the bundle's files. A person's files
	// given beside it are the config's first overrides (ADR 26-11-04-028 §3):
	// the bundle owns Files, and nothing a caller sends writes it.
	//
	// No check that a run command came back, either: a bundle that declares
	// none is taken to install the conventional harness.RunCommand, which
	// conventionCommands supplies (ADR 0086 §3). The label validator already
	// rejects a blank one.
	config := &model.HarnessConfig{
		ProjectID:     projectID,
		Slug:          slug,
		Name:          name,
		Bundle:        bundle,
		BundleDigest:  inspected.BundleDigest,
		FileOverrides: overrides,
	}
	snapshotImageMetadata(config, inspected)
	if err := s.store.CreateHarnessConfig(ctx, config); err != nil {
		return nil, harnessConfigNameTaken(err, name)
	}
	stored, err := s.store.GetHarnessConfig(ctx, projectID, config.ID)
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// harnessConfigNameTaken answers the store's refusal of a name another harness
// config in the project holds as a conflict naming it, and leaves any other
// error as it is. The refusal comes from the unique index alone, so two
// creates that race for one name get the same answer as a create after the
// first.
func harnessConfigNameTaken(err error, name string) error {
	if errors.Is(err, store.ErrHarnessConfigNameTaken) {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("harness config name %q already in use", name))
	}
	return err
}

func (s *Service) GetHarnessConfig(ctx context.Context, projectID, configID string) (*model.HarnessConfig, error) {
	config, err := s.store.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	return config, nil
}

func (s *Service) UpdateHarnessConfig(ctx context.Context, projectID, configID string, input services.UpdateHarnessConfigBody) (*model.HarnessConfig, error) {
	config, err := s.store.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	if input.Revision != config.Revision {
		return nil, apperrors.NewStatusError(http.StatusConflict, "harness configuration changed; reload it before saving")
	}

	if input.Extends.Set {
		if input.Bundle.Set || input.Name.Set || input.FileOverrides.Set || input.EnvOverrides.Set || input.Egress.Set {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "a harness bundle source is changed on its own")
		}
		return s.extendConfig(ctx, config, input.Extends.Value)
	}
	// A bundle registered for the config is a new manifest, read and written
	// the way a refresh does. It is registered on its own: the snapshot it
	// takes rewrites the files and the egress hosts a person would be setting
	// beside it, and one request saved as two writes could keep half of it.
	if bundle, ok := input.Bundle.Get(); ok {
		if input.Name.Set || input.FileOverrides.Set || input.EnvOverrides.Set || input.Egress.Set {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "a harness bundle is registered on its own, with no other change beside it")
		}
		if strings.TrimSpace(bundle) == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "harness bundle is required")
		}
		if config.BuiltIn {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "a built-in harness tracks the bundle its server ships")
		}
		metadata, err := s.reinspect(ctx, config, bundle)
		if err != nil {
			return nil, err
		}
		config.ExtendsID = nil
		return s.resnapshot(ctx, config, bundle, metadata)
	}
	if nameValue, ok := input.Name.Get(); ok {
		name := strings.TrimSpace(nameValue)
		if name == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "harness config name is required")
		}
		if err := services.CheckName("harness config", name); err != nil {
			return nil, err
		}
		config.Name = name
	}
	if apiFiles, ok := input.FileOverrides.Get(); ok {
		overrides, err := fileOverridesFromAPI(apiFiles)
		if err != nil {
			return nil, err
		}
		// A config from before the set existed may still hold a person's
		// files in Files, shown to the caller as the bundle's. Writing the set
		// would end the split that moves them out, so it waits for the
		// re-snapshot that does it (ADR 26-11-04-028 §6). A built-in is split
		// by the first seed; a config registered by hand, by a refresh.
		if config.FileOverrides == nil {
			return nil, unsplitConflict(config)
		}
		config.FileOverrides = overrides
	}
	if env, ok := input.EnvOverrides.Get(); ok {
		overrides, err := envOverridesFromAPI(config, env)
		if err != nil {
			return nil, err
		}
		config.EnvOverrides = overrides
	}
	var personLevel *egress.Policy
	if level, ok := input.Egress.Get(); ok {
		if config.Egress, err = services.EgressPolicyToModel(level); err != nil {
			return nil, err
		}
		personLevel = &config.Egress
	}
	if err := s.updateHarnessConfig(ctx, config, personLevel); err != nil {
		return nil, harnessConfigNameTaken(err, config.Name)
	}
	stored, err := s.store.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// RefreshHarnessConfigImage re-inspects the config's bundle, or its manifest
// file, and re-snapshots the label metadata and digest onto it.
//
// Registration snapshots the labels once and nothing re-reads them, which is
// correct for an immutable reference but leaves a config pointing at a rebuilt
// tag describing a bundle that no longer exists. Built-in configs get this for
// free from SeedBuiltIns on every server start; a config registered from a
// user-supplied bundle has no such trigger, and without one its BundleDigest
// can never move — so no sandbox created from it could ever report an
// available upgrade (ADR 0016 §7).
//
// Re-snapshotting the bundle's baseline leaves the saved overlay intact,
// exactly as seeding does.
func (s *Service) RefreshHarnessConfigImage(ctx context.Context, projectID, configID string) (*model.HarnessConfig, error) {
	config, err := s.store.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	if config.ExtendsID != nil {
		parent, err := s.store.GetHarnessConfig(ctx, projectID, *config.ExtendsID)
		if err != nil {
			return nil, err
		}
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("harness follows %s; refresh that parent instead", parent.Slug))
	}
	metadata, err := s.reinspect(ctx, config, config.Bundle)
	if err != nil {
		return nil, err
	}
	return s.resnapshot(ctx, config, config.Bundle, metadata)
}

// reinspect inspects bundle, the one config has or the one being registered
// for it.
func (s *Service) reinspect(ctx context.Context, config *model.HarnessConfig, bundle string) (imageMetadata, error) {
	if s.inspector == nil {
		return imageMetadata{}, apperrors.NewStatusError(http.StatusServiceUnavailable, "bundle inspection is unavailable")
	}
	bundle = strings.TrimSpace(bundle)
	// A harness registered before bundles has a manifest its image's labels
	// gave it, and no image any more (internal/database): it keeps that
	// manifest until a bundle is registered for it, and a refresh has nothing
	// to read it again from.
	if bundle == "" {
		return imageMetadata{}, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("harness config %s was registered before bundles: register its bundle to refresh it", config.Slug))
	}
	// What a person named stays theirs however long after it is read again.
	if config.PersonSet {
		ctx = model.WithPersonWrite(ctx)
	}
	metadata, err := s.resolveHarness(ctx, s.platformBundle(), bundle)
	if err != nil {
		return imageMetadata{}, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	return metadata, nil
}

// resnapshot writes what reinspect read of config's bundle onto it.
func (s *Service) resnapshot(ctx context.Context, config *model.HarnessConfig, bundle string, metadata imageMetadata) (*model.HarnessConfig, error) {
	bundle = strings.TrimSpace(bundle)
	config.Bundle, config.BundleDigest = bundle, metadata.BundleDigest
	splitFileOverrides(config, bundleFiles(metadata))
	snapshotImageMetadata(config, metadata)
	if err := s.publishSnapshot(ctx, config); err != nil {
		return nil, err
	}

	slog.InfoContext(ctx, "refreshed harness config",
		"harnessConfigId", config.ID, "bundle", bundle,
		"bundleDigest", metadata.BundleDigest)
	stored, err := s.store.GetHarnessConfig(ctx, config.ProjectID, config.ID)
	if err != nil {
		return nil, err
	}
	return stored, nil
}

func (s *Service) SetDefaultHarnessConfig(ctx context.Context, projectID, configID string) (*model.Project, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	config, err := s.store.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	project.DefaultHarnessConfigID = config.ID
	if err := s.store.UpsertProject(ctx, project); err != nil {
		return nil, err
	}
	return s.store.GetProject(ctx, projectID)
}

// UnsetDefaultHarnessConfig clears the project's default harness config when it
// currently points at configID, leaving the project with no default. New
// sandboxes created without an explicit harness are then refused until one is
// named or a new default is set (ADR 0048). Clearing a config that is not the
// default is rejected so the intent is unambiguous; this is also how a client
// releases the default before disabling that harness.
func (s *Service) UnsetDefaultHarnessConfig(ctx context.Context, projectID, configID string) (*model.Project, error) {
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	config, err := s.store.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	if project.DefaultHarnessConfigID != config.ID {
		return nil, apperrors.NewStatusError(http.StatusConflict, "harness config is not the project default")
	}
	project.DefaultHarnessConfigID = ""
	if err := s.store.UpsertProject(ctx, project); err != nil {
		return nil, err
	}
	return s.store.GetProject(ctx, projectID)
}

// builtInDeleteHint is what to do instead of deleting a built-in, when there is
// anything to do: one with a person's files or environment can be reset to
// nothing but its bundle (ADR 26-11-02-152 §3, ADR 26-12-18-506 §4); one with
// none is already there.
func builtInDeleteHint(config *model.HarnessConfig) string {
	if len(config.FileOverrides) == 0 && len(config.EnvOverrides) == 0 {
		return ""
	}
	return fmt.Sprintf("; run `discobox admin harness reset --include-overrides %s` to return it to its bundle's defaults", config.Slug)
}

func (s *Service) DeleteHarnessConfig(ctx context.Context, projectID, configID string) error {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return apperrors.NotFound(err, "project not found")
	}
	config, err := s.store.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return apperrors.NotFound(err, "harness config not found")
	}
	// Deleting a built-in is meaningless: the server seeds it again on the next
	// start. Deconfiguring is the way to turn one off — but only where that
	// would do something, so the refusal does not send anyone to a command that
	// answers "already off" or refuses them in turn.
	if config.BuiltIn {
		return apperrors.NewStatusError(http.StatusConflict,
			fmt.Sprintf("harness %q is built in and cannot be deleted%s", config.Slug, builtInDeleteHint(config)))
	}
	// No discobox runs the config, but discoboxes it was attached to, and
	// those handed a secret on under its delegate bindings, held what it
	// delivered: they are marked.
	var markHolders store.BindingsDeletedFunc
	if s.sandboxes != nil {
		markHolders = func(txStore *store.Store, txDB *gorm.DB, deleted []model.SecretBinding) error {
			return s.sandboxes.MarkBindingHoldersDirtyTx(ctx, txStore, txDB, projectID, deleted)
		}
	}
	if err := s.store.DeleteHarnessConfig(ctx, projectID, configID, markHolders); err != nil {
		if errors.Is(err, store.ErrInUse) {
			return apperrors.NewStatusError(http.StatusConflict, err.Error())
		}
		return apperrors.NotFound(err, "harness config not found")
	}
	return nil
}

// SeedBuiltIns creates the included harness configs for a project and keeps their
// bundles current. Built-in configs track their bundle unconditionally: a dev
// rebuild bumps DISCOBOX_HARNESS_<SLUG>_BUNDLE and restarts the server, and the
// new bundle is clobbered in here along with a fresh snapshot of its label
// metadata.
//
// The bundle is inspected on every pass, even when the reference is unchanged.
// A reference is not an identity: `:local` and other stable dev tags are
// rebuilt in place, so comparing references alone would leave BundleDigest
// pinned to a build that no longer exists under that tag. Sandbox upgrade
// detection compares digests (ADR 0016 §7), so a digest that never moves
// reports every sandbox as current forever.
//
// Seeding leaves the saved overlay alone — a rebuilt harness keeps whatever
// discoboxes saved to it. Best-effort per harness: one whose bundle cannot be
// inspected is logged and skipped so an unavailable bundle never blocks startup.
func (s *Service) SeedBuiltIns(ctx context.Context, projectID string) error {
	_, err := s.seedBuiltIns(ctx, projectID)
	return err
}

// skippedSeed is a built-in a seeding pass skipped, and why.
type skippedSeed struct {
	slug, bundle string
	err          error
}

// seedBuiltIns is SeedBuiltIns, answering the built-ins it skipped.
func (s *Service) seedBuiltIns(ctx context.Context, projectID string) ([]skippedSeed, error) {
	// The built-ins are the server's own, whoever's request seeds them.
	ctx = model.AsServerWork(ctx)
	var skipped []skippedSeed
	if s.inspector == nil {
		return skipped, nil
	}
	platformBundle := s.platformBundle()
	attempted, resolved := 0, 0
	for _, seed := range s.seeds() {
		bundle := strings.TrimSpace(seed.Bundle)
		if bundle == "" {
			skipped = append(skipped, skippedSeed{slug: seed.Slug, err: errors.New("no bundle")})
			continue
		}
		existing, err := s.store.GetHarnessConfigBySlug(ctx, projectID, seed.Slug)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if existing != nil && !existing.BuiltIn {
			return nil, fmt.Errorf("built-in harness %s conflicts with a user-created harness config", seed.Slug)
		}
		attempted++
		metadata, inspectErr := s.resolveHarness(ctx, platformBundle, bundle)
		if inspectErr != nil {
			if s.requireBuiltInImages {
				return nil, fmt.Errorf("inspect release harness %s (bundle %s): %w", seed.Slug, bundle, inspectErr)
			}
			slog.WarnContext(ctx, "skip built-in harness seed; bundle unavailable",
				"slug", seed.Slug, "bundle", bundle, "error", inspectErr)
			skipped = append(skipped, skippedSeed{slug: seed.Slug, bundle: bundle, err: inspectErr})
			continue
		}
		resolved++
		// The secret declarations are compared too: one snapshotted by a
		// server that did not read a field of them yet (a rejection scope, ADR
		// 26-10-13-595) carries the digest and not the field, and would
		// otherwise be skipped for good. So is the split of a person's files
		// out of Files (ADR 26-11-04-028 §6): a built-in from before it is
		// re-snapshotted on the first pass, against the bundle it is on, so
		// none is left waiting on a bundle that may not move for a while. The
		// presentation (ADR 26-11-19-641 §4) and the providers (ADR
		// 26-12-15-359 §1) are the same case: a built-in's bundle declared
		// them before any server kept them.
		// Refresh stale hook snapshots when declarations or canonical names differ.
		if existing != nil && existing.FileOverrides != nil &&
			existing.Bundle == bundle && existing.BundleDigest == metadata.BundleDigest &&
			existing.ManifestDigest == manifestDigest(metadata) &&
			sameSecretDeclarations(existing.Secrets, declaredSecrets(metadata.Harness)) &&
			sameClientDeclarations(existing, metadata.Harness) &&
			sameHookEvents(existing.HookEvents, declaredHookEvents(metadata.Harness)) {
			continue
		}
		if existing == nil {
			config := &model.HarnessConfig{
				ProjectID: projectID, Slug: seed.Slug, Name: seed.Name,
				BuiltIn: true, Bundle: bundle, BundleDigest: metadata.BundleDigest,
				FileOverrides: []model.HarnessConfigFile{},
			}
			snapshotImageMetadata(config, metadata)
			if err := s.store.CreateHarnessConfig(ctx, config); err != nil {
				return nil, fmt.Errorf("seed built-in harness %s named %q: %w", seed.Slug, seed.Name, err)
			}
			slog.InfoContext(ctx, "seeded built-in harness config",
				"harnessConfigId", config.ID, "slug", seed.Slug, "bundle", bundle)
			continue
		}
		existing.Bundle, existing.BundleDigest = bundle, metadata.BundleDigest
		splitFileOverrides(existing, bundleFiles(metadata))
		snapshotImageMetadata(existing, metadata)
		if err := s.publishSnapshot(ctx, existing); err != nil {
			return nil, err
		}

	}
	if attempted > 0 && resolved == 0 {
		slog.ErrorContext(ctx, "all built-in harness seeds failed; existing harness configs retained; check development image watcher and bundle availability",
			"projectId", projectID, "attempted", attempted)
	}
	return skipped, nil
}

// EnsureHarnessAvailable fails when a project has no harness config at all.
//
// Seeding is best-effort per harness, and that is right while some of them
// seeded: the project is short a harness and every other one still runs. None
// of them is a different condition. Sandbox create resolves an explicit harness
// or the project default and refuses when it has neither (ADR 0048), so a
// project with no config has no path left that ends anywhere but an error, and
// the causes — a bundle published without its manifest labels, a daemon that
// is not running, a registry that cannot be reached — are all outside what anyone
// can fix from inside the product. The server's startup calls this and refuses
// to serve; nothing else has to, because nothing else can be first.
//
// Any config counts, not only a built-in. A project seeded on an earlier boot,
// or one whose only harness was registered by hand, has something to run
// whatever this boot's bundles do.
//
// With none, it seeds once more before it gives up, and that pass's skipped
// built-ins are the reasons it gives. Every built-in composes on the one
// platform bundle, so a fetch of it that failed through its retries — a
// registry resetting a stream as a frozen host resumes — skipped them all,
// and a fetch that works now seeds them instead of failing the start (#1627).
// The reasons are that pass's rather than the first's, so they are what is
// still wrong, and in the error rather than in a log line above it.
func (s *Service) EnsureHarnessAvailable(ctx context.Context, projectID string) error {
	configs, err := s.store.ListHarnessConfigs(ctx, projectID)
	if err != nil {
		return err
	}
	if len(configs) > 0 {
		return nil
	}
	if s.inspector == nil {
		return fmt.Errorf("project %s has no harness to run: bundle inspection is unavailable", projectID)
	}
	skipped, err := s.seedBuiltIns(ctx, projectID)
	if err != nil {
		return err
	}
	if configs, err = s.store.ListHarnessConfigs(ctx, projectID); err != nil {
		return err
	}
	if len(configs) > 0 {
		return nil
	}
	if len(skipped) == 0 {
		return fmt.Errorf("project %s has no harness, and no built-in harnesses are defined", projectID)
	}
	reasons := make([]string, 0, len(skipped))
	transient := false
	for _, seed := range skipped {
		if seed.bundle == "" {
			reasons = append(reasons, fmt.Sprintf("%s: %v", seed.slug, seed.err))
			continue
		}
		reasons = append(reasons, fmt.Sprintf("%s (%s): %v", seed.slug, seed.bundle, seed.err))
		transient = transient || transientFetchError(seed.err)
	}
	reason := strings.Join(reasons, "; ")
	if transient {
		reason += " (a bundle that could not be fetched is fetched again when the server next starts)"
	}
	return fmt.Errorf("project %s has no harness to run: %s", projectID, reason)
}

// updateHarnessConfig saves config, and the egress level a person set on it
// when personLevel is given: the whole-row save never writes that level
// (store.SetHarnessConfigEgress). A level given marks the config's
// discoboxes for an egress push in the same transaction (ADR 26-10-01-032
// §5); a change to the hosts its bundle declares is marked where the bundle is
// re-snapshotted, with its secret routes.
func (s *Service) updateHarnessConfig(ctx context.Context, config *model.HarnessConfig, personLevel *egress.Policy) error {
	return s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if err := txStore.UpdateHarnessConfig(ctx, config); err != nil {
			return err
		}
		if personLevel != nil {
			if err := txStore.SetHarnessConfigEgress(ctx, config.ProjectID, config.ID, *personLevel); err != nil {
				return err
			}
			config.Revision++
		}
		return s.markEgressChangedTx(ctx, txStore, txDB, config, personLevel != nil)
	})
}

// markEgressChangedTx marks the egress push of config's discoboxes when its
// egress level changed, in the caller's transaction (ADR 26-10-01-032 §5).
func (s *Service) markEgressChangedTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, config *model.HarnessConfig, changed bool) error {
	if !changed || s.sandboxes == nil {
		return nil
	}
	return s.sandboxes.MarkProxyPolicyChangedTx(ctx, txStore, txDB, config.ProjectID, "", config.ID)
}

// pins is what a harness config pins a sandbox to: its bundle, and the
// manifest composed from it.
type pins struct {
	bundle   string
	manifest string
}

func configPins(config *model.HarnessConfig) pins {
	return pins{bundle: config.BundleDigest, manifest: config.ManifestDigest}
}

func (p pins) empty() bool {
	return strings.TrimSpace(p.bundle) == ""
}

// applyResolvedPins is the single place a harness config's resolved bundle
// reaches its sandboxes (ADR 0082 §1, ADR 26-10-16-423 §7).
//
// The rule is stated on the fields rather than on a list of callers: wherever
// BundleDigest or ManifestDigest is written to a value different from the one it
// replaced, that config's eligible stopped sandboxes are re-pinned onto it. A
// built-in reseeded at startup and a custom harness re-pulled by its owner are
// the same event to a sandbox running it, so they go through the same
// function instead of each remembering independently — and a future writer of
// the fields inherits the behavior by calling this rather than by being
// amended into a list.
//
// Pins that did not move do nothing: the fan-out costs a query per config, and
// SeedBuiltIns runs on every project ensure.
//
// Best effort. The pins are already persisted by the time this runs, so a
// failure here loses the upgrade, not the refresh — and the sandboxes it
// missed keep reporting an available upgrade and are picked up the next time
// this config's pins move.
func (s *Service) applyResolvedPins(ctx context.Context, projectID, configID string, previous, resolved pins) {
	if s.sandboxes == nil || resolved.empty() || previous == resolved {
		return
	}
	if err := s.sandboxes.UpgradeHarnessConfigSandboxes(ctx, projectID, configID); err != nil {
		slog.WarnContext(ctx, "harness bundle resolved but sandbox upgrade sweep failed",
			"harnessConfigId", configID, "previousBundleDigest", previous.bundle,
			"bundleDigest", resolved.bundle, "previousManifestDigest", previous.manifest,
			"manifestDigest", resolved.manifest, "error", err)
	}
}

// seeds are the built-in harness configs: every harness in the registry,
// `shell` included. `shell` is an ordinary harness bundle rather than a
// different kind of thing, so nothing here treats it differently (ADR 0043).
func (s *Service) seeds() []harnessdefs.Seed {
	return harnessdefs.Seeds(s.harnesses, s.requireBuiltInImages)
}

// resolveHarness inspects what a harness config is snapshotted from: its
// harness bundle, composed on the platform bundle (ADR 26-10-16-423 §2). The
// result is the bundle's manifest and digest.
func (s *Service) resolveHarness(ctx context.Context, platformBundle *platformBundle, bundleRef string) (imageMetadata, error) {
	bundleRef = strings.TrimSpace(bundleRef)
	if bundleRef == "" {
		return imageMetadata{}, fmt.Errorf("harness bundle is required: a harness's manifest is read from its bundle")
	}
	base, err := platformBundle.inspect(model.AsServerWork(ctx))
	if err != nil {
		return imageMetadata{}, err
	}
	// The manifest is composed from the labels alone, so it is what admits
	// the bundle to having its layers read.
	var inspected imageMetadata
	if s.serverBundle(bundleRef) {
		ctx = model.AsServerWork(ctx)
	}
	harnessBundle, err := s.inspector.InspectBundle(ctx, bundleRef, func(labels map[string]string) error {
		composed, composeErr := composeBundleMetadata(base, bundleInspection{Labels: labels})
		inspected.ImageMetadata = composed
		return composeErr
	})
	if err != nil {
		return imageMetadata{}, err
	}
	inspected.BundleDigest = harnessBundle.Digest
	return inspected, nil
}

// serverBundle reports whether bundleRef is one the server's own
// configuration names: a person naming it names nothing of theirs.
func (s *Service) serverBundle(bundleRef string) bool {
	for _, seed := range s.seeds() {
		if strings.TrimSpace(seed.Bundle) == bundleRef {
			return true
		}
	}
	return false
}

// platformBundle is the platform bundle this server's release pins, inspected
// once by whatever resolves several harnesses on it, and only when one needs
// it. A transient failure to fetch it is retried (fetch); what it ends on, the
// bundle or the error, is every harness's on it for the rest of the pass.
type platformBundle struct {
	inspector imageInspector
	ref       string
	// backoff is how long a transiently failed fetch waits before each retry.
	backoff   []time.Duration
	once      sync.Once
	inspected bundleInspection
	err       error
}

// platformBundle is the platform bundle the service's references name, which
// server configuration resolves (config.Load); none is an error at the first
// harness that needs it, as a seed with no bundle is.
func (s *Service) platformBundle() *platformBundle {
	backoff := s.platformFetchBackoff
	if backoff == nil {
		backoff = platformFetchBackoff
	}
	return &platformBundle{inspector: s.inspector, ref: strings.TrimSpace(s.harnesses.PlatformBundle), backoff: backoff}
}

// admitPlatform admits a platform bundle by its layer, which the composition
// of every harness on it reads.
func admitPlatform(labels map[string]string) error {
	if _, ok := labels[harness.ImageLayerLabelPrefix+harness.PlatformLayer]; !ok {
		return fmt.Errorf("platform bundle carries no %s%s layer", harness.ImageLayerLabelPrefix, harness.PlatformLayer)
	}
	return nil
}

func (p *platformBundle) inspect(ctx context.Context) (bundleInspection, error) {
	p.once.Do(func() {
		if p.ref == "" {
			p.err = fmt.Errorf("no platform bundle is configured: a harness's manifest is composed on one")
			return
		}
		p.inspected, p.err = p.fetch(ctx)
	})
	return p.inspected, p.err
}

// platformFetchBackoff is how long a transiently failed fetch of the platform
// bundle waits before each retry: about fifteen seconds in all, well inside the
// time a CLI gives a server to start.
var platformFetchBackoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// fetch inspects the platform bundle, trying again after a transient failure
// to read it. Every built-in harness composes on this one bundle, so a single
// reset stream while its layers are read would otherwise skip every seed at
// once (#1627). Any other failure — a bundle refused for what it is, a
// reference that does not resolve, a registry that refuses the request —
// answers the same again and is returned at once.
func (p *platformBundle) fetch(ctx context.Context) (bundleInspection, error) {
	for attempt := 1; ; attempt++ {
		inspected, err := p.inspector.InspectBundle(ctx, p.ref, admitPlatform)
		if err == nil {
			return inspected, nil
		}
		if !transientFetchError(err) {
			return bundleInspection{}, fmt.Errorf("platform bundle: %w", err)
		}
		if attempt > len(p.backoff) || ctx.Err() != nil {
			return bundleInspection{}, fmt.Errorf("fetch platform bundle %q: failed %d times: %w", p.ref, attempt, err)
		}
		delay := p.backoff[attempt-1]
		slog.WarnContext(ctx, "platform bundle fetch failed; retrying",
			"bundle", p.ref, "attempt", attempt, "retryIn", delay, "error", err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// transientFetchError reports whether err is a failure to read a bundle that
// a later read can get past: a stream or connection cut, or a read timing out,
// once the registry's answer has begun. go-containerregistry's transport
// already retries a request that failed that way or that the registry answered
// with a status asking for another try (remote's default retry, 5xx and 429
// included); it cannot retry a layer whose body is cut part-way through, which
// is what reaches here. Anything else is answered the same again.
func transientFetchError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// net/http's own HTTP/2 stream error converts to x/net's.
	if _, ok := errors.AsType[http2.StreamError](err); ok {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok {
		return netErr.Timeout()
	}
	return false
}

// conventionCommands resolves what a terminal types for this harness: the
// image's own commands when it declares them, and the convention otherwise
// (ADR 0086 §3).
//
// The convention is resolved here, at registration, because this is where the
// reserved shell slug is known. The sandbox knows its harness by the config's
// generated id, so it cannot tell a login shell from an image that declared
// nothing — and those two must not resolve alike.
//
// A command the image's manifest declares replaces the convention. The harness
// config only records the result, which `discobox admin harness get -o json`
// shows. Neither the API nor the CLI can set either command.
//
// `shell` gets neither default. It is the one harness whose terminal *is* the
// shell being launched, so a command typed into it would be a second shell
// inside the first (ADR 0043 §1's reserved slug is the whole test).
func conventionCommands(slug string, image harness.Image) (runCommand, relaunchCommand []string) {
	if strings.TrimSpace(slug) == harness.ShellSlug {
		return append([]string{}, image.RunCommand...), append([]string{}, image.RelaunchCommand...)
	}
	runCommand = append([]string{}, image.RunCommand...)
	if len(runCommand) == 0 {
		runCommand = []string{harness.RunCommand}
	}
	relaunchCommand = append([]string{}, image.RelaunchCommand...)
	if len(relaunchCommand) == 0 {
		relaunchCommand = []string{harness.RunCommand, harness.ResumeFlag}
	}
	return runCommand, relaunchCommand
}

// snapshotImageMetadata writes the mutable fields a harness image's label
// metadata declares onto config, resolving the run and relaunch commands
// against the convention for the slug it is registered under.
//
// It takes the config rather than returning the fields because every caller
// wants exactly this set on exactly one config, and a snapshot that grows a
// field should not have to grow a return value at three call sites to reach
// them. Identity — id, slug, bundle, digests — is the caller's;
// this is only what the labels say.
func snapshotImageMetadata(config *model.HarnessConfig, inspected imageMetadata) {
	config.ManifestDigest = manifestDigest(inspected)
	metadata := inspected.ImageMetadata
	image := metadata.Harness
	if image == nil {
		image = &harness.Image{}
	}
	config.Credentials = &image.Declaration
	config.Presentation = image.Presentation
	config.Providers = image.Providers
	config.SignInOptional = image.SignInOptional
	config.RunCommand, config.RelaunchCommand = conventionCommands(config.Slug, *image)
	config.Files = bundleFiles(inspected)
	config.Secrets = declaredSecrets(image)
	config.Env = nil
	if len(metadata.Env) > 0 {
		env := make(map[string]string, len(metadata.Env))
		for k, v := range metadata.Env {
			env[k] = v
		}
		config.Env = env
	}
	config.Volumes = append([]harness.Volume{}, metadata.Volumes...)
	config.AdditionalGroups = append([]string{}, metadata.AdditionalGroups...)
	config.ImageEgressHosts = egress.Normalize(image.EgressHosts)
	config.ImageUsageRoutes = usageRoutes(image.Usage)
	config.HookEvents = declaredHookEvents(image)
}

// declaredHookEvents is the hook list a manifest declares, each event with
// its canonical name under the provider its wiring publishes as, which need
// not be the harness's ID (ADR 26-12-01-879 §2). nil stays nil: an
// undeclared list is not an empty one.
func declaredHookEvents(image *harness.Image) []model.HarnessHookEvent {
	if image == nil || image.Hooks == nil {
		return nil
	}
	events := make([]model.HarnessHookEvent, 0, len(image.Hooks.Events))
	for _, name := range image.Hooks.Events {
		events = append(events, model.HarnessHookEvent{Name: name, CanonicalName: harness.CanonicalHookEvent(image.Hooks.Provider, name)})
	}
	return events
}

// sameHookEvents reports whether a config already snapshots exactly this
// hook list, canonical names included, and the same way declared or not.
func sameHookEvents(a, b []model.HarnessHookEvent) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

// usageRoutes is the usage routes a bundle declares, normalized as the proxy
// matches them; the label was validated before it was snapshotted.
func usageRoutes(declared []modelusage.Route) []modelusage.Route {
	var routes []modelusage.Route
	for _, route := range declared {
		if normalized, err := modelusage.Normalize(route); err == nil {
			routes = append(routes, normalized)
		}
	}
	return routes
}

// bundleFiles is the file set a bundle's manifest declares, as Files
// snapshots it.
func bundleFiles(inspected imageMetadata) []model.HarnessConfigFile {
	var declared []harness.File
	if image := inspected.Harness; image != nil {
		declared = image.Files
	}
	files := make([]model.HarnessConfigFile, 0, len(declared))
	for _, file := range declared {
		files = append(files, model.HarnessConfigFile{Path: file.Path, Content: file.Content, CreateOnly: file.CreateOnly})
	}
	return files
}

// splitFileOverrides moves a person's files out of Files, once, for a config
// from before FileOverrides existed (ADR 26-11-04-028 §6), so the re-snapshot
// about to rewrite Files keeps them. A person's file is told from the bundle's
// only by its path: every entry whose path the bundle being read doesn't
// declare is moved. A config already split, or created since, is left alone.
//
// An edit to a path the bundle declares is not recovered, since it looks the
// same as the bundle changing that file; a file an older bundle declared and
// this one dropped is moved as though a person had added it, where it is
// visible and can be removed.
//
// A file save-back saved overlays Files on an unsplit config, so a box
// received the saved file, not the entry beneath it. The split moves no such
// entry: a person's file would shadow the saved one, which the move would
// then drop as though boxes never received it. The saved file takes the path
// when it is moved (ADR 26-12-18-506 §3).
func splitFileOverrides(config *model.HarnessConfig, declared []model.HarnessConfigFile) {
	if config.FileOverrides != nil {
		return
	}
	paths := make(map[string]struct{}, len(declared))
	for _, file := range declared {
		paths[file.Path] = struct{}{}
	}
	saved := make(map[string]struct{}, len(config.SavedFiles))
	for _, file := range config.SavedFiles {
		saved[file.Path] = struct{}{}
	}
	overrides := []model.HarnessConfigFile{}
	files := make([]model.HarnessConfigFile, 0, len(config.Files))
	for _, file := range config.Files {
		_, bundles := paths[file.Path]
		_, shadowed := saved[file.Path]
		switch {
		case bundles:
			files = append(files, file)
		case shadowed:
		default:
			overrides = append(overrides, file)
		}
	}
	config.Files, config.FileOverrides = files, overrides
}

// unsplitConflict refuses a person's file set on a config whose files from
// before the set existed have not been split out yet, naming what splits them.
func unsplitConflict(config *model.HarnessConfig) error {
	next := fmt.Sprintf("refresh it first (harness refresh %s)", config.Slug)
	if strings.TrimSpace(config.Bundle) == "" {
		next = fmt.Sprintf("register its bundle first (harness update %s --bundle REF)", config.Slug)
	}
	return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
		"harness %s holds files from before your files were kept apart from its bundle's, so they can't be changed until they are split: %s", config.Slug, next))
}

// fileOverridesFromAPI is a person's file set as the request gave it. It is
// never nil, since nil marks a config whose set was never written, and a path
// appears in it once.
func fileOverridesFromAPI(files []apimodel.HarnessConfigFile) ([]model.HarnessConfigFile, error) {
	overrides := make([]model.HarnessConfigFile, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		path := strings.TrimSpace(file.Path)
		if path == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "a harness file needs a path")
		}
		if _, ok := seen[path]; ok {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("harness file %q is given twice", path))
		}
		seen[path] = struct{}{}
		overrides = append(overrides, model.HarnessConfigFile{Path: path, Content: file.Content, CreateOnly: file.CreateOnly.Or(false)})
	}
	return overrides, nil
}

// envOverridesFromAPI validates a person's environment for config (ADR
// 26-12-15-359 §4): plain values a sandbox's terminals and execs are given.
// It refuses a name the discobox runs on, which would break every process in
// it, and a variable the harness declares for a credential, with its numbered
// accounts (NAME_2): a credential is bound as a secret and reaches a box as a
// sentinel, never as a plain value written on the config. An entry the
// stored set holds unchanged is not judged again; EffectiveEnv holds a stored
// value to the same two rules at delivery. An empty set is stored as none.
func envOverridesFromAPI(config *model.HarnessConfig, env map[string]string) (map[string]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	overrides := make(map[string]string, len(env))
	for name, value := range env {
		if !services.EnvVarNamePattern.MatchString(name) {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("environment variable name %q must be letters, digits and underscores, not starting with a digit", name))
		}
		// An entry the person's stored set already holds, unchanged, is
		// accepted as it is: a client sends the whole set back to change one
		// name, and a refresh that has since declared a credential at a stored
		// name, or a release that reserved one, must not block an unrelated
		// edit. EffectiveEnv withholds such an entry from every box.
		if stored, ok := config.EnvOverrides[name]; ok && stored == value {
			overrides[name] = value
			continue
		}
		if sandboxconfig.RuntimeEnvVar(name) {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("environment variable %s is one every discobox runs on and cannot be set on a harness", name))
		}
		if base, ok := config.CredentialVariable(name); ok {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("environment variable %s holds the harness's %s credential; bind a secret to it instead", name, base))
		}
		if strings.ContainsRune(value, 0) {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("environment variable %s has a NUL byte in its value", name))
		}
		overrides[name] = value
	}
	return overrides, nil
}

// manifestDigest is the digest of the composed manifest a config snapshots:
// its canonical JSON, whose maps encoding/json writes in key order. It moves
// with the harness bundle's labels and the platform's layer they are composed
// on, and with nothing else (ADR 26-10-16-423 §2).
func manifestDigest(inspected imageMetadata) string {
	encoded, err := json.Marshal(inspected.ImageMetadata)
	if err != nil {
		// A manifest that does not marshal pins nothing that matches it, so
		// the config is re-snapshotted rather than kept.
		return ""
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// declaredSecrets is an image's secret declarations as a config snapshots
// them. An image that declares no harness declares none.
func declaredSecrets(image *harness.Image) []model.HarnessConfigSecret {
	if image == nil {
		return []model.HarnessConfigSecret{}
	}
	secrets := make([]model.HarnessConfigSecret, 0, len(image.Secrets))
	for _, secret := range image.Secrets {
		secrets = append(secrets, model.HarnessConfigSecret{
			Name: secret.Name, Required: secret.Required, OneOfGroup: secret.OneOfGroup,
			// Delivery decides whether the sentinel is exported into the
			// harness's environment at all, so dropping it here would leave
			// every later layer with nothing to act on.
			Delivery:       secret.Delivery,
			RejectionScope: rejectionScope(secret.RejectionScope),
			Routes:         declaredRoutes(secret.Routes),
		})
	}
	return secrets
}

// sameSecretDeclarations reports whether a config already snapshots exactly
// these declarations, every field of each.
func sameSecretDeclarations(a, b []model.HarnessConfigSecret) bool {
	return slices.EqualFunc(a, b, func(x, y model.HarnessConfigSecret) bool {
		return x.Name == y.Name && x.Required == y.Required && x.OneOfGroup == y.OneOfGroup && x.Delivery == y.Delivery &&
			slices.EqualFunc(x.RejectionScope, y.RejectionScope, func(p, q model.HarnessSecretRejectionRule) bool {
				return p.Host == q.Host && slices.Equal(p.Paths, q.Paths) && slices.Equal(p.Statuses, q.Statuses)
			}) &&
			model.SameRoutes(x.Routes, y.Routes)
	})
}

// sameClientDeclarations reports whether config already holds what image
// declares for a client to show and sign in with, and the credential files a
// box keeps. Those and the providers compare as their JSON, the form they are
// stored in, so a field a server before it decoded away reads as a
// difference, and so does a config no server of this release has snapshotted.
func sameClientDeclarations(config *model.HarnessConfig, image *harness.Image) bool {
	if image == nil {
		image = &harness.Image{}
	}
	if config.Presentation != image.Presentation || config.SignInOptional != image.SignInOptional {
		return false
	}
	for _, pair := range [][2]any{{config.Credentials, &image.Declaration}, {config.Providers, image.Providers}} {
		stored, storedErr := json.Marshal(pair[0])
		declared, declaredErr := json.Marshal(pair[1])
		if storedErr != nil || declaredErr != nil || !bytes.Equal(stored, declared) {
			return false
		}
	}
	return true
}

// rejectionScope carries a harness secret's rejection scope onto the config,
// with each host in the one spelling the proxy reports a destination in.
func rejectionScope(rules []harness.RejectionRule) []model.HarnessSecretRejectionRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]model.HarnessSecretRejectionRule, 0, len(rules))
	for _, rule := range rules {
		out = append(out, model.HarnessSecretRejectionRule{Host: hostscope.Normalize(rule.Host), Paths: slices.Clone(rule.Paths), Statuses: slices.Clone(rule.Statuses)})
	}
	return out
}

// declaredRoutes are the routes an image declares for a secret, as the
// config records them: normalized, which the image's validation already
// checked they are.
func declaredRoutes(routes []harness.Route) []model.SecretRoute {
	var out []model.SecretRoute
	for _, route := range routes {
		out = append(out, model.SecretRoute(route))
	}
	if normalized, err := model.NormalizeRoutes(out); err == nil {
		return normalized
	}
	return out
}
