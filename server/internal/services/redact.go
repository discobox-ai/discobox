package services

import (
	"context"
	"maps"
	"net/url"
	"slices"

	"github.com/go-faster/jx"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// What a project role may not read is taken out of an answer as it is made
// (ADR 26-12-14-049 §2). Everyone who is not held to a role reads all of it.

// FailureTextWithheld is what a project_view person reads in place of the text
// of a discobox's failure. That text is a pool's or a provider's, and can be
// the guest's own stderr from applying its provisioning.
const FailureTextWithheld = "The discobox failed. A project member can read why."

// StartedFromReasonWithheld stands in for why a discobox was not made from its
// plan's snapshot, which can hold the output of the snapshot's failed build.
const StartedFromReasonWithheld = "A project member can read why."

// FailureTextFor is text, the words of a discobox's failure, as the caller may
// read it: below project_member, FailureTextWithheld in its place. Text that
// is empty stays empty, so a discobox that has not failed still reads as such.
func FailureTextFor(ctx context.Context, text string) string {
	if text == "" {
		return ""
	}
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Lacks(model.ProjectRoleMember) {
		return FailureTextWithheld
	}
	return text
}

// redactSandbox takes out of sb what only its creator and a project's admins
// read: the values of its environment variables, its prompt, and what its
// agent reported, which carries the state of its source. A variable keeps its
// name. creator is the sandbox's. Below project_member it also replaces the
// text of its failures: its error, its delete error, and the failure an
// automatic repair answers (FailureTextFor). Why it was not made from a snapshot
// goes for them too, and for a sandbox or a workload, which reads no snapshot's
// failure (ADR 27-01-01-163 §4).
func redactSandbox(ctx context.Context, creator string, sb *serverapi.Sandbox) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return
	}
	if !mayReadProcesses(principal, creator) {
		withoutProcesses(sb)
	}
	if from, set := sb.Runtime.StartedFrom.Get(); set && from.Reason.Or("") != "" &&
		(ReadsAsProgram(principal) || principal.Lacks(model.ProjectRoleMember)) {
		from.Reason = serverapi.NewOptString(StartedFromReasonWithheld)
		sb.Runtime.StartedFrom = serverapi.NewOptSandboxStartedFrom(from)
	}
	if message, set := sb.Runtime.ErrorMessage.Get(); set {
		sb.Runtime.ErrorMessage = serverapi.NewOptString(FailureTextFor(ctx, message))
	}
	if message, set := sb.Runtime.DeleteError.Get(); set {
		sb.Runtime.DeleteError = serverapi.NewOptString(FailureTextFor(ctx, message))
	}
	if repair, set := sb.Runtime.AutomaticRepair.Get(); set {
		if failure, set := repair.Failure.Get(); set {
			repair.Failure = serverapi.NewOptString(FailureTextFor(ctx, failure))
			sb.Runtime.AutomaticRepair = serverapi.NewOptSandboxAutomaticRepair(repair)
		}
	}
	if principal.MayReadPrivate(creator) {
		return
	}
	if env, set := sb.Config.Env.Get(); set {
		blank := make(serverapi.SandboxConfigEnv, len(env))
		for name := range env {
			blank[name] = ""
		}
		sb.Config.Env = serverapi.NewOptSandboxConfigEnv(blank)
	}
	sb.Config.Prompt = nil
	if source, set := sb.Config.Source.Get(); set {
		sb.Config.Source = serverapi.NewOptGitSource(withoutUserinfo(source))
	}
	if references, set := sb.Config.SourceCodeReferences.Get(); set {
		stripped := make(serverapi.SandboxConfigSourceCodeReferences, len(references))
		for path, source := range references {
			stripped[path] = withoutUserinfo(source)
		}
		sb.Config.SourceCodeReferences = serverapi.NewOptSandboxConfigSourceCodeReferences(stripped)
	}
	// What the program in the sandbox says it is doing is its output: the
	// activity, and the display name that joins it to the name.
	sb.Activity.Reset()
	if name, set := sb.Name.Get(); set {
		sb.DisplayName = name
	}
	sb.Runtime.AgentStatus.Reset()
	sb.Runtime.AgentStatusObservedAt.Reset()
}

// mayReadProcesses reports whether the principal may read the processes of the
// sandbox creator made: a member their own sandbox's, and an admin any. Their
// command lines can hold a secret, so no sandbox or workload reads another's,
// whoever it acts as (ADR 27-01-01-163 §4).
func mayReadProcesses(principal auth.Principal, creator string) bool {
	return !ReadsAsProgram(principal) && principal.MayReadPrivate(creator)
}

// ReadsAsProgram reports whether the principal is a sandbox or a workload
// calling the API, which is sent no other sandbox's processes.
func ReadsAsProgram(principal auth.Principal) bool {
	return principal.Type == auth.PrincipalTypeSandbox || principal.Type == auth.PrincipalTypeWorkload
}

// withoutProcesses takes the two stored copies of a sandbox's processes out of
// it: the ranking in its resource report, from a pool agent that still reports
// one, and the raw counters in an agent status stored whole by an earlier
// release.
func withoutProcesses(sb *serverapi.Sandbox) {
	if resources, set := sb.Runtime.Resources.Get(); set {
		delete(resources, "processes")
	}
	if status, set := sb.Runtime.AgentStatus.Get(); set {
		delete(status, "resources")
	}
}

// redactPool takes out of pool what the caller may not read of the snapshots
// its report carries, from a pool agent that still reports them.
func redactPool(ctx context.Context, pool *serverapi.Pool) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || !principal.Lacks(model.ProjectRoleMember) {
		return
	}
	resources, set := pool.Resources.Get()
	if !set {
		return
	}
	raw, reported := resources["snapshots"]
	if !reported {
		return
	}
	var snapshots serverapi.PoolSnapshots
	if err := snapshots.UnmarshalJSON(raw); err != nil {
		// What cannot be read cannot be redacted.
		delete(resources, "snapshots")
		return
	}
	RedactPoolSnapshots(ctx, &snapshots)
	var encoder jx.Encoder
	snapshots.Encode(&encoder)
	resources["snapshots"] = jx.Raw(encoder.Bytes())
}

// RedactPoolSnapshots replaces the text of snapshots' failures for a caller
// below project_member (FailureTextFor): it can end with the output of the
// build it is about (ADR 27-01-01-163 §4).
func RedactPoolSnapshots(ctx context.Context, snapshots *serverapi.PoolSnapshots) {
	redact := func(text *serverapi.OptString) {
		if value, set := text.Get(); set {
			text.SetTo(FailureTextFor(ctx, value))
		}
	}
	progress := func(reported *serverapi.OptPoolSnapshotProgress) {
		if !reported.Set {
			return
		}
		redact(&reported.Value.Error)
		for name, feature := range reported.Value.Features.Value {
			redact(&feature.Error)
			reported.Value.Features.Value[name] = feature
		}
	}
	for i := range snapshots.Building {
		progress(&snapshots.Building[i].Progress)
	}
	for i := range snapshots.Failed {
		redact(&snapshots.Failed[i].Error)
		progress(&snapshots.Failed[i].Progress)
	}
}

// withoutUserinfo is source without the credential its remote's URL may carry.
func withoutUserinfo(source serverapi.GitSource) serverapi.GitSource {
	if remote, set := source.URL.Get(); set && remote.User != nil {
		remote.User = nil
		source.URL = serverapi.NewOptURI(remote)
	}
	if upstream := source.UpstreamUrl.Or(""); upstream != "" {
		parsed, err := url.Parse(upstream)
		switch {
		// What does not parse may still hold a credential.
		case err != nil:
			source.UpstreamUrl.Reset()
		case parsed.User != nil:
			parsed.User = nil
			source.UpstreamUrl = serverapi.NewOptString(parsed.String())
		}
	}
	return source
}

// HarnessConfigFor is config as the caller may read it: below project_member,
// without the contents of its files or the values of its environment
// variables.
func HarnessConfigFor(ctx context.Context, config *model.HarnessConfig) *model.HarnessConfig {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || config == nil || !principal.Lacks(model.ProjectRoleMember) {
		return config
	}
	out := *config
	out.Files = blankFiles(config.Files)
	out.FileOverrides = nil
	out.Env = blankValues(config.Env)
	out.EnvOverrides = blankValues(config.EnvOverrides)
	return &out
}

// blankValues is env with its names and no values.
func blankValues(env map[string]string) map[string]string {
	out := maps.Clone(env)
	for name := range out {
		out[name] = ""
	}
	return out
}

func blankFiles(files []model.HarnessConfigFile) []model.HarnessConfigFile {
	out := slices.Clone(files)
	for i := range out {
		out[i].Content = ""
	}
	return out
}

// RedactGateway takes out of gw the values of the headers it sets, which carry
// credentials, for anyone below project_admin. A header keeps its name.
func RedactGateway(ctx context.Context, gw *model.ProjectGateway) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || !principal.Lacks(model.ProjectRoleAdmin) {
		return
	}
	gw.RequestHeaders.Set = blankHeaderValues(gw.RequestHeaders.Set)
	gw.RequestHeaders.Add = blankHeaderValues(gw.RequestHeaders.Add)
}

// blankHeaderValues is a copy of headers without their values.
func blankHeaderValues(headers []gateway.Header) []gateway.Header {
	out := slices.Clone(headers)
	for i := range out {
		out[i].Value = ""
	}
	return out
}
