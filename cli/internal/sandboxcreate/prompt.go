package sandboxcreate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/origin"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/randomname"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/pkg/sourceref"
)

// A prompt without a pool or a project default stops before creation. Keep
// a failed listing distinct from an empty one so the console can offer the
// right next step without parsing the command's error text.
var (
	ErrNoPools       = errors.New("this project has no pools")
	ErrNoDefaultPool = errors.New("this project has no default pool")
	ErrPoolsUnknown  = errors.New("this project has no default pool and its pools could not be listed")
)

// PromptOptions describes the client-side inputs used to create a sandbox for
// a prompt. Frontends should populate this type and let this package normalize
// and resolve the request consistently.
type PromptOptions struct {
	FollowSkills       string
	FollowSkillsSource string
	// PoolID is the pool the discobox is placed on. Empty leaves it to the
	// server, which places it on the project's default pool.
	PoolID string
	// Platform is what that pool hosts, which the discobox runs on. Every path
	// this package places in it — where a source lands, the user's home — is
	// judged by it (ADR 0145 §6), so a frontend reads it from the pool before
	// building a request.
	Platform platform.Platform
	// Source is the primary source, `LOCATION[@REF][//PATH]` (ADR
	// 26-10-15-664): //PATH is the directory inside it the harness starts in.
	Source string
	// NoSource creates the sandbox with nothing materialized in it. Source is
	// then only where the request came from — the origin the sandbox is filed
	// under and the Git identity it commits as — and nothing is cut from it.
	NoSource bool
	// Include names extra sources brought into the sandbox alongside Source,
	// each a directory, or a repository URL, in the same form Source takes. They
	// become the sandbox's source code references.
	Include []string
	// SkipDeclaredSources leaves the sources the primary source's repository
	// declares in .discobox/settings.json out of the sandbox. The zero value
	// brings them in, which is what declaring them asks for; a caller sets this
	// when it wants only what it named itself.
	SkipDeclaredSources bool
	// ReportDeclaredSource is told what each declared source resolved to, for a
	// frontend to show. Leave it nil when there is nowhere to show it.
	ReportDeclaredSource ReportDeclaredSourceFunc
	// Warn is told what the caller should change about what the request was
	// built from — a repository whose settings are read from the files
	// .discobox/settings.json replaces. Leave it nil when there is nowhere to
	// show it.
	Warn func(string)
	// AnsweredWarning is a warning the person answered before the create, which
	// is dropped from the server's answer: they chose to go on.
	AnsweredWarning string
	// ReportInlineSecret is told, once the create has succeeded, for each
	// value it stored as a secret of its own, where it is sent ("DB_PASS: stored, sent to
	// corp.example"), so an @ read as a host is seen rather than discovered.
	// Leave it nil when there is nowhere to show it.
	ReportInlineSecret func(string)
	Prompt             []string
	Env                []string
	Secret             []string
	// Name, Description and Tags are the discobox's first meta name,
	// description and tags, recorded with it at create and seeded into its
	// meta file (--name, --description and --tag). Name is the name a listing
	// shows, not the handle, which is always generated (ADR 26-11-16-207 §1).
	// Tags are as sandboxmeta.ParseTags reads them.
	Name        string
	Description string
	Tags        map[string]string
	// SkillDirs and UserSkills are --skills and --user-skills: directories of
	// skills read into the request, and whether ~/.claude/skills and
	// ~/.agents/skills are read first (ReadSkills).
	SkillDirs  []string
	UserSkills bool
	// ProjectSkills are the project's skills sources, added ahead of the
	// skills sources of SkillDirs so a person's own win on a skill's name (ADR
	// 26-10-14-894 §2). The frontend reads them from the server.
	ProjectSkills []SkillsRepository
	// Bindings are the secrets bound to the new discobox at create (ADR
	// 26-10-27-880 §5), as ParseBindings reads them from --bind and
	// --delegate. The server reads each secret by name or ID.
	Bindings []apimodel.SandboxBindingInput
	// DiscoboxAPI lets the new discobox call the discobox API through its
	// pool (ADR 26-10-27-880 §9).
	DiscoboxAPI bool
	// Protected creates the discobox protected from archive and purge until
	// a person clears it (ADR 26-12-21-993 §2).
	Protected bool
	// CPUVCPUs and MemoryBytes are --cpu-vcpus and --memory: the discobox's
	// size, each overriding its pool's; zero leaves it to the pool (ADR
	// 26-11-23-445 §1).
	CPUVCPUs    float64
	MemoryBytes int64
	// Egress is the new discobox's own egress level, set by the create
	// itself so it holds from the box's first request (--egress-allow,
	// --egress-deny-by-default and --egress-passthrough). Nil sets none.
	Egress  *apimodel.EgressPolicy
	Harness string
	// IncludeDirty decides what happens to uncommitted work on top of a
	// local source's checked-out commit. Asking is the frontend's, before it
	// gets here: `discobox run` settles it from --include-dirty, and the
	// console from its dialog. The zero value is "auto", which includes the
	// work — what a source the console's one question did not cover, an -i
	// dirty while the primary is clean, has always meant.
	IncludeDirty IncludeDirty
	// ConfirmCopyDirectory answers the same "auto" question for a source
	// directory that is in no Git repository, where what is being decided is
	// whether the whole directory is copied in. Leave it nil when the frontend
	// cannot ask.
	ConfirmCopyDirectory ConfirmCopyDirectoryFunc
	// CopyDirectory answers that question ahead of time: true copies the
	// directory in, false leaves the discobox with no source. Nil asks through
	// ConfirmCopyDirectory, and with nobody to ask the directory is copied. It
	// is an answer of its own rather than IncludeDirty's, because a directory
	// in no repository has no commit to start from instead: the only real
	// choices are its content or nothing.
	CopyDirectory *bool
	// RunGit runs a git command that may ask on the terminal, with the
	// terminal handed to it: the window's ExecProcess, or the inline status
	// line paused. It is what a remote source's ref lookup made in its turn
	// runs through when no helper answers without asking (remoteRefs). Leave
	// it nil when the frontend cannot hand the terminal over, or the operation
	// asks nothing: git's own prompt is then off.
	RunGit func(context.Context, *exec.Cmd) error
}

// ParsePromptOptions adds positional prompt arguments and normalizes the source.
func ParsePromptOptions(opts PromptOptions, args []string) (PromptOptions, error) {
	opts.Prompt = append([]string(nil), args...)
	return normalizePromptOptions(opts)
}

func normalizePromptOptions(opts PromptOptions) (PromptOptions, error) {
	if opts.NoSource {
		// A ref names a commit to check out, and there is nothing to check it
		// out of. Saying both is a contradiction rather than a preference, so
		// it is refused instead of one half being dropped silently.
		if source, err := sourceref.Parse(opts.Source); err == nil && source.Ref != "" {
			return PromptOptions{}, errors.New("--no-source takes no ref: there is no source to check one out of")
		}
	} else if strings.TrimSpace(opts.Source) == "" {
		return PromptOptions{}, errors.New("source directory or Git repository is required")
	}
	if opts.IncludeDirty == "" {
		opts.IncludeDirty = IncludeDirtyAuto
	}
	switch opts.IncludeDirty {
	case IncludeDirtyAuto, IncludeDirtyAlways, IncludeDirtyNever:
	default:
		return PromptOptions{}, fmt.Errorf("include dirty: invalid value %q: want true, false, or auto", opts.IncludeDirty)
	}
	// Checked as `discobox tag` and `discobox rename` check a change, the name
	// normalized as a rename's is, so a bad name, tag or description is
	// refused before anything is resolved or created. The server checks them
	// again.
	opts.Name = sandboxmeta.NormalizeName(opts.Name)
	if err := (sandboxmeta.Meta{Name: opts.Name, Description: opts.Description, Tags: opts.Tags}).Validate(); err != nil {
		return PromptOptions{}, err
	}
	return opts, nil
}

// BuildPromptSandboxBody resolves all client-side prompt inputs into the
// control-plane create request, including Git snapshots, local user identity,
// and the local Git authorship the sandbox should commit under.
//
// It also returns the local sources the request was resolved from, which the
// caller closes once they have been delivered — see LocalSources. They are nil
// with an error: nothing survives a build that failed.
func BuildPromptSandboxBody(ctx context.Context, opts PromptOptions) (*apimodel.CreateSandboxBody, *LocalSources, error) {
	opts, err := normalizePromptOptions(opts)
	if err != nil {
		return nil, nil, err
	}
	name, err := randomname.Generate()
	if err != nil {
		return nil, nil, fmt.Errorf("generate discobox name: %w", err)
	}
	body := &apimodel.CreateSandboxBody{Config: apiclientgen.NewOptSandboxCreateConfig(apimodel.SandboxCreateConfig{Name: apiclientgen.NewOptString(name)})}
	if len(opts.Prompt) > 0 {
		body.Config.Value.SetPrompt(append([]string(nil), opts.Prompt...))
	}
	if strings.TrimSpace(opts.Harness) != "" {
		body.SetHarnessName(optionalString(opts.Harness))
	}
	// The meta name goes only when given: a server from before it refuses
	// the field.
	if opts.Name != "" {
		body.Config.Value.SetMetaName(apiclientgen.NewOptString(opts.Name))
	}
	if opts.Description != "" {
		body.Config.Value.SetDescription(apiclientgen.NewOptString(opts.Description))
	}
	if len(opts.Tags) > 0 {
		body.Config.Value.SetTags(apiclientgen.NewOptSandboxCreateConfigTags(apiclientgen.SandboxCreateConfigTags(maps.Clone(opts.Tags))))
	}
	env, secrets, err := EnvAndSecretsFromOptions(opts.Env, opts.Secret)
	if err != nil {
		return nil, nil, err
	}
	if len(env) > 0 {
		body.Config.Value.SetEnv(apiclientgen.NewOptSandboxCreateConfigEnv(apiclientgen.SandboxCreateConfigEnv(env)))
	}
	if len(secrets) > 0 {
		body.Config.Value.SetSecrets(secrets)
	}
	body.Bindings = opts.Bindings
	if opts.DiscoboxAPI {
		body.SetDiscoboxApi(apiclientgen.NewOptBool(true))
	}
	if opts.Protected {
		body.SetProtected(apiclientgen.NewOptBool(true))
	}
	SetCreateSandboxSize(&body.Config.Value, opts.CPUVCPUs, opts.MemoryBytes)
	if opts.Egress != nil {
		body.Config.Value.SetEgress(apiclientgen.NewOptEgressPolicy(*opts.Egress))
	}
	skillsArgs, err := SplitSkills(opts.SkillDirs)
	if err != nil {
		return nil, nil, err
	}
	skills, err := ReadSkills(skillsArgs.Directories, opts.UserSkills, opts.Warn)
	if err != nil {
		return nil, nil, err
	}
	SetCreateSandboxSkills(&body.Config.Value, skills)
	if opts.FollowSkills != "" {
		followed, commit, err := ReadManagedSkills(ctx, opts.FollowSkills, nil)
		if err != nil {
			return nil, nil, err
		}
		publish := apiclientgen.SandboxFollowedSkills{
			Origin: apiclientgen.SandboxSkillOrigin{SourceId: opts.FollowSkillsSource},
		}
		if commit != "" {
			publish.Origin.Commit.SetTo(commit)
		}
		var converted apiclientgen.SandboxCreateConfig
		SetCreateSandboxSkills(&converted, followed)
		if uploaded, ok := converted.Skills.Get(); ok {
			publish.Skills.SetTo(apiclientgen.SandboxFollowedSkillsSkills(uploaded))
		}
		body.Config.Value.FollowedSkills.SetTo(publish)
	}
	if poolID := strings.TrimSpace(opts.PoolID); poolID != "" {
		body.SetPoolId(apiclientgen.NewOptString(poolID))
	}
	// This machine's account, normalized against the ids the sandbox's guest
	// gives accounts: Linux's, or macOS's, which a macOS client's own account
	// is already in (ADR 26-11-12-060). Where the guest's account has no ids,
	// none is sent and the sandbox runs as the account its template
	// provisions (ADR 0145 §5).
	userIdentity, userNamed, err := resolveRunUserIdentity(opts.Platform.OS)
	if err != nil {
		return nil, nil, err
	}
	sourceArg := opts.Source
	skillsRepos := append(slices.Clone(opts.ProjectSkills), skillsArgs.Repositories...)
	// Every remote this create names outright is looked up at once, while
	// the primary source is being resolved; the ones its settings declare
	// join them as soon as they are read, before any --include is resolved
	// (setSourceCodeReferences). The lookups end with the request built.
	lookupCtx, endLookups := context.WithCancel(ctx)
	defer endLookups()
	remote := newRemoteRefs(lookupCtx, opts.RunGit)
	if !opts.NoSource {
		remote.prefetch(sourceArg)
	}
	for _, arg := range opts.Include {
		remote.prefetch(arg)
	}
	for _, repo := range skillsRepos {
		remote.prefetch(repo.Source.String())
	}
	sourceOptions := runSourceOptions{
		Platform:      opts.Platform,
		IncludeDirty:  opts.IncludeDirty,
		ConfirmCopy:   opts.ConfirmCopyDirectory,
		CopyDirectory: opts.CopyDirectory,
		Warn:          opts.Warn,
		Remote:        remote,
	}
	local := &LocalSources{}
	// A sandbox with no source has no primary source to resolve, and the zero
	// value stands for it throughout: nothing local to deliver, nothing to
	// place references beside, and no repository to read declared sources out
	// of. What Source still says is where the request came from, which is the
	// origin and the Git authorship below.
	var source resolvedRunSource
	if !opts.NoSource {
		if source, err = resolveRunSource(ctx, sourceArg, sourceOptions); err != nil {
			return nil, nil, err
		}
	}
	// Resolution answers "no source" too: declining to copy a directory that is
	// in no repository leaves nothing to check out, and asking for that by
	// answering the question is the same request as asking for it by flag
	// (ADR 0077 §1).
	if source.resolved() {
		local.add("", source)
	}
	if err := setSourceCodeReferences(ctx, body, local, opts, &source, sourceOptions, skillsRepos); err != nil {
		local.Close()
		return nil, nil, err
	}
	// Filed after the references, which may move a primary source placed by
	// name off a directory one of them claims (yieldPrimaryDirectory).
	if source.resolved() {
		apiSource, err := source.apiGitSource()
		if err != nil {
			local.Close()
			return nil, nil, err
		}
		body.Config.Value.SetSource(apiclientgen.NewOptGitSource(*apiSource))
	}
	resolvedOrigin, err := origin.Resolve()
	if err != nil {
		local.Close()
		return nil, nil, err
	}
	body.SetOrigin(apiclientgen.NewOptOrigin(resolvedOrigin))
	// Root asks for nobody: the image's own user (ADR 0025 §5).
	if userNamed {
		userIdentity.setCreateSandboxUser(body)
	}
	setCreateSandboxGit(body, resolveGitIdentity(ctx, sourceArg))
	return body, local, nil
}

// setSourceCodeReferences resolves the extra sources and files them on the
// create request, recording each one's local repository so delivery can push
// out of it.
//
// Two things put a source here: `--include`, which the caller named, and the
// primary source's own .discobox/settings.json, which the repository declared.
// The caller's win — an explicitly named source is not overridden by a
// declaration of the same thing — and are resolved first for that reason.
//
// Every reference is resolved the same way the primary source was, uncommitted
// work and all: each is a separate working tree, so each gets its own answer to
// the dirty-workspace question rather than inheriting the primary source's.
//
// The reference key is the sandbox directory the source lands in, so two
// sources that would land on top of each other are refused rather than silently
// collapsed into one — including a reference that resolves to the primary
// source's own directory, unless the primary is a remote one placed there only
// by its name, when the primary moves to the default directory instead
// (heldAgainst, yieldPrimaryDirectory) — except for a declared source naming
// the primary's own repository, which is the primary itself and is skipped.
//
// The skills repositories of --skills come last, each a reference marked for
// its skills (setSkillsSources).
//
// The same settings say which of the box's features the repository turns off,
// which the request carries too: the client is their reader, as it is the
// sources' (ADR 26-10-16-423 §11).
func setSourceCodeReferences(ctx context.Context, body *apimodel.CreateSandboxBody, local *LocalSources, opts PromptOptions, primary *resolvedRunSource, sourceOptions runSourceOptions, skillsRepos []SkillsRepository) error {
	settings, err := declaredPromptSettings(ctx, opts, *primary)
	if err != nil {
		return err
	}
	if len(settings.Features) > 0 {
		features := make(apiclientgen.SandboxCreateConfigFeatures, len(settings.Features))
		for name, feature := range settings.Features {
			features[name] = apiclientgen.SandboxFeature{Enabled: feature.Enabled}
		}
		body.Config.Value.SetFeatures(apiclientgen.NewOptSandboxCreateConfigFeatures(features))
	}
	declared := settings.Sources
	if len(opts.Include) == 0 && len(declared) == 0 && len(skillsRepos) == 0 {
		return nil
	}
	// Where each declared source comes from is settled as soon as the
	// settings are read, before the --include sources are walked, so the
	// remote ones are being looked up while every reference ahead of them is
	// resolved in order.
	primaryRoot := primary.LocalDirectory
	names := declaredSourceNames(declared)
	args := make([]string, len(names))
	reports := make([]DeclaredSource, len(names))
	for i, name := range names {
		args[i], reports[i] = resolveDeclaredSourceArg(ctx, primaryRoot, name, declared[name])
		sourceOptions.Remote.prefetch(args[i])
	}
	references := make(apiclientgen.SandboxCreateConfigSourceCodeReferences, len(opts.Include)+len(declared))
	// The server names the primary source "primary", so no reference may take
	// that name either.
	used := map[string]struct{}{"primary": {}}
	add := func(reference resolvedReference) {
		local.add(reference.Key, reference.Resolved)
		references[reference.Key] = *reference.APISource
	}
	for _, arg := range opts.Include {
		if strings.TrimSpace(arg) == "" {
			return errors.New("--include needs a source directory or Git repository")
		}
		reference, err := resolveNamedReference(ctx, arg, referencePlacement{}, sourceOptions, used)
		if err != nil {
			return err
		}
		// The copy of a directory in no repository was declined, so this source
		// is left out rather than brought in empty (ADR 0077 §4).
		if !reference.Resolved.resolved() {
			continue
		}
		if taken(references, primary.heldAgainst(opts.Platform, false), reference.Key) {
			reference.Resolved.close()
			return fmt.Errorf("--include %s resolves to %s, which is already included", arg, reference.Key)
		}
		add(reference)
	}
	// A declared source is looked for on this machine and placed in the
	// sandbox, which are two different paths: the checkout beside the primary
	// source is found on the host filesystem, and where a clone lands is named
	// in the sandbox's. They read the same on a POSIX host, where the primary
	// source keeps its own path, and differ on Windows, where it is mirrored
	// under /mnt, and whenever the sandbox is not Linux, where it is placed by
	// name.
	sandboxRoot := ""
	if primary.Destination.Directory != "" {
		sandboxRoot = sandboxpath.For(opts.Platform).Dir(primary.Destination.Directory)
	}
	for i, name := range names {
		arg, report := args[i], reports[i]
		placement := referencePlacement{Name: name, Root: sandboxRoot}
		reference, err := resolveNamedReference(ctx, arg, placement, sourceOptions, used)
		if err != nil {
			return fmt.Errorf("declared source %q (%s): %w", name, declared[name], err)
		}
		if !reference.Resolved.resolved() {
			continue
		}
		if taken(references, primary.heldAgainst(opts.Platform, sameGitRemote(primary.URL, reference.Resolved.URL)), reference.Key) {
			// Already brought in by --include, or the sandbox's own source. The
			// declaration asked for it to be there, and it is.
			reference.Resolved.close()
			delete(used, reference.Resolved.Slug)
			continue
		}
		add(reference)
		if opts.ReportDeclaredSource != nil {
			opts.ReportDeclaredSource(report)
		}
	}
	if len(references) > 0 {
		body.Config.Value.SetSourceCodeReferences(apiclientgen.NewOptSandboxCreateConfigSourceCodeReferences(references))
	}
	// A skills source is placed under its own directory, never by name beside
	// the primary, so what the primary holds against it is what it holds
	// against any other repository.
	held := primary.heldAgainst(opts.Platform, false)
	if err := setSkillsSources(ctx, &body.Config.Value, references, local, skillsRepos, sourceOptions, used, func(key string) bool {
		return taken(references, held, key)
	}); err != nil {
		return err
	}
	return yieldPrimaryDirectory(primary, references, opts.Platform)
}

// resolveNamedReference resolves one extra source and builds its API shape, so
// a caller that decides not to keep it can close it without having half-filed
// it on the request.
func resolveNamedReference(ctx context.Context, arg string, placement referencePlacement, opts runSourceOptions, used map[string]struct{}) (resolvedReference, error) {
	reference, err := resolveRunSourceReference(ctx, arg, placement, opts, used)
	if err != nil {
		return resolvedReference{}, err
	}
	if !reference.Resolved.resolved() {
		// Left out rather than resolved: there is no source to build a shape of.
		return resolvedReference{}, nil
	}
	apiSource, err := reference.Resolved.apiGitSource()
	if err != nil {
		reference.Resolved.close()
		return resolvedReference{}, err
	}
	reference.APISource = apiSource
	return reference, nil
}

// taken reports whether something already occupies the sandbox directory a
// reference wants: another reference, or held, the primary source's.
func taken(references apiclientgen.SandboxCreateConfigSourceCodeReferences, held, key string) bool {
	if _, ok := references[key]; ok {
		return true
	}
	return held != "" && key == held
}

// declaredSettings is what the client reads of the primary source's
// repository settings.
type declaredSettings struct {
	// Sources are the sources it declares, checked, or nothing when the
	// caller opted out of them.
	Sources map[string]string
	// Features are its features, which a box provisions unless they are
	// turned off.
	Features map[string]sandboxconfig.Feature
}

// declaredPromptSettings is what the primary source's repository settings
// declare: its sources, unless the caller opted out of them, and its features.
//
// For a source on this machine the file is read out of its directory here,
// not the one it takes in the sandbox: the sandbox does not exist yet, and off
// a POSIX host the two are not even the same path. For a remote primary source
// it is read from the remote, at the commit the source is pinned to, which
// takes one small fetch and no clone (ADR 26-10-10-545 §4).
//
// A repository read through the files settings.json replaces, or whose
// settings.json sets keys this client does not know, is warned about (Warn): they are still read, since they live in repositories nobody here can
// migrate, but the person creating the box is the one who can.
func declaredPromptSettings(ctx context.Context, opts PromptOptions, primary resolvedRunSource) (declaredSettings, error) {
	var settings sandboxconfig.RepositorySettings
	var where string
	var err error
	switch {
	case primary.LocalDirectory != "":
		where = primary.LocalDirectory
		settings, err = readLocalSettings(where)
	case primary.URL != "" && primary.Checkout.Commit != "":
		where = primary.URL + "@" + primary.Checkout.Commit[:min(len(primary.Checkout.Commit), 12)]
		settings, err = readRemoteSettings(ctx, primary.URL, primary.Checkout.Commit, primary.Checkout.RefName)
	default:
		return declaredSettings{}, nil
	}
	if err != nil {
		return declaredSettings{}, err
	}
	parsed, err := settings.Settings()
	if err != nil {
		return declaredSettings{}, fmt.Errorf("%s: %w", where, err)
	}
	declared := declaredSettings{Features: parsed.Features}
	if opts.SkipDeclaredSources {
		return declared, nil
	}
	if opts.Warn != nil {
		if warning := settings.LegacyWarning(); warning != "" {
			opts.Warn(where + ": " + warning)
		}
		// Read past rather than refused, so a key a newer Discobox added does
		// not stop this one; said, so a misspelled one is seen.
		if unknown := settings.UnknownKeys(); len(unknown) > 0 {
			opts.Warn(fmt.Sprintf("%s: %s sets %s, which this discobox does not read; misspelled, or for a newer discobox",
				where, sandboxconfig.SettingsFile, quoteKeys(unknown)))
		}
	}
	declared.Sources, err = declaredSources(settings, where)
	return declared, err
}

type promptSandboxCreator interface {
	CreateSandbox(context.Context, *apimodel.CreateSandboxBody, apiclientgen.CreateSandboxParams) (apiclientgen.CreateSandboxRes, error)
	secretReader
	GetProject(context.Context, apiclientgen.GetProjectParams) (apiclientgen.GetProjectRes, error)
}

// nameConflictAttempts bounds the retries below. Sandbox names are unique
// within a project and this one was generated rather than chosen, so a
// collision is ours to resolve silently — but only a handful of times, since a
// persistent 409 means something other than bad luck.
const nameConflictAttempts = 5

// CreatePromptSandbox builds, submits, and decodes a prompt sandbox request,
// picking another name if the generated one is already taken, and returns the
// local sources it was resolved from for the caller to deliver and then close.
// An accepted create returns its sandbox and local sources even if binding the
// recovery state failed; callers must report its retry command and close sources.
//
// Only this path retries: the name here is generated (BuildPromptSandboxBody),
// so replacing it costs the caller nothing. A name the user typed is theirs,
// and `admin box create --name` reports the conflict instead.
func CreatePromptSandbox(ctx context.Context, client promptSandboxCreator, projectID, endpoint string, opts PromptOptions, report Report) (*apimodel.Sandbox, *LocalSources, error) {
	report.step(StepPreparingSource)
	body, local, err := BuildPromptSandboxBody(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	if err := NameBindingVariables(ctx, client, projectID, body.Bindings); err != nil {
		local.Close()
		return nil, nil, err
	}
	// The selector "default" may change after create. Resolve it before any
	// retained snapshot is published, including for ambiguous create outcomes.
	if projectID == "default" {
		for _, entry := range local.sources {
			source := body.Config.Value.Source.Value
			if entry.key != "" {
				source = body.Config.Value.SourceCodeReferences.Value[entry.key]
			}
			if !source.NoLocalRepository.Or(false) {
				continue
			}
			res, readErr := client.GetProject(ctx, apiclientgen.GetProjectParams{ProjectId: projectID})
			if readErr != nil {
				local.Close()
				return nil, nil, readErr
			}
			project, ok := res.(*apimodel.Project)
			if !ok || project.ID == "" {
				local.Close()
				return nil, nil, fmt.Errorf("resolve project for source recovery: %v", res)
			}
			projectID = project.ID
			break
		}
	}
	if err := local.stagePending(ctx, endpoint, projectID, body); err != nil {
		local.Close()
		return nil, nil, fmt.Errorf("retain source snapshot%s: %w", local.RetainedSources(), err)
	}
	report.step(StepCreating)
	attemptedNames := make(map[string]struct{}, nameConflictAttempts)
	for attempt := 1; ; attempt++ {
		attemptedNames[body.Config.Value.Name.Value] = struct{}{}
		res, err := client.CreateSandbox(ctx, body, apiclientgen.CreateSandboxParams{ProjectId: projectID})
		if err != nil {
			local.Close()
			return nil, nil, fmt.Errorf("create discobox%s: %w", local.RetainedSources(), err)
		}
		if sandbox, ok := res.(*apimodel.Sandbox); ok {
			if err := local.bindPending(ctx, sandbox); err != nil {
				local.Close()
				return sandbox, local, fmt.Errorf("bind source recovery: %w", err)
			}
			// Said only now: a create that failed stored nothing.
			if opts.ReportInlineSecret != nil {
				for _, secret := range body.Config.Value.Secrets {
					opts.ReportInlineSecret(InlineSecretLine(secret))
				}
			}
			if opts.AnsweredWarning != "" {
				sandbox.Warnings = slices.DeleteFunc(sandbox.Warnings, func(w string) bool { return w == opts.AnsweredWarning })
			}
			if opts.Warn != nil {
				for _, warning := range sandbox.Warnings {
					opts.Warn(warning)
				}
			}
			return sandbox, local, nil
		}
		if attempt >= nameConflictAttempts || !isNameConflict(res) {
			local.Close()
			return nil, nil, fmt.Errorf("create discobox%s: %w", local.RetainedSources(), ResponseError(res))
		}
		name, err := randomname.Generate()
		if err != nil {
			local.Close()
			return nil, nil, fmt.Errorf("generate discobox name: %w", err)
		}
		// A fresh random draw can repeat any earlier rejected name. Suffix
		// repeated draws locally rather than spending another server attempt
		// on a name we already know is taken.
		candidate := name
		for suffix := 2; ; suffix++ {
			if _, tried := attemptedNames[candidate]; !tried {
				break
			}
			candidate = fmt.Sprintf("%s_%d", name, suffix)
		}
		body.Config.Value.Name = apiclientgen.NewOptString(candidate)
	}
}

// isNameConflict reports whether res is the conflict a duplicate sandbox name
// produces. Create has no other 409, so the status alone identifies it.
func isNameConflict(res any) bool {
	problem, ok := res.(*apiclientgen.ErrorModelStatusCode)
	return ok && problem.StatusCode == http.StatusConflict
}

func optionalString(value string) apiclientgen.OptString {
	if strings.TrimSpace(value) == "" {
		return apiclientgen.OptString{}
	}
	return apiclientgen.NewOptString(value)
}

// SetCreateSandboxSize puts a discobox's size in its create, each field only
// when given: a server from before sizes refuses the fields, and one left
// out takes the pool's.
func SetCreateSandboxSize(config *apimodel.SandboxCreateConfig, cpuVCPUs float64, memoryBytes int64) {
	if cpuVCPUs != 0 {
		config.SetCpuVcpus(apiclientgen.NewOptFloat64(cpuVCPUs))
	}
	if memoryBytes != 0 {
		config.SetMemoryBytes(apiclientgen.NewOptInt64(memoryBytes))
	}
}
