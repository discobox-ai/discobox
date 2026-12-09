package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
)

// sandboxGitState is the sandbox's current git position, as its own agent last
// reported it: which commit the primary source's working tree is sitting on,
// and whether anything there is uncommitted. It is derived, never fetched — the
// sandbox-agent pushes it through the pool agent (ADR 0030), so a listing can
// show it for every row without a git invocation anywhere.
type sandboxGitState struct {
	// Known separates "the agent has reported" from "nothing has reported
	// yet". A stopped or just-created sandbox has no state to show, which is
	// not the same as a clean one.
	Known bool

	// Branch and Commit are the box's words, escaped for display
	// (terminalSafe). A real SHA is printable and passes through unchanged,
	// so Commit still compares equal to the spawn commit it names.
	Branch string
	Commit string // head, full SHA
	Clean  bool   // no uncommitted changes in the working tree
	// UninitializedSubmodules counts the submodules the sandbox's checkout
	// left uninitialised, which git reads as clean and the box lacks
	// (ADR 26-12-01-215 §4).
	UninitializedSubmodules int

	// The diff stat the agent measured: what the sandbox holds against the
	// spawn commit, forwarded to the merge base with upstream once the
	// sandbox has fetched so pulled commits do not count (ADR 0018's rule,
	// per ADR 0037) — committed and uncommitted tracked changes both, as
	// `git diff --shortstat` counts them. DiffKnown separates "nothing
	// changed" from a report that carried no stat (no base commit recorded,
	// or one the repository does not have).
	DiffKnown   bool
	DiffFiles   int
	DiffAdded   int
	DiffDeleted int

	ObservedAt time.Time
}

// changes describes the working tree and committed history relative to spawn.
// Ready means clean with commits beyond spawn; it does not track Git pushes.
// Partial is what would be clean but for submodules the box never got.
func (g sandboxGitState) changes(spawnCommit string) string {
	switch {
	case !g.Known:
		return "-"
	case !g.Clean:
		return "dirty"
	case g.Commit != "" && g.Commit != spawnCommit:
		return "ready"
	case g.UninitializedSubmodules > 0:
		return "partial"
	default:
		return "clean"
	}
}

// position is the current branch@commit, starred for uncommitted content.
func (g sandboxGitState) position() string {
	if !g.Known || (g.Branch == "" && g.Commit == "") {
		return ""
	}
	out := g.Branch + "@" + shortCommit(g.Commit)
	if !g.Clean {
		out += "*"
	}
	return out
}

// diffColumn is the diff stat as a table cell: what the sandbox holds against
// the commit it was spawned at, in the launcher's spelling. "-" when no stat
// was reported, empty when one was and nothing has changed — the CHANGES
// column already carries that answer as a word.
func (g sandboxGitState) diffColumn() string {
	if !g.DiffKnown {
		return "-"
	}
	if g.DiffFiles == 0 {
		return ""
	}
	return fmt.Sprintf("+%d -%d", g.DiffAdded, g.DiffDeleted)
}

// sandboxGitStatus reads the reported git state for the sandbox's primary
// source. The primary source is what a row is about — a sandbox with several
// is rare, and a row cannot show a column per source — which is the same call
// the launcher's diffstat already makes. The branch and commit are the box's
// own words, escaped here so every printer of them (the GIT column, the
// single-box view, the console's row) gets terminal-safe text.
func sandboxGitStatus(sb apimodel.Sandbox) sandboxGitState {
	source, ok := sb.Config.Source.Get()
	if !ok {
		return sandboxGitState{}
	}
	slug := strings.TrimSpace(source.Slug.Or(""))
	status, ok := agentGitSourceStatus(sb, slug)
	if !ok {
		return sandboxGitState{}
	}
	state := sandboxGitState{
		Known:      true,
		Branch:     terminalSafe(strings.TrimSpace(status.Branch.Or(""))),
		Commit:     terminalSafe(strings.TrimSpace(status.HeadCommit.Or(""))),
		Clean:      status.Clean,
		ObservedAt: status.ObservedAt,

		UninitializedSubmodules: len(status.UninitializedSubmodules),
	}
	if strings.TrimSpace(status.DiffBase.Or("")) != "" {
		state.DiffKnown = true
		state.DiffFiles = int(status.DiffFiles.Or(0))
		state.DiffAdded = int(status.DiffAdded.Or(0))
		state.DiffDeleted = int(status.DiffDeleted.Or(0))
	}
	return state
}

// agentGitSourceStatus picks slug's entry out of the agent-status payload. The
// payload is stored as the sandbox-agent sent it — an opaque map to the API —
// so the sources are decoded here into the schema type they were sent as. An
// entry that reports an observation error carries no state worth a row.
func agentGitSourceStatus(sb apimodel.Sandbox, slug string) (sandboxapi.SandboxAgentGitSourceStatus, bool) {
	agentStatus, ok := sb.Runtime.AgentStatus.Get()
	if !ok {
		return sandboxapi.SandboxAgentGitSourceStatus{}, false
	}
	raw, ok := agentStatus["sources"]
	if !ok {
		return sandboxapi.SandboxAgentGitSourceStatus{}, false
	}
	var sources []sandboxapi.SandboxAgentGitSourceStatus
	if err := json.Unmarshal(raw, &sources); err != nil {
		return sandboxapi.SandboxAgentGitSourceStatus{}, false
	}
	for _, source := range sources {
		if source.Slug != slug {
			continue
		}
		if strings.TrimSpace(source.Error.Or("")) != "" {
			return sandboxapi.SandboxAgentGitSourceStatus{}, false
		}
		return source, true
	}
	return sandboxapi.SandboxAgentGitSourceStatus{}, false
}

// sandboxSpawnCommit is the commit the primary source was cut from.
func sandboxSpawnCommit(sb apimodel.Sandbox) string {
	source, ok := sb.Config.Source.Get()
	if !ok {
		return ""
	}
	return sourceCheckoutCommit(source)
}

// sourceCheckoutCommit is the commit a source was cloned at, recorded on the
// sandbox at create. It is the sandbox's own starting point — including work
// carried in from a dirty local workspace, which arrives as uncommitted changes
// on top of exactly this commit.
func sourceCheckoutCommit(source apimodel.GitSource) string {
	checkout, ok := source.Checkout.Get()
	if !ok {
		return ""
	}
	return strings.TrimSpace(checkout.Commit.Or(""))
}

// sourceSnapshotRef is the ref holding the uncommitted work the sandbox was
// handed at create, for a source created from a dirty local workspace. Empty
// when the workspace was clean, which is when there is nothing to carry.
func sourceSnapshotRef(source apimodel.GitSource) string {
	workspace, ok := source.Workspace.Get()
	if !ok {
		return ""
	}
	if mode, ok := workspace.Mode.Get(); !ok || string(mode) != "dirty" {
		return ""
	}
	return strings.TrimSpace(workspace.SnapshotRef.Or(""))
}
