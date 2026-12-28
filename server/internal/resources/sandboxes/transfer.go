package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/tarsums"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/sandboxexport"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
)

// Export and import are the two halves of moving a discobox between servers
// (ADR 0123). Between them they have one rule that everything else follows
// from: what travels is what a container rebuild already preserves, so an
// import is an ordinary create against a restored tree and not a second way to
// bring a sandbox into being.

// ExportSandbox streams the sandbox as a `.dbox` archive: its spec, then its
// durable tree.
//
// The provider refuses a running sandbox, because a tar of a live tree is not a
// consistent one and the reader finds out only on the far side of a transfer.
// Stopping it first is the caller's decision and not something taken on their
// behalf here.
func (s *Service) ExportSandbox(ctx context.Context, projectID, sandboxID string) (io.ReadCloser, error) {
	sb, err := s.store.GetSandbox(ctx, projectID, sandboxID, store.WithSandboxSkills())
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	// An archived sandbox exports fine, and deliberately: it is a tree with no
	// container, which is exactly the shape an export reads. Refusing one would
	// mean unarchiving it -- building a container -- to copy data the archive is
	// already holding still.
	if sb.DesiredState == model.DesiredStateDeleted {
		return nil, apperrors.NewStatusError(http.StatusConflict, "sandbox is being deleted")
	}
	// The pool agent refuses a running sandbox too, and it is the authority --
	// it can see the container and this can only see what was last reported.
	// This one exists for the message: the control plane knows the discobox's
	// name, and "stop it first" is worth saying before two network hops rather
	// than after them.
	if sandboxContainerIsLive(sb) {
		return nil, apperrors.NewStatusError(http.StatusConflict,
			fmt.Sprintf("%s is %s; stop it before exporting it", sb.Name, sb.RuntimeState))
	}
	manifest, err := s.exportManifest(ctx, sb)
	if err != nil {
		return nil, err
	}
	provider, err := s.resolveProvider(ctx, sb)
	if err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, apperrors.NewStatusError(http.StatusConflict, "sandbox has no runtime to export")
	}
	// The pool comes from the row, not from ProviderState. ProviderState is only
	// written once a create has returned a runtime sandbox, so a discobox whose
	// provisioning failed -- an image the pool could not pull, an agent that was
	// not there at create -- has none, and addressing it that way answered 404
	// for exactly the discobox an export is most wanted for: broken here, and
	// worth taking somewhere that works. PoolID is on the row and immutable
	// after create.
	// The pins, not the harness config's current ones: the tree is read by
	// the agent the sandbox is pinned to (ADR 0129 §1).
	tree, err := provider.ExportTree(ctx, sandboxRefFromSandbox(sb), sandboxDelivery(sb), sb.ProviderState)
	if err != nil {
		return nil, err
	}

	reader, writer := io.Pipe()
	go func() {
		defer tree.Close()
		_ = writer.CloseWithError(sandboxexport.Write(writer, manifest, tree))
	}()
	return reader, nil
}

// sandboxContainerIsLive reports whether a container is observed doing
// something, which is the axis an export cares about.
//
// It is not model.SandboxIsLive: that one answers a wider question and counts
// `awaiting_source` as live, which is a lifecycle state rather than a container
// writing to the tree. Empty means no agent has reported yet, which is not
// `stopped` -- but it is also not a container writing, so it does not refuse.
func sandboxContainerIsLive(sb *model.Sandbox) bool {
	switch sb.RuntimeState {
	// A suspended container's processes hold the tree mid-write as surely as
	// running ones do.
	case model.SandboxRuntimeStateStarting, model.SandboxRuntimeStateRunning, model.SandboxRuntimeStateStopping, model.SandboxRuntimeStateSuspended:
		return sb.State != model.SandboxStateArchived
	default:
		return false
	}
}

// exportManifest is the control-plane half of an export.
func (s *Service) exportManifest(ctx context.Context, sb *model.Sandbox) (*sandboxexport.Manifest, error) {
	harness := sandboxexport.Harness{}
	if sb.HarnessConfigID != nil && strings.TrimSpace(*sb.HarnessConfigID) != "" {
		config, err := s.store.GetHarnessConfig(ctx, sb.ProjectID, *sb.HarnessConfigID)
		if err != nil {
			return nil, apperrors.NotFound(err, "harness config not found")
		}
		harness.Slug, harness.Name = config.Slug, config.Name
	}
	secrets, err := s.exportSecretBindings(ctx, sb)
	if err != nil {
		return nil, err
	}
	spec := sandboxexport.Spec{
		Name:        sb.Name,
		Description: sb.Description,
		Tags:        sb.Tags,
		MetaName:    sb.MetaName,
		Harness:     harness,
		Origin:      sb.Origin,
		Platform:    sb.Platform,
		Manifest:    sb.SandboxManifest,
		Secrets:     secrets,
	}
	// The ID names a row on this server only; the destination resolves the
	// harness by slug (sandboxexport.Spec).
	spec.Manifest.HarnessConfigID = nil

	from := sandboxexport.Source{
		ServerVersion: version.String(),
		ProjectID:     sb.ProjectID,
		SandboxID:     sb.ID,
	}
	if pool, err := s.store.GetPool(ctx, sb.ProjectID, sb.PoolID); err == nil && pool != nil {
		from.PoolName = pool.Name
		// A sandbox not placed since platforms were recorded has none of its
		// own, and runs on its pool's: that is the platform its tree belongs
		// to (ADR 0145 §8).
		if spec.Platform.IsZero() {
			spec.Platform = pool.Platform
		}
	}
	return &sandboxexport.Manifest{ExportedAt: time.Now().UTC(), From: from, Sandbox: spec}, nil
}

// exportSecretBindings records which environment variable the discobox's own
// use bindings deliver which named secret in, and never a value (ADR 0123 §1).
// Its harness config's and its project's bindings are the destination's to
// give.
//
// An anonymous secret's binding is left out: it has no name to resolve on the
// other side -- it was minted from a value typed at create time
// and is referenced only by ID -- so there is nothing to carry but the value,
// which is the one thing that must not travel.
func (s *Service) exportSecretBindings(ctx context.Context, sb *model.Sandbox) ([]sandboxexport.SecretBinding, error) {
	bindings, err := s.store.ListSecretBindings(ctx, sb.ProjectID, store.SecretBindingFilter{TargetKind: model.SecretBindingTargetSandbox, TargetID: sb.ID})
	if err != nil {
		return nil, err
	}
	out := make([]sandboxexport.SecretBinding, 0, len(bindings))
	for i := range bindings {
		binding := &bindings[i]
		if !binding.Use {
			continue
		}
		secret, err := s.store.GetSecret(ctx, sb.ProjectID, binding.SecretID)
		if errors.Is(err, store.ErrNotFound) {
			// A binding whose secret is gone is already not working here; it
			// does not become a reason to refuse the export.
			continue
		}
		if err != nil {
			// Anything else is this server failing to read its own store, and
			// swallowing it would drop the binding from the archive with nothing
			// said: the import would have nothing to match, so it would not warn
			// either, and the discobox would arrive quietly missing a credential.
			return nil, err
		}
		if secret.Anonymous || strings.TrimSpace(secret.Name) == "" {
			continue
		}
		out = append(out, sandboxexport.SecretBinding{Env: binding.EnvName, Secret: secret.Name, SSHIdentity: binding.SSHIdentity, Raw: binding.Raw})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ImportSandbox creates a discobox from an export stream.
//
// The order is the decision (ADR 0123 §3): the tree is restored onto the pool
// before the row exists, because a row is what wakes the reconciler, and a
// reconciler that runs before the tree lands builds a container around an empty
// workspace. Nothing here parks or waits — by the time anything can observe the
// sandbox, its data is already in place.
func (s *Service) ImportSandbox(ctx context.Context, projectID string, archive io.Reader, opts services.SandboxImportOptions) (*services.SandboxImportResult, error) {
	manifest, tree, err := sandboxexport.Read(archive)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	// Everything that can be refused is refused before the tree is read, so the
	// caller learns their harness is missing after sending a manifest rather
	// than after sending a workspace. The one exception is the name index,
	// which closes a race the check below cannot: two concurrent imports of the
	// same name. Nothing else below reaches the store to refuse.
	defer tree.Close()

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	spec := manifest.Sandbox
	// An archive is the caller's file, so its skills are held to the line a
	// create is (ADR 26-10-09-395 §1): ones the sandbox would refuse at its
	// first launch are refused here, before the tree is read.
	if err := spec.Manifest.Skills.Validate(); err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "the archive's skills: "+err.Error())
	}
	// Its skills sources too, by the same rules as a create's (ADR
	// 26-10-14-294 §2): an archive is not decoded against the API's enums, so
	// a purpose is checked here as well.
	if err := validateSkillsSources(spec.Manifest.Source, spec.Manifest.SourceCodeReferences, spec.Manifest.SkillsSources); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = strings.TrimSpace(spec.Name)
	}
	if name == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "the archive names no discobox; pass a name")
	}
	if err := services.CheckName("sandbox", name); err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error()+"; import it under another name")
	}
	taken, err := s.store.SandboxNameTaken(ctx, projectID, name)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, importNameTaken(name)
	}
	poolID := strings.TrimSpace(opts.PoolID)
	if poolID == "" {
		poolID = project.DefaultPoolID
	}
	if poolID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "no pool to import into; name one")
	}
	pool, err := s.store.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	harnessConfig, err := s.importHarnessConfig(ctx, projectID, spec.Harness, opts.Harness)
	if err != nil {
		return nil, err
	}
	// An archive is a container sandbox's tree, and a pool of either kind
	// takes it: a machine pool places it in the machine its create makes (ADR
	// 26-12-08-382 §1). A machine still never takes a tree of another
	// platform, refused below as any pool's is.
	// A discobox moves between machines, not between platforms (ADR 0145 §8):
	// its tree belongs to the platform it ran on, so no pool of another one may
	// take it. An archive from before platforms names none: it is a Linux
	// container's tree, of an architecture it does not record, so a pool of
	// another OS refuses it, and a Linux pool of any architecture takes it,
	// giving it its own platform when it is placed.
	if !spec.Platform.IsZero() {
		if err := refuseOtherPlatform(spec.Platform, pool); err != nil {
			return nil, err
		}
	} else if !pool.Platform.IsZero() && pool.Platform.OS != platform.Linux {
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("pool %q runs %s sandboxes, and an archive that records no platform is a Linux container's", pool.Name, pool.Platform.OS))
	}
	// The archive's working directory is checked as a create's is: the
	// client hands it to host tools, and an archive is no more trusted than a
	// create (ADR 26-10-15-417).
	importPlatform := spec.Platform
	if importPlatform.IsZero() {
		importPlatform = pool.Platform
	}
	if err := validateSourceWorkingDirectory(spec.Manifest.Source, importPlatform); err != nil {
		return nil, err
	}
	if err := validateSourceDirectories(spec.Manifest.Source, spec.Manifest.SourceCodeReferences, importPlatform); err != nil {
		return nil, err
	}

	if s.sandboxProviders == nil {
		return nil, fmt.Errorf("sandbox provider manager is required")
	}
	instance, err := s.store.GetSandboxProviderInstance(ctx, projectID, pool.ProviderInstanceID)
	if err != nil {
		return nil, apperrors.NotFound(err, "provider instance not found")
	}
	provider, err := s.sandboxProviders.ResolveInstance(ctx, instance)
	if err != nil {
		return nil, err
	}
	// The size the archive's discobox was made at was resolved against the
	// pool it left, and is most often that pool's default, which it never
	// asked for; an import has no size of its own to ask. So it takes its new
	// pool's default as a create asking for none does (ADR 26-11-23-445
	// §2), and a move is never refused for the size of the pool it came
	// from.
	specManifest := spec.Manifest
	if specManifest.CPUVCPUs, specManifest.MemoryBytes, err = s.resolveSandboxSize(instance, pool, 0, 0); err != nil {
		return nil, err
	}
	sandboxID, err := id.New(id.PrefixSandbox)
	if err != nil {
		return nil, err
	}
	sb := &model.Sandbox{
		ID:              sandboxID,
		ProjectID:       projectID,
		CreatedByUserID: s.importingUserID(ctx),
		PoolID:          pool.ID,
		Platform:        spec.Platform,
		Name:            name,
		Description:     spec.Description,
		SandboxManifest: specManifest,
		// The origin is the client this discobox belongs to, which a move does
		// not change. Carrying it is what gives the imported discobox a source
		// data key -- without which its primary comes up with an empty private
		// /.discobox/data-per-source/<slug> rather than the data it shares with
		// the source's other discoboxes, and its references with none -- and
		// what makes `discobox ls` in that repository list it (ADR 0123 §1).
		Origin: spec.Origin,
		// The workspace arrived with the tree, so there is nothing to clone and
		// nothing to wait for a push of. Without this the sandbox would park at
		// `awaiting_source` for a push nobody is going to make (ADR 0123 §4).
		SourceDeliveredAt: importedAt(manifest),
	}
	sb.HarnessConfigID = &harnessConfig.ID
	// The archive's copy of the tags, so the discobox lists and filters by
	// them before it has reported its meta file here (ADR 0136). It is left
	// unobserved, which the discobox's first report always replaces. An
	// archive is not trusted to hold a valid set; one that does not is dropped
	// and waits for that report.
	if len(spec.Tags) > 0 && sandboxmeta.ValidateTags(spec.Tags) == nil {
		sb.Tags = spec.Tags
	}
	// And of the name it was given (ADR 26-10-12-026 §2), on the same terms.
	// Trimmed as the file's own reader trims it.
	if spec.MetaName != nil {
		if name := strings.TrimSpace(*spec.MetaName); name != "" && sandboxmeta.ValidateName(name) == nil {
			sb.MetaName = &name
		}
	}
	// The harness pins are the destination harness config's, exactly as a
	// create takes them from there (ADR 0123 §1). They cannot come from the
	// archive: the rest of what the harness contributes -- RunCommand, Files,
	// Volumes, Env -- is read off this row when the container is built, so a
	// bundle from one harness and a command from another produce a container
	// that starts and a harness that does not. That is most obvious under
	// `--harness`, and is the same shear in miniature whenever the
	// destination's pin has moved. The platform is this server's for the same
	// reason: the archive's names what its own server pinned (ADR 26-10-16-423
	// §7). A sandbox exported from before bundles carries the runnable image it
	// ran, which this replaces.
	harnessPins, err := createHarnessPins(harnessConfig)
	if err != nil {
		return nil, err
	}
	sb.Image, sb.ImageDigest = "", ""
	sb.HarnessManifestDigest = harnessPins.ManifestDigest
	release, err := s.currentRelease(ctx)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadGateway, err.Error())
	}
	// An imported sandbox is pinned anew, as a created one is, whatever form
	// the archive's own pins were in.
	sb.Bundles, sb.Bundle, sb.BundleDigest, sb.PlatformBundle, sb.PlatformBundleDigest = nil, "", "", "", ""
	sb.SetPins(release.Platform, harnessPins.Bundle)
	agent := model.BundlePin{}
	if release.Platform.Digest != "" {
		agent = release.Agent
	}
	sb.SetAgentPin(agent)
	// The archive names its own caches, which the server does not take a
	// person's word for.
	ownImportedCaches(ctx, sb)
	if root := sb.Source.Root(); root != "" {
		sb.SourceRoot = &root
	}
	if key := model.SandboxOriginKey(sb.Origin, sb.Source); key != "" {
		sb.OriginKey = &key
	}
	// Delivery is carried through rather than re-decided: it is already written
	// into the bytes that were just restored, and the server's own rule would
	// contradict them (ADR 0123 §4).

	// Every refusal that is left happens here, before the upload: answering
	// one after a multi-gigabyte upload -- which in a transfer has already
	// stopped the source -- would make the user pay the whole transfer again
	// for it. Only the write is left below.
	bindings, warnings, err := s.importSecretBindings(ctx, projectID, sb, spec.Secrets)
	if err != nil {
		return nil, err
	}

	ref := sandbox.SandboxRef{ProjectID: projectID, SandboxID: sandboxID}
	landedPool, err := provider.ImportTree(ctx, ref, pool.ID, sb.Platform, tree)
	if err != nil {
		// The archive failing its own check surfaces here, through the pool
		// agent's request body, and is the uploader's to fix: a 500 naming a
		// pool would send them looking at the destination instead of the file.
		for _, damaged := range []error{tarsums.ErrIncomplete, tarsums.ErrMismatch} {
			if errors.Is(err, damaged) {
				return nil, apperrors.NewStatusError(http.StatusBadRequest,
					fmt.Sprintf("the archive is damaged or incomplete (%v); export it again", damaged))
			}
		}
		return nil, err
	}
	sb.PoolID = landedPool

	created, err := s.createSandboxIntent(ctx, sb, nil, bindings, resourcesecrets.SandboxBindings{}, nil)
	if errors.Is(err, store.ErrSandboxNameTaken) {
		// Taken since the check above, by a create or import that raced this one.
		return nil, importNameTaken(sb.Name)
	}
	if err != nil {
		return nil, err
	}
	bound := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		if binding.SSHIdentity {
			bound = append(bound, "SSH identity: "+binding.SecretName)
			continue
		}
		bound = append(bound, binding.EnvName+": "+binding.SecretName)
	}
	warnings = append(warnings, s.signedOutWarnings(ctx, created, harnessConfig)...)
	return &services.SandboxImportResult{Sandbox: created, Bound: bound, Warnings: warnings}, nil
}

// importNameTaken is the 409 an import under a name another sandbox in the
// project holds is refused with.
func importNameTaken(name string) error {
	return apperrors.NewStatusError(http.StatusConflict,
		fmt.Sprintf("a discobox named %q already exists in this project; import it under another name", name))
}

// importedAt is the moment the sources count as delivered. The export's own
// timestamp is used rather than now, so the record says when the workspace was
// captured rather than when it was moved.
func importedAt(manifest *sandboxexport.Manifest) *time.Time {
	at := manifest.ExportedAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC()
	return &at
}

// importHarnessConfig resolves the harness the imported sandbox runs.
//
// The archive names it by slug, the only handle that means the same thing on
// two servers. --harness names another, as a `--harness` selector does
// everywhere (store.GetHarnessConfigBySelector). A destination that has neither is told
// so by name rather than given a substitute: the harness is what the sandbox
// runs, and a different one is a different sandbox.
func (s *Service) importHarnessConfig(ctx context.Context, projectID string, harness sandboxexport.Harness, override string) (*model.HarnessConfig, error) {
	var config *model.HarnessConfig
	var err error
	wanted := strings.TrimSpace(override)
	switch slug := strings.TrimSpace(harness.Slug); {
	case wanted != "":
		config, err = s.store.GetHarnessConfigBySelector(ctx, projectID, wanted)
	case slug != "":
		config, err = s.store.GetHarnessConfigBySlug(ctx, projectID, slug)
		wanted = slug
		if harness.Name != "" {
			wanted = fmt.Sprintf("%s (%s)", slug, harness.Name)
		}
	default:
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "the archive names no harness; pass one")
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, apperrors.NewStatusError(http.StatusConflict,
			fmt.Sprintf("this project has no harness %s; register it here first, or name another with --harness", wanted))
	}
	if err != nil {
		return nil, err
	}
	return config, nil
}

// importSecretBindings binds each exported use on the new discobox — an
// environment variable, or an SSH identity — to this project's secret of the
// same name, for as long as that secret's limit allows, and reports the ones
// it could not. Each is shaped and checked as a person's create would be
// (resourcesecrets.ShapeChecked), and an SSH identity only of an SSH key.
// A binding the archive says was raw is recreated by sentinel (an SSH key's
// as an SSH identity), with a warning: handing a discobox the value itself is
// a person's choice on this server, never an archive's (ADR 26-10-27-840).
//
// An unbindable one is a warning rather than a refusal. The credential is a
// command away — `discobox secret create` — and throwing away a
// transferred workspace to save the user that command is the wrong trade.
func (s *Service) importSecretBindings(ctx context.Context, projectID string, sb *model.Sandbox, bindings []sandboxexport.SecretBinding) ([]*model.SecretBinding, []string, error) {
	// A person below project_admin gives a discobox no secret, an archive's
	// bindings included (ADR 26-12-14-049 §2).
	if personBelowAdmin(ctx) && len(bindings) > 0 {
		return nil, []string{"the archive's secret bindings are left out, since only a project_admin gives a discobox secrets; it starts without them"}, nil
	}
	if len(bindings) == 0 {
		return nil, nil, nil
	}
	secrets, err := s.store.ListSecrets(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	byName := make(map[string]*model.Secret, len(secrets))
	for i := range secrets {
		if secrets[i].Anonymous {
			continue
		}
		byName[secrets[i].Name] = &secrets[i]
	}
	var (
		out      []*model.SecretBinding
		warnings []string
		seen     = make(map[model.UseSlot]struct{}, len(bindings))
	)
	principal, _ := auth.PrincipalFromContext(ctx)
	now := time.Now().UTC()
	for _, exported := range bindings {
		env := strings.TrimSpace(exported.Env)
		// What the archive calls the use, in a warning: its variable, or the
		// SSH identity of its secret.
		said := env
		if exported.SSHIdentity {
			said = fmt.Sprintf("the SSH identity of %q", exported.Secret)
		} else {
			if !services.EnvVarNamePattern.MatchString(env) {
				if env != "" {
					warnings = append(warnings, fmt.Sprintf("%q is no environment variable name; the discobox starts without it", env))
				}
				continue
			}
			if err := services.RefuseRuntimeEnvVar(env); err != nil {
				warnings = append(warnings, err.Error()+"; the discobox starts without it")
				continue
			}
		}
		secret, ok := byName[strings.TrimSpace(exported.Secret)]
		if !ok {
			warnings = append(warnings, fmt.Sprintf(
				"%s was bound to a secret named %q, which this project does not have; the discobox starts without it",
				said, exported.Secret))
			continue
		}
		binding := &model.SecretBinding{
			ProjectID:  projectID,
			SecretID:   secret.ID,
			SecretName: secret.Name,
			TargetKind: model.SecretBindingTargetSandbox,
			TargetID:   sb.ID,
			Use:        true,
			CreatedBy:  principal.Actor(),
		}
		wasRaw := strings.TrimSpace(exported.Raw) != ""
		if err := resourcesecrets.ShapeChecked(binding, secret, env); err != nil {
			var refused apperrors.StatusError
			if !errors.As(err, &refused) {
				return nil, nil, err
			}
			warnings = append(warnings, fmt.Sprintf("%s cannot be bound to %q here (%s); the discobox starts without it", said, secret.Name, refused.Message))
			continue
		}
		if !wasRaw && binding.SSHIdentity != exported.SSHIdentity {
			warnings = append(warnings, fmt.Sprintf("%s was bound to %q, which is %s here; the discobox starts without it", said, secret.Name, secretKindSaid(binding.SSHIdentity)))
			continue
		}
		if _, dup := seen[binding.UseSlot()]; dup {
			continue
		}
		if wasRaw {
			// The archive's own words are only named when they are what a
			// raw delivery is: anything else is the writer's text, and a
			// command shown to be pasted is the last place for it.
			warning := fmt.Sprintf("%s was handed %q's value itself; here it is bound by sentinel", said, secret.Name)
			if delivery := strings.TrimSpace(exported.Raw); sandboxconfig.ValidRawDelivery(delivery) {
				again := fmt.Sprintf("discobox secret bind %s %s --raw %s", secret.Name, sb.ID, delivery)
				// An SSH-identity entry's variable was never checked
				// above: name it only when it is a variable name.
				if services.EnvVarNamePattern.MatchString(env) && services.RefuseRuntimeEnvVar(env) == nil {
					again += " --as " + env
				}
				warning += ", and a person may hand it over again with: " + again
			}
			warnings = append(warnings, warning)
		}
		seen[binding.UseSlot()] = struct{}{}
		if secret.MaxBindingTTL > 0 {
			expires := now.Add(time.Duration(secret.MaxBindingTTL) * time.Second)
			binding.ExpiresAt = &expires
		}
		out = append(out, binding)
	}
	return out, warnings, nil
}

// secretKindSaid is what a secret bound here is, for an import's warning
// that the archive bound it otherwise.
func secretKindSaid(sshIdentity bool) string {
	if sshIdentity {
		return "an SSH key, bound as an SSH identity"
	}
	return "no SSH key to bind as an SSH identity"
}

// importingUserID is who the imported discobox belongs to: the caller, or the
// server's default user when the request carries no principal.
func (s *Service) importingUserID(ctx context.Context) string {
	if userID, err := auth.ActingUserID(ctx); err == nil && strings.TrimSpace(userID) != "" {
		return userID
	}
	return s.defaultUserID
}
