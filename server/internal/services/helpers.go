package services

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/imagecache"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func Convert[To any](from any) (To, error) {
	var to To
	data, err := json.Marshal(from)
	if err != nil {
		return to, err
	}
	if err := json.Unmarshal(data, &to); err != nil {
		return to, err
	}
	return to, nil
}

func OptStringPtr(value OptString) *string {
	if v, ok := value.Get(); ok {
		return &v
	}
	return nil
}

func OptIntPtr(value OptInt64) *int {
	if v, ok := value.Get(); ok {
		i := int(v)
		return &i
	}
	return nil
}

// EnvVarNamePattern is what an environment variable a credential or a
// harness setting is delivered in may be called, wherever one is named.
var EnvVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CheckName refuses a name holding a character a terminal would act on or
// hide: what one caller names a thing, another's terminal prints.
func CheckName(what, name string) error {
	if strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return apperrors.NewStatusError(http.StatusBadRequest, what+" name holds a control or invisible character")
	}
	return nil
}

// PrintableName is name with each character CheckName refuses written as its
// Go escape, so CheckName accepts it.
func PrintableName(name string) string {
	var b strings.Builder
	for _, r := range name {
		b.WriteString(printableRune(r))
	}
	return b.String()
}

// maxCopiedName is the API's limit on a provider's or a pool's name, in
// characters.
const maxCopiedName = 200

// CopiedName names a copy of a provider or a pool stored before CheckName
// guarded its name: the PrintableName of name, cut to the API's limit at a
// whole escape. An escape is longer than the character it stands for, and the
// services a copy goes through do not hold a name to the limit. One name over
// it fails a client's read of the whole listing.
func CopiedName(name string) string {
	var b strings.Builder
	length := 0
	for _, r := range name {
		shown := printableRune(r)
		length += utf8.RuneCountInString(shown)
		if length > maxCopiedName {
			break
		}
		b.WriteString(shown)
	}
	return b.String()
}

// printableRune is r, or its Go escape when CheckName refuses it.
func printableRune(r rune) string {
	if unicode.IsPrint(r) {
		return string(r)
	}
	quoted := strconv.QuoteRune(r)
	return quoted[1 : len(quoted)-1]
}

// RefuseRuntimeEnvVar is why no credential is delivered in name, when it is a
// variable the discobox runs on (sandboxconfig.RuntimeEnvVar), or nil. Every
// write that names a credential's variable holds it beside EnvVarNamePattern
// (#1545).
func RefuseRuntimeEnvVar(name string) error {
	if !sandboxconfig.RuntimeEnvVar(name) {
		return nil
	}
	return fmt.Errorf("%s is a variable the discobox runs on (as PATH, HOME, SHELL, USER, LANG, LD_* and the proxy variables are), and a credential in it would break every program the discobox starts; name another variable", name)
}

// SandboxUserFields is the sandbox user as the model stores it. Every field is
// optional and stays nil when the request omitted it: the control plane cannot
// resolve a sandbox's names or ids, so it records intent verbatim and the
// sandbox resolves it (ADR 0025 §4).
type SandboxUserFields struct {
	Name             *string
	UID              *int
	GID              *int
	GroupName        *string
	HomeDirectory    *string
	AdditionalGroups []string
}

func SandboxUserToModel(value OptSandboxUser) SandboxUserFields {
	user, ok := value.Get()
	if !ok {
		return SandboxUserFields{}
	}
	return SandboxUserFields{
		Name:             OptStringPtr(user.Name),
		UID:              OptIntPtr(user.UID),
		GID:              OptIntPtr(user.Gid),
		GroupName:        OptStringPtr(user.GroupName),
		HomeDirectory:    OptStringPtr(user.HomeDirectory),
		AdditionalGroups: append([]string(nil), user.AdditionalGroups...),
	}
}

// SandboxUserFieldsFrom is account as the fields a sandbox records.
func SandboxUserFieldsFrom(account sandboxuser.User) SandboxUserFields {
	fields := SandboxUserFields{AdditionalGroups: append([]string(nil), account.AdditionalGroups...)}
	if account.Name != "" {
		fields.Name = &account.Name
	}
	if account.GroupName != "" {
		fields.GroupName = &account.GroupName
	}
	if account.HomeDirectory != "" {
		fields.HomeDirectory = &account.HomeDirectory
	}
	if account.UID != nil {
		uid := int(*account.UID)
		fields.UID = &uid
	}
	if account.GID != nil {
		gid := int(*account.GID)
		fields.GID = &gid
	}
	return fields
}

// User is the fields as the sandboxuser.User whose rules judge them: whether
// they name anything (sandboxuser.Named), and which accounts a guest takes.
func (f SandboxUserFields) User() *sandboxuser.User {
	user := &sandboxuser.User{AdditionalGroups: f.AdditionalGroups}
	if f.Name != nil {
		user.Name = *f.Name
	}
	if f.GroupName != nil {
		user.GroupName = *f.GroupName
	}
	if f.HomeDirectory != nil {
		user.HomeDirectory = *f.HomeDirectory
	}
	if f.UID != nil {
		user.UID = sandboxuser.ID(int64(*f.UID))
	}
	if f.GID != nil {
		user.GID = sandboxuser.ID(int64(*f.GID))
	}
	return user
}

// ValidateAccount refuses a user no sandbox on goos may be created with: where
// the guest gives accounts ids, an account named without its uid, or an id
// that guest does not give one (ADR 0141, ADR 26-11-12-060); elsewhere
// anything but the sandbox's one account, by name (ADR 0145 §5). The rule is
// sandboxuser's; this is only the conversion to it.
func (f SandboxUserFields) ValidateAccount(goos string) error {
	if err := f.User().ValidateAccount(goos); err != nil {
		return apperrors.NewStatusError(http.StatusBadRequest, "sandbox user: "+err.Error())
	}
	return nil
}

func SandboxUserFromModel(sandbox *model.Sandbox) *serverapi.SandboxUser {
	if sandbox == nil || sandbox.UserName == nil && sandbox.UserUID == nil && sandbox.UserGID == nil &&
		sandbox.UserGroupName == nil && sandbox.HomeDirectory == nil && len(sandbox.UserAdditionalGroups) == 0 {
		return nil
	}
	user := &serverapi.SandboxUser{}
	if sandbox.UserName != nil {
		user.SetName(serverapi.NewOptString(*sandbox.UserName))
	}
	if sandbox.UserUID != nil {
		user.SetUID(serverapi.NewOptInt64(int64(*sandbox.UserUID)))
	}
	if sandbox.UserGID != nil {
		user.SetGid(serverapi.NewOptInt64(int64(*sandbox.UserGID)))
	}
	if sandbox.UserGroupName != nil {
		user.SetGroupName(serverapi.NewOptString(*sandbox.UserGroupName))
	}
	if len(sandbox.UserAdditionalGroups) > 0 {
		user.SetAdditionalGroups(append([]string(nil), sandbox.UserAdditionalGroups...))
	}
	if sandbox.HomeDirectory != nil {
		user.SetHomeDirectory(serverapi.NewOptString(*sandbox.HomeDirectory))
	}
	return user
}

// SandboxGitFields is the sandbox's git authorship as the model stores it. Like
// the run user it is recorded verbatim — the control plane has no way to check
// that a name or address is the one its owner meant — but unlike the run user
// nothing about it is ever resolved inside the sandbox: boot writes what it was
// given (ADR 0042).
type SandboxGitFields struct {
	UserName  *string
	UserEmail *string
}

func SandboxGitToModel(value OptSandboxGitIdentity) SandboxGitFields {
	git, ok := value.Get()
	if !ok {
		return SandboxGitFields{}
	}
	return SandboxGitFields{
		UserName:  OptStringPtr(git.UserName),
		UserEmail: OptStringPtr(git.UserEmail),
	}
}

// SandboxFeaturesToModel is the request's features, or the refusal a name
// that is not a feature's earns.
func SandboxFeaturesToModel(in serverapi.SandboxCreateConfigFeatures) (map[string]sandboxconfig.Feature, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]sandboxconfig.Feature, len(in))
	for name, feature := range in {
		if !provisionspec.ValidName(name) {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("feature %q is not a feature's name", name))
		}
		if name == provisionspec.Core {
			// Refused here rather than by the box at readiness: core is
			// not optional (ADR 26-10-16-423 §4).
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "core is not a feature a repository's settings can name: it is never off")
		}
		out[name] = sandboxconfig.Feature{Enabled: feature.Enabled}
	}
	return out, nil
}

// SandboxSkillsSourcesToModel is the request's skills sources, in order.
func SandboxSkillsSourcesToModel(in []serverapi.SandboxSkillsSource) []model.SkillsSource {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.SkillsSource, 0, len(in))
	for _, source := range in {
		out = append(out, model.SkillsSource{Source: source.Source, Directory: source.Directory})
	}
	return out
}

// SandboxSkillsToModel is the request's skills as the sandbox keeps them, or
// the refusal they earn: a name that is not one directory, a file that leaves
// its skill, or more content than a bootstrap carries (ADR 26-10-09-395 §1).
func SandboxSkillsToModel(value OptSandboxCreateConfigSkills) (sandboxconfig.Skills, error) {
	in, ok := value.Get()
	if !ok || len(in) == 0 {
		return nil, nil
	}
	skills := make(sandboxconfig.Skills, len(in))
	for name, skill := range in {
		var files []sandboxconfig.SkillFile
		for _, file := range skill.Files {
			files = append(files, sandboxconfig.SkillFile{
				Path:       file.Path,
				Content:    file.Content,
				Executable: file.Executable.Or(false),
			})
		}
		skills[name] = sandboxconfig.Skill{Skill: skill.Skill, Files: files}
	}
	if err := skills.Validate(); err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	return skills, nil
}

func SandboxGitFromModel(sandbox *model.Sandbox) *serverapi.SandboxGitIdentity {
	if sandbox == nil || sandbox.GitUserName == nil && sandbox.GitUserEmail == nil {
		return nil
	}
	git := &serverapi.SandboxGitIdentity{}
	if sandbox.GitUserName != nil {
		git.SetUserName(serverapi.NewOptString(*sandbox.GitUserName))
	}
	if sandbox.GitUserEmail != nil {
		git.SetUserEmail(serverapi.NewOptString(*sandbox.GitUserEmail))
	}
	return git
}

// sharedConversions holds the pools and harness configs already converted for
// one response, by the loaded row. A preload hands every sandbox that names a
// pool the same *model.Pool, and its converted form is a function of that row
// and of who asks, so a listing converts each once, not once per sandbox. The
// sandboxes it answers with share what the converted value points to: nothing
// may change a pool or a harness config in place through one of them. It is
// for one response, never kept: a pool's health is judged at the moment it is
// converted, and what a harness config shows depends on the caller.
type sharedConversions struct {
	pools          map[*model.Pool]serverapi.OptPool
	harnessConfigs map[*model.HarnessConfig]serverapi.OptHarnessConfig
}

func newSharedConversions() sharedConversions {
	return sharedConversions{
		pools:          map[*model.Pool]serverapi.OptPool{},
		harnessConfigs: map[*model.HarnessConfig]serverapi.OptHarnessConfig{},
	}
}

func (c sharedConversions) pool(ctx context.Context, pool *model.Pool) (serverapi.OptPool, error) {
	if converted, ok := c.pools[pool]; ok {
		return converted, nil
	}
	view, err := PoolToAPI(ctx, pool)
	if err != nil {
		return serverapi.OptPool{}, err
	}
	converted := serverapi.NewOptPool(view)
	c.pools[pool] = converted
	return converted, nil
}

func (c sharedConversions) harnessConfig(ctx context.Context, config *model.HarnessConfig) (serverapi.OptHarnessConfig, error) {
	if converted, ok := c.harnessConfigs[config]; ok {
		return converted, nil
	}
	converted, err := Convert[serverapi.OptHarnessConfig](HarnessConfigFor(ctx, config))
	if err != nil {
		return serverapi.OptHarnessConfig{}, err
	}
	c.harnessConfigs[config] = converted
	return converted, nil
}

func SandboxToAPI(ctx context.Context, sandbox *model.Sandbox, reports model.SandboxReports, usage model.RawJSON, basis SandboxUpgradeBasis) (serverapi.Sandbox, error) {
	return sandboxToAPI(ctx, sandbox, reports, usage, basis, newSharedConversions())
}

func sandboxToAPI(ctx context.Context, sandbox *model.Sandbox, reports model.SandboxReports, usage model.RawJSON, basis SandboxUpgradeBasis, shared sharedConversions) (serverapi.Sandbox, error) {
	if sandbox == nil {
		return serverapi.Sandbox{}, nil
	}
	config, err := sandboxConfigToAPI(sandbox)
	if err != nil {
		return serverapi.Sandbox{}, err
	}
	runtime, err := sandboxRuntimeToAPI(sandbox, reports, basis)
	if err != nil {
		return serverapi.Sandbox{}, err
	}
	result := serverapi.Sandbox{
		ID:              sandbox.ID,
		ProjectId:       sandbox.ProjectID,
		CreatedByUserId: sandbox.CreatedByUserID,
		Name:            serverapi.NewOptString(sandbox.ListedName()),
		DisplayName:     sandbox.DisplayName(reports.Agent),
		CreatedAt:       sandbox.CreatedAt,
		UpdatedAt:       sandbox.UpdatedAt,
		Config:          config,
		Runtime:         runtime,
	}
	if activity := sandbox.Activity(reports.Agent); activity != "" {
		result.Activity = serverapi.NewOptString(activity)
	}
	if sandbox.Origin != nil {
		converted, err := Convert[serverapi.OptOrigin](sandbox.Origin)
		if err != nil {
			return serverapi.Sandbox{}, fmt.Errorf("sandbox origin: %w", err)
		}
		result.Origin = converted
	}
	if sandbox.OriginKey != nil {
		result.OriginKey = serverapi.NewOptString(*sandbox.OriginKey)
	}
	if sandbox.PoolID != "" {
		result.PoolId = serverapi.NewOptString(sandbox.PoolID)
	}
	if !sandbox.Platform.IsZero() {
		result.Platform = serverapi.NewOptString(sandbox.Platform.String())
	}
	if sandbox.CreatedBy != nil {
		converted, err := Convert[serverapi.OptUser](sandbox.CreatedBy)
		if err != nil {
			return serverapi.Sandbox{}, fmt.Errorf("sandbox createdBy: %w", err)
		}
		result.CreatedBy = converted
	}
	if sandbox.ParentSandboxID != nil {
		result.ParentSandboxId = serverapi.NewOptString(*sandbox.ParentSandboxID)
	}
	if sandbox.CreatedBySandboxID != nil {
		result.CreatedBySandboxId = serverapi.NewOptString(*sandbox.CreatedBySandboxID)
	}
	// The discobox's own egress level (ADR 26-10-01-032), not its effective
	// policy: what a person set here, and what `box update` keeps when it is
	// given only one of its two flags.
	converted, err := Convert[serverapi.OptEgressPolicy](sandbox.Egress)
	if err != nil {
		return serverapi.Sandbox{}, fmt.Errorf("sandbox egress: %w", err)
	}
	result.Egress = converted
	if sandbox.DiscoboxAPI {
		result.DiscoboxApi = serverapi.NewOptBool(true)
	}
	if sandbox.Protected {
		result.Protected = serverapi.NewOptBool(true)
	}
	if sandbox.HarnessConfig != nil {
		converted, err := shared.harnessConfig(ctx, sandbox.HarnessConfig)
		if err != nil {
			return serverapi.Sandbox{}, fmt.Errorf("sandbox harnessConfig: %w", err)
		}
		result.HarnessConfig = converted
	}
	// The copy of what the sandbox holds (ADR 0136). Before it has reported,
	// that is the description it was created with and nothing else;
	// metaObservedAt is absent until then, which is what says so. The name
	// and the description are there only when set (ADR 26-10-12-026 §1). The
	// tags are there always, empty or not: the schema no longer requires
	// them, but a client generated from before it stopped does, and would
	// fail to read every sandbox that has none.
	tags := sandbox.Tags
	if tags == nil {
		tags = map[string]string{}
	}
	meta := serverapi.SandboxMeta{Tags: serverapi.NewOptSandboxMetaTags(tags)}
	if name := sandbox.GivenName(); name != "" {
		meta.Name = serverapi.NewOptString(name)
	}
	if sandbox.Description != nil && *sandbox.Description != "" {
		meta.Description = serverapi.NewOptString(*sandbox.Description)
	}
	result.Meta = serverapi.NewOptSandboxMeta(meta)
	if observedAt := latest(sandbox.MetaObservedAt, reports.Agent.MetaObservedAt); observedAt != nil {
		result.MetaObservedAt = serverapi.NewOptDateTime(*observedAt)
	}
	if served, ok := servedModelUsage(usage); ok {
		converted, err := Convert[serverapi.OptSandboxModelUsage](served)
		if err != nil {
			return result, fmt.Errorf("sandbox usage: %w", err)
		}
		result.Usage = converted
	}
	if sandbox.Pool != nil {
		pool, err := shared.pool(ctx, sandbox.Pool)
		if err != nil {
			return result, err
		}
		result.Pool = pool
	}
	result.Warnings = sandbox.Warnings
	if warning := SandboxSignInWarning(sandbox, reports.Agent, basis); warning != "" {
		result.Warnings = append(slices.Clip(result.Warnings), warning)
	}
	redactSandbox(ctx, sandbox.CreatedByUserID, &result)
	return result, nil
}

func sandboxConfigToAPI(sandbox *model.Sandbox) (serverapi.SandboxConfig, error) {
	config := serverapi.SandboxConfig{Name: sandbox.Name}
	if sandbox.Image != "" {
		config.Image = serverapi.NewOptString(sandbox.Image)
	}
	if sandbox.ImageDigest != "" {
		config.ImageDigest = serverapi.NewOptString(sandbox.ImageDigest)
	}
	if harness := sandbox.HarnessPin(); harness.Digest != "" {
		config.Bundle = serverapi.NewOptString(harness.Reference)
		config.BundleDigest = serverapi.NewOptString(harness.Digest)
	}
	if sandbox.HarnessManifestDigest != "" {
		config.HarnessManifestDigest = serverapi.NewOptString(sandbox.HarnessManifestDigest)
	}
	if platform := sandbox.PlatformPin(); platform.Digest != "" {
		config.PlatformBundle = serverapi.NewOptString(platform.Reference)
		config.PlatformBundleDigest = serverapi.NewOptString(platform.Digest)
	}
	if sandbox.HarnessConfigID != nil {
		config.HarnessConfigId = serverapi.NewOptString(*sandbox.HarnessConfigID)
	}
	if sandbox.Model != nil {
		config.Model = serverapi.NewOptString(*sandbox.Model)
	}
	if sandbox.ModelServiceTier != nil {
		config.ModelServiceTier = serverapi.NewOptString(*sandbox.ModelServiceTier)
	}
	if sandbox.ModelReasoningLevel != nil {
		config.ModelReasoningLevel = serverapi.NewOptString(*sandbox.ModelReasoningLevel)
	}
	if sandbox.Env != nil {
		config.Env = serverapi.NewOptSandboxConfigEnv(sandbox.Env)
	}
	if len(sandbox.Prompt) > 0 {
		config.Prompt = sandbox.Prompt
	}
	if sandbox.Source != nil {
		converted, err := Convert[serverapi.OptGitSource](sandbox.Source)
		if err != nil {
			return serverapi.SandboxConfig{}, fmt.Errorf("sandbox source: %w", err)
		}
		config.Source = converted
	}
	if sandbox.SourceCodeReferences != nil {
		converted, err := Convert[serverapi.OptSandboxConfigSourceCodeReferences](sandbox.SourceCodeReferences)
		if err != nil {
			return serverapi.SandboxConfig{}, fmt.Errorf("sandbox sourceCodeReferences: %w", err)
		}
		config.SourceCodeReferences = converted
	}
	if user := SandboxUserFromModel(sandbox); user != nil {
		config.User = serverapi.NewOptSandboxUser(*user)
	}
	if git := SandboxGitFromModel(sandbox); git != nil {
		config.Git = serverapi.NewOptSandboxGitIdentity(*git)
	}
	// The names, never the content: a listing would otherwise carry every
	// skill of every sandbox in it (ADR 26-10-09-395 §2).
	if len(sandbox.SkillNames) > 0 {
		config.SkillNames = sandbox.SkillNames
	}
	if len(sandbox.SkillsSources) > 0 {
		config.SkillsSources = make([]serverapi.SandboxSkillsSource, len(sandbox.SkillsSources))
		for i, source := range sandbox.SkillsSources {
			config.SkillsSources[i] = serverapi.SandboxSkillsSource{Source: source.Source, Directory: source.Directory}
		}
	}
	if len(sandbox.Features) > 0 {
		features := make(serverapi.SandboxConfigFeatures, len(sandbox.Features))
		for name, feature := range sandbox.Features {
			features[name] = serverapi.SandboxFeature(feature)
		}
		config.Features = serverapi.NewOptSandboxConfigFeatures(features)
	}
	// The size it was made at; none is omitted.
	if sandbox.CPUVCPUs > 0 {
		config.CpuVcpus = serverapi.NewOptFloat64(sandbox.CPUVCPUs)
	}
	if sandbox.MemoryBytes > 0 {
		config.MemoryBytes = serverapi.NewOptInt64(sandbox.MemoryBytes)
	}
	return config, nil
}

// latest is the later of two times, either of which may be missing.
func latest(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.After(*a)) {
		return b
	}
	return a
}

// sandboxWakeToAPI is the start the server holds for the sandbox, as the
// server will run it: the time it set its timer for, and how long from now
// that is by the server's own clock. Both come from the recorded WakeAt, not
// from the sandbox's file or clock, so a wake the sandbox named wrongly reads
// as the distance it will really be. Absent when the sandbox is not present
// or holds no wake.
func sandboxWakeToAPI(sandbox *model.Sandbox, now time.Time) serverapi.OptSandboxWake {
	if sandbox.WakeAt == nil || sandbox.DesiredState != model.DesiredStatePresent {
		return serverapi.OptSandboxWake{}
	}
	// The time is the sandbox's own to name, through its status or a file's
	// date, and the API's date-time is four digits of year: one outside them
	// would encode as a value every client refuses to read, for the whole
	// listing. A wake that far off is never started on, so none is shown.
	if year := sandbox.WakeAt.UTC().Year(); year < 0 || year > 9999 {
		return serverapi.OptSandboxWake{}
	}
	// Rounded up: a wake still ahead is never 0, which means it has passed.
	// Sub saturates for a wake centuries off, which the sandbox can name with
	// the date of a file, so the rounding is a division and no addition that
	// could overflow into a negative the API refuses.
	in := max(sandbox.WakeAt.Sub(now), 0)
	seconds := int64(in / time.Second)
	if in%time.Second > 0 {
		seconds++
	}
	return serverapi.NewOptSandboxWake(serverapi.SandboxWake{
		At:        sandbox.WakeAt.UTC(),
		InSeconds: seconds,
	})
}

func sandboxRuntimeToAPI(sandbox *model.Sandbox, reports model.SandboxReports, basis SandboxUpgradeBasis) (serverapi.SandboxRuntime, error) {
	runtime := serverapi.SandboxRuntime{
		DesiredState:       serverapi.SandboxRuntimeDesiredState(sandbox.DesiredState),
		DisplayState:       serverapi.NewOptSandboxRuntimeDisplayState(serverapi.SandboxRuntimeDisplayState(sandbox.DisplayState())),
		Generation:         sandbox.Generation,
		ObservedGeneration: sandbox.ObservedGeneration,
		PowerRevision:      serverapi.NewOptString(strconv.FormatInt(sandbox.WakeEpoch, 10)),
		State:              serverapi.SandboxRuntimeState(sandbox.State),
		StateChangedAt:     serverapi.NewOptDateTime(sandbox.StateChangedAt),
	}
	// Omitted rather than sent empty: empty means no agent has reported on this
	// sandbox yet, and an empty string is not a member of the runtimeState enum
	// (ADR 0034 §2).
	if sandbox.RuntimeState != "" {
		runtime.RuntimeState = serverapi.NewOptSandboxRuntimeRuntimeState(serverapi.SandboxRuntimeRuntimeState(sandbox.RuntimeState))
	}
	if sandbox.RuntimeStateChangedAt != nil {
		runtime.RuntimeStateChangedAt = serverapi.NewOptDateTime(*sandbox.RuntimeStateChangedAt)
	}
	if message := sandbox.RuntimeMessage(); message != nil {
		runtime.ErrorMessage = serverapi.NewOptString(*message)
		if message == sandbox.ErrorMessage && sandbox.ErrorReason != "" {
			runtime.ErrorReason = serverapi.NewOptSandboxRuntimeErrorReason(serverapi.SandboxRuntimeErrorReason(sandbox.ErrorReason))
		}
	}
	// Only while it is being deleted, which nothing takes back (ADR
	// 26-12-05-146 §1): the row goes once a removal succeeds.
	if sandbox.DesiredState == model.DesiredStateDeleted && sandbox.DeleteError != nil {
		runtime.DeleteError = serverapi.NewOptString(*sandbox.DeleteError)
		if sandbox.DeleteErrorAt != nil {
			runtime.DeleteErrorAt = serverapi.NewOptDateTime(*sandbox.DeleteErrorAt)
		}
	}
	if activeAt := latest(sandbox.LastActiveAt, reports.Agent.LastActiveAt); activeAt != nil {
		runtime.LastActiveAt = serverapi.NewOptDateTime(*activeAt)
	}
	if reports.State.ReportedAt != nil {
		runtime.StateReportedAt = serverapi.NewOptDateTime(*reports.State.ReportedAt)
	}
	if len(sandbox.SourceDeliveries) > 0 {
		converted, err := Convert[serverapi.OptSandboxRuntimeSourceDeliveries](sandbox.SourceDeliveries)
		if err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox sourceDeliveries: %w", err)
		}
		runtime.SourceDeliveries = converted
	}
	if sandbox.SourceDeliveredAt != nil {
		runtime.SourceDeliveredAt = serverapi.NewOptDateTime(*sandbox.SourceDeliveredAt)
	}
	if upgrade := SandboxUpgrade(sandbox, basis); upgrade != nil {
		converted, err := Convert[serverapi.OptSandboxUpgrade](upgrade)
		if err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox upgrade: %w", err)
		}
		runtime.Upgrade = converted
	}
	if sandbox.AutomaticRepair != nil {
		converted, err := Convert[serverapi.OptSandboxAutomaticRepair](sandbox.AutomaticRepair)
		if err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox automaticRepair: %w", err)
		}
		runtime.AutomaticRepair = converted
	}
	if powerDown := sandbox.CurrentPowerDown(); powerDown != nil {
		converted, err := Convert[serverapi.OptSandboxPowerDown](powerDown)
		if err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox powerDown: %w", err)
		}
		runtime.PowerDown = converted
	}
	runtime.Wake = sandboxWakeToAPI(sandbox, time.Now())
	if restart := sandbox.CurrentPoolRestart(); restart != nil {
		runtime.PoolRestart = serverapi.NewOptSandboxPoolRestart(serverapi.SandboxPoolRestart{
			At:     restart.At,
			Reason: restart.Reason,
		})
	}
	if kill := sandbox.LastOOMKill(); kill != nil {
		converted, err := Convert[serverapi.OptSandboxOOMKill](kill)
		if err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox oomKill: %w", err)
		}
		runtime.OomKill = converted
	}
	if len(reports.Agent.Status) > 0 {
		if err := json.Unmarshal(reports.Agent.Status, &runtime.AgentStatus); err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox agentStatus: %w", err)
		}
	}
	if reports.Agent.ObservedAt != nil {
		runtime.AgentStatusObservedAt = serverapi.NewOptDateTime(*reports.Agent.ObservedAt)
	}
	if len(reports.Resources.Resources) > 0 {
		if err := json.Unmarshal(reports.Resources.Resources, &runtime.Resources); err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox resources: %w", err)
		}
	}
	if reports.Resources.ObservedAt != nil {
		runtime.ResourcesObservedAt = serverapi.NewOptDateTime(*reports.Resources.ObservedAt)
	}
	if len(sandbox.ProvisionProgress) > 0 {
		if err := json.Unmarshal(sandbox.ProvisionProgress, &runtime.ProvisionProgress); err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox provisionProgress: %w", err)
		}
	}
	if sandbox.ProvisionProgressAt != nil {
		runtime.ProvisionProgressAt = serverapi.NewOptDateTime(*sandbox.ProvisionProgressAt)
	}
	if len(sandbox.StartedFrom) > 0 {
		if err := json.Unmarshal(sandbox.StartedFrom, &runtime.StartedFrom); err != nil {
			return serverapi.SandboxRuntime{}, fmt.Errorf("sandbox startedFrom: %w", err)
		}
	}
	return runtime, nil
}

// HarnessPins is what a harness config pins a sandbox to (ADR 26-10-16-423
// §2): its bundle, which the box applies, and the digest of the manifest
// composed from it, which its container is built with.
type HarnessPins struct {
	Bundle         model.BundlePin
	ManifestDigest string
}

// HarnessConfigPins is what config pins a sandbox to now, and false when it
// pins nothing: a config registered before bundles, which has no bundle, or
// one whose bundle has no content digest yet — a development bundle no pool
// has built — which no box can fetch.
func HarnessConfigPins(config *model.HarnessConfig) (HarnessPins, bool) {
	if config == nil {
		return HarnessPins{}, false
	}
	bundle := strings.TrimSpace(config.Bundle)
	if bundle == "" {
		return HarnessPins{}, false
	}
	digest := strings.TrimSpace(config.BundleDigest)
	return HarnessPins{Bundle: model.BundlePin{Reference: bundle, Digest: digest}, ManifestDigest: strings.TrimSpace(config.ManifestDigest)},
		imagecache.IsDigest(digest)
}

// ReleasePins are the bundles the release names that every delivered box is
// pinned to: the platform it applies first, and the agent its pool places it
// with (ADR 26-10-24-953 §2). Each is zero when the release's reference has
// not resolved.
type ReleasePins struct {
	Platform model.BundlePin
	Agent    model.BundlePin
}

// SandboxPinTarget is what a sandbox is pinned to: its harness config's
// pins, and the release's.
type SandboxPinTarget struct {
	// Harness is zero when the harness config offers nothing to move to,
	// which leaves the sandbox's own in place.
	Harness HarnessPins
	// Platform and Agent are the release's bundles as its references
	// resolve; a zero one is not known, which leaves the sandbox's own in
	// place.
	Platform model.BundlePin
	Agent    model.BundlePin
}

// Empty reports whether the target has nothing to move a sandbox to.
func (t SandboxPinTarget) Empty() bool { return t == SandboxPinTarget{} }

// Apply writes the target's pins onto sandbox. A harness, a platform or an
// agent the target does not name leaves the sandbox's as it is. A harness it
// names replaces its pins, so a sandbox from before bundles leaves the
// runnable image it carried behind once it is pinned to its bundle.
func (t SandboxPinTarget) Apply(sandbox *model.Sandbox) {
	platform, harness := sandbox.PlatformPin(), sandbox.HarnessPin()
	if t.Harness != (HarnessPins{}) {
		sandbox.Image, sandbox.ImageDigest = "", ""
		harness = t.Harness.Bundle
		sandbox.HarnessManifestDigest = t.Harness.ManifestDigest
	}
	if t.Platform.Digest != "" {
		platform = t.Platform
	}
	sandbox.SetPins(platform, harness)
	if t.Agent.Digest != "" {
		sandbox.SetAgentPin(t.Agent)
	}
}

// upgradeReason is why an upgrade is available: the first pin that moved.
func (t SandboxPinTarget) upgradeReason(sandbox *model.Sandbox) string {
	harness := t.Harness != (HarnessPins{})
	switch {
	case harness && t.Harness.Bundle.Digest != sandbox.HarnessPin().Digest:
		return "bundleDigestChanged"
	case harness && t.Harness.ManifestDigest != sandbox.HarnessManifestDigest:
		return "manifestDigestChanged"
	case t.Platform.Digest != "" && t.Platform.Digest != sandbox.PlatformPin().Digest:
		return "platformBundleDigestChanged"
	case t.Agent.Digest != "" && t.Agent.Digest != sandbox.AgentBundleDigest:
		return "agentBundleDigestChanged"
	}
	return "bundleDigestChanged"
}

// SandboxUpgradeTarget reports what an upgrade would move sandbox to, and
// whether that differs from what it runs now. It is the single implementation
// of the rule (ADR 0016 §2), shared by the read path that reports an available
// upgrade and the mutation that applies one — those two answering differently
// is a sandbox lying about itself.
//
// The harness's pins are its config's now (HarnessConfigPins), and the
// platform and agent the bundles the release's references resolve to now,
// each zero when that is not known (ADR 26-10-16-423 §7, ADR 26-10-24-953
// §2). A pin that moved makes an upgrade available, and it is the digest that
// says so: comparing tags would report "up to date" for every sandbox on a tag
// its workflow rebuilds in place, which is the failure ADR 0016 §1 exists to
// prevent. The release's bundles are every box's, so they are a target of
// their own even for a sandbox whose harness has nothing to move to.
//
// A sandbox from before bundles, pinned to a runnable harness image, has no
// bundle pin, so its harness's bundle is always a move for it.
//
// A zero SandboxPinTarget means there is nothing to move to, which is a
// different answer from "already up to date" and is reported differently.
//
// config is the sandbox's harness config, or the project's fallback `shell`
// config when the sandbox has none yet. A sandbox with no harness config is
// always reported as upgradable, whatever its pins: what the upgrade changes
// for it is adopting the config, and its pins matching already is not the
// same as it being converged (ADR 0032 §4).
func SandboxUpgradeTarget(sandbox *model.Sandbox, config *model.HarnessConfig, release ReleasePins) (SandboxPinTarget, bool) {
	var target SandboxPinTarget
	available := false
	if pins, ok := HarnessConfigPins(config); ok {
		target.Harness = pins
		available = sandbox.HarnessConfigID == nil || pins.Bundle.Digest != sandbox.HarnessPin().Digest ||
			pins.ManifestDigest != sandbox.HarnessManifestDigest
	}
	if release.Platform.Digest != "" {
		target.Platform = release.Platform
		available = available || release.Platform.Digest != sandbox.PlatformPin().Digest
	}
	if release.Agent.Digest != "" {
		target.Agent = release.Agent
		available = available || release.Agent.Digest != sandbox.AgentBundleDigest
	}
	return target, available
}

// SandboxUpgradeBasis is what a sandbox's available upgrade is read against
// besides its own harness config: the project's reserved `shell` config,
// which a legacy sandbox with no harness config of its own upgrades to (ADR
// 0032 §4; nil when seeding has not created it), and the release's bundles as
// its references were last resolved (each zero when it has not been). It also
// carries what the read of a box built before save-back was removed warns
// against.
type SandboxUpgradeBasis struct {
	Fallback *model.HarnessConfig
	Release  ReleasePins
	// SignedIn are the project's harness configs that hold a sign-in, which
	// SandboxSignInWarning reads.
	SignedIn []string
}

// SandboxSignInWarning is what a running box built before save-back was
// removed warns while a sign-in on its config can pair the sign-in's token
// with the account claims in the box's saved credential document (ADR
// 26-12-18-506 §6, ADR 26-12-15-359 §5): its agent does not honor sign-ins,
// its harness declares credential files, and its config holds a sign-in.
// Empty when any of those does not hold. No box is restarted for it. Its
// advice is a stop and a start: the start rebuilds such a box on the current
// release whatever its project's upgrade policy, and a restart, which the
// pool makes in place, keeps its agent.
func SandboxSignInWarning(sandbox *model.Sandbox, report model.SandboxAgentReport, basis SandboxUpgradeBasis) string {
	config := sandbox.HarnessConfig
	if config == nil || sandbox.HarnessConfigID == nil || config.ID != *sandbox.HarnessConfigID ||
		sandbox.RuntimeState != model.SandboxRuntimeStateRunning || !sandbox.BuiltBeforeSaveBackRemoval() ||
		report.HonorsSignIns() || len(config.CredentialDeclaration().CredentialFiles) == 0 ||
		!slices.Contains(basis.SignedIn, config.ID) {
		return ""
	}
	return fmt.Sprintf("the sign-in on harness %q may be used with the account of a login saved in this discobox, whose agent does not honor sign-ins; stop the discobox and start it again to rebuild it on the current release", config.Name)
}

// SandboxUpgrade renders the upgrade field of a sandbox API response, or nil
// when the sandbox has nothing to move to.
//
// Derived on every read from the preloaded harness config, never stored: a
// cached flag would have to be invalidated by every path that writes a harness
// config, and the first one that forgot would leave a sandbox misreporting its
// own state.
func SandboxUpgrade(sandbox *model.Sandbox, basis SandboxUpgradeBasis) map[string]any {
	if sandbox == nil {
		return nil
	}
	config := sandbox.HarnessConfig
	if sandbox.HarnessConfigID == nil {
		config = basis.Fallback
	}
	target, available := SandboxUpgradeTarget(sandbox, config, basis.Release)
	if target.Empty() {
		return nil
	}
	upgrade := map[string]any{"available": available}
	if sandbox.ImageDigest != "" {
		upgrade["currentImage"], upgrade["currentImageDigest"] = sandbox.Image, sandbox.ImageDigest
	}
	if digest := sandbox.HarnessPin().Digest; digest != "" {
		upgrade["currentBundleDigest"] = digest
	}
	if target.Harness.Bundle.Digest != "" {
		upgrade["targetBundleDigest"] = target.Harness.Bundle.Digest
	}
	if digest := sandbox.PlatformPin().Digest; digest != "" {
		upgrade["currentPlatformBundleDigest"] = digest
	}
	if target.Platform.Digest != "" {
		upgrade["targetPlatformBundleDigest"] = target.Platform.Digest
	}
	if sandbox.AgentBundleDigest != "" {
		upgrade["currentAgentBundleDigest"] = sandbox.AgentBundleDigest
	}
	if target.Agent.Digest != "" {
		upgrade["targetAgentBundleDigest"] = target.Agent.Digest
	}
	if available {
		upgrade["reason"] = target.upgradeReason(sandbox)
	}
	return upgrade
}

// SandboxesToAPI is SandboxToAPI over a listing, with each sandbox's reports
// and stored model usage by its ID.
func SandboxesToAPI(ctx context.Context, sandboxes []model.Sandbox, reports map[string]model.SandboxReports, usage map[string]model.RawJSON, basis SandboxUpgradeBasis) ([]serverapi.Sandbox, error) {
	out := make([]serverapi.Sandbox, 0, len(sandboxes))
	shared := newSharedConversions()
	for i := range sandboxes {
		converted, err := sandboxToAPI(ctx, &sandboxes[i], reports[sandboxes[i].ID], usage[sandboxes[i].ID], basis, shared)
		if err != nil {
			return nil, err
		}
		out = append(out, converted)
	}
	return out, nil
}

// OriginToModel converts a client-declared origin, or returns nil when the
// client sent none. Origin is recorded verbatim: it is provenance, not intent,
// and nothing here interprets or normalizes what the client reported.
func OriginToModel(input serverapi.OptOrigin) *model.Origin {
	value, ok := input.Get()
	if !ok {
		return nil
	}
	return &model.Origin{
		HostID:   strings.TrimSpace(value.HostId),
		Hostname: strings.TrimSpace(value.Hostname.Or("")),
		User:     strings.TrimSpace(value.User.Or("")),
	}
}

func GitSourceToModel(input serverapi.GitSource) model.GitSource {
	out := model.GitSource{Kind: string(input.Kind)}
	if value, ok := input.Slug.Get(); ok {
		out.Slug = &value
	}
	if urlValue, ok := input.URL.Get(); ok {
		value := urlValue.String()
		out.URL = &value
	}
	if value, ok := input.LocalDirectory.Get(); ok {
		out.LocalDirectory = &value
	}
	out.NoLocalRepository = input.NoLocalRepository.Or(false)
	out.NoLocalCommits = input.NoLocalCommits.Or(false)
	out.NoLocalGitDirectory = input.NoLocalGitDirectory.Or(false)
	if value, ok := input.UpstreamUrl.Get(); ok {
		out.UpstreamURL = &value
	}
	if meta, ok := input.SSH.Get(); ok {
		out.SSH = &sandboxconfig.SourceSSH{
			Alias: meta.Alias, Hostname: meta.Hostname.Or(""), Port: meta.Port.Or(0),
			User: meta.User.Or(""), KnownHosts: meta.KnownHosts,
		}
	}
	if value, ok := input.DefaultBranch.Get(); ok {
		out.DefaultBranch = &value
	}
	if checkout, ok := input.Checkout.Get(); ok {
		out.Checkout = &model.GitSourceCheckout{}
		if value, ok := checkout.Commit.Get(); ok {
			out.Checkout.Commit = &value
		}
		if value, ok := checkout.RefName.Get(); ok {
			out.Checkout.RefName = &value
		}
		if value, ok := checkout.RefType.Get(); ok {
			out.Checkout.RefType = &value
		}
	}
	if workspace, ok := input.Workspace.Get(); ok {
		out.Workspace = &model.GitSourceWorkspace{}
		if value, ok := workspace.Mode.Get(); ok {
			mode := string(value)
			out.Workspace.Mode = mode
		}
		if value, ok := workspace.SnapshotRef.Get(); ok {
			out.Workspace.SnapshotRef = &value
		}
		if value, ok := workspace.BaseCommit.Get(); ok {
			out.Workspace.BaseCommit = &value
		}
	}
	if destination, ok := input.Destination.Get(); ok {
		out.Destination = &model.GitSourceDestination{}
		if value, ok := destination.Directory.Get(); ok {
			out.Destination.Directory = &value
		}
		if value, ok := destination.WorkingDirectory.Get(); ok {
			out.Destination.WorkingDirectory = &value
		}
	}
	if value, ok := input.Purpose.Get(); ok {
		out.Purpose = string(value)
	}
	return out
}

func SourceCodeReferencesToModel(input serverapi.SandboxCreateConfigSourceCodeReferences) model.SourceCodeReferences {
	out := make(model.SourceCodeReferences, len(input))
	for key, source := range input {
		out[key] = GitSourceToModel(source)
	}
	return out
}

func DefaultGitSourceSlugs(primary *model.GitSource, refs model.SourceCodeReferences) {
	used := map[string]struct{}{}
	if primary != nil {
		primary.Slug = defaultGitSourceSlug(primary.Slug, sandboxconfig.PrimarySourceSlug, used)
	}
	// The primary's source data is mounted under this name whatever the
	// primary's own slug, and in a sandbox with no primary at all, so it is
	// never a reference's.
	used[sandboxconfig.PrimarySourceSlug] = struct{}{}

	keys := make([]string, 0, len(refs))
	for key := range refs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		source := refs[key]
		source.Slug = defaultGitSourceSlug(source.Slug, key, used)
		refs[key] = source
	}
}

func defaultGitSourceSlug(existing *string, seed string, used map[string]struct{}) *string {
	base := slugify(seed)
	if existing != nil && strings.TrimSpace(*existing) != "" {
		base = slugify(*existing)
	}
	base = trimSlugBase(base, 63)
	if base == "" {
		base = "source"
	}
	slug := base
	if _, ok := used[slug]; ok {
		slug = fmt.Sprintf("%s-%08x", trimSlugBase(base, 54), stableSlugHash(seed))
		for i := 2; ; i++ {
			if _, ok := used[slug]; !ok {
				break
			}
			slug = fmt.Sprintf("%s-%d", trimSlugBase(base, 61), i)
		}
	}
	used[slug] = struct{}{}
	return &slug
}

func slugify(value string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if b.Len() > 0 && !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func stableSlugHash(value string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(value))
	return h.Sum32()
}

func trimSlugBase(value string, maxLen int) string {
	value = strings.Trim(value, "-")
	if len(value) <= maxLen {
		return value
	}
	return strings.Trim(value[:maxLen], "-")
}

func RawMessage(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return json.RawMessage(raw)
}

// RequestBindings are the live bindings a request's parts were answered with:
// nil for a part not approved, or whose binding has since been removed or
// lapsed.
type RequestBindings struct {
	Use, Delegate *model.SecretBinding
	// UseRevision is the use binding's revision as the asking pool is named
	// it, with the binding, to look for in what its proxy holds (ADR
	// 26-12-04-514 §2): empty when there is no use binding or the pool takes
	// no grant marks, as SandboxCredentialGrant.BindingRevision is.
	UseRevision string
}

// AgentCredentialRequestStatus maps a request's answer onto the protocol's
// vocabulary (ADR 26-11-02-022 §4): pending until a person answers, then
// granted when any part is, denied when none is. The protocol says
// "granted", the control plane says "approved", and only the control plane
// knows that an approval whose binding has since been removed or lapsed no
// longer holds.
func AgentCredentialRequestStatus(req *model.SecretRequest, bindings RequestBindings) string {
	if req.Status == model.SecretRequestStatusPending {
		return model.SecretRequestStatusPending
	}
	if AgentCredentialPartStatus(req.Use, bindings.Use) == "granted" || AgentCredentialPartStatus(req.Delegate, bindings.Delegate) == "granted" {
		return "granted"
	}
	return model.SecretRequestStatusDenied
}

// AgentCredentialPartStatus is one part's status as the protocol says it.
func AgentCredentialPartStatus(part model.SecretRequestPart, binding *model.SecretBinding) string {
	switch part.Outcome {
	case model.SecretRequestPartApproved:
		if binding == nil {
			return model.SecretRequestStatusDenied
		}
		return "granted"
	case model.SecretRequestPartDenied:
		return model.SecretRequestStatusDenied
	default:
		return model.SecretRequestStatusPending
	}
}

// EgressPolicyToModel reads an egress policy level off the API, refusing one
// the proxy could not enforce as a bad request naming the entry.
func EgressPolicyToModel(in apimodel.EgressPolicy) (egress.Policy, error) {
	allow, _ := in.Allow.Get()
	passthrough, _ := in.Passthrough.Get()
	level := egress.Policy{Allow: egress.Normalize(allow), DenyByDefault: in.DenyByDefault.Or(false), Passthrough: egress.Normalize(passthrough)}
	if err := level.Validate(); err != nil {
		return egress.Policy{}, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	return level, nil
}

// DenialMessage is a denial's message as it is stored (model.DenialMessage),
// refused with 400 when it is not plain text within the limit
// (ADR 26-12-04-993 §2).
func DenialMessage(raw string) (string, error) {
	message, err := model.DenialMessage(raw)
	if err != nil {
		return "", apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	return message, nil
}

// servedModelUsage is a sandbox's stored model usage as the API serves it now:
// decoded into the current modelusage.Usage and encoded again, so a document
// stored under an older shape is served with every field the schema now
// requires rather than failing the read of the sandbox carrying it (the
// failure ADR 26-12-01-953 §5 keeps the field open against). One that cannot
// be decoded at all is served as absent, as a pool that never reported. So is
// one that counts nothing: absent is what tells "no count reported" from a
// count of zero.
func servedModelUsage(stored model.RawJSON) (modelusage.Usage, bool) {
	if len(stored) == 0 {
		return modelusage.Usage{}, false
	}
	var usage modelusage.Usage
	if err := json.Unmarshal(stored, &usage); err != nil {
		return modelusage.Usage{}, false
	}
	if len(usage.Models) == 0 && usage.Task == nil {
		return modelusage.Usage{}, false
	}
	if usage.Models == nil {
		usage.Models = []modelusage.ModelCounts{}
	}
	// The totals are the models' sums, derived again rather than trusted
	// to have been stored.
	usage.Total = modelusage.Sum(usage.Models)
	if usage.Task != nil {
		if usage.Task.Models == nil {
			usage.Task.Models = []modelusage.ModelCounts{}
		}
		usage.Task.Total = modelusage.Sum(usage.Task.Models)
	}
	return usage, true
}
