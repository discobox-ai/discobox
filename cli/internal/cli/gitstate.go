package cli

import (
	"fmt"
	"strings"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentsummary"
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
	// Partial is a checkout that left submodules uninitialised, which git
	// reads as clean and the box lacks (ADR 26-12-01-215 §4).
	Partial bool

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
	case g.Partial:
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
//
// It is read from the row's agent summary, which a summary listing serves and
// a full row is summarized into (agentsummary.Of), so a row reads the same
// from either.
func sandboxGitStatus(sb apimodel.Sandbox) sandboxGitState {
	summary, ok := agentsummary.Of(sb)
	if !ok {
		return sandboxGitState{}
	}
	git, ok := summary.Git.Get()
	if !ok {
		return sandboxGitState{}
	}
	state := sandboxGitState{
		Known:   true,
		Branch:  terminalSafe(git.Branch.Or("")),
		Commit:  terminalSafe(git.HeadCommit.Or("")),
		Clean:   git.Clean,
		Partial: git.SubmodulesMissing.Or(false),
	}
	if diff, ok := git.Diff.Get(); ok {
		state.DiffKnown = true
		state.DiffFiles = int(diff.Files)
		state.DiffAdded = int(diff.Added)
		state.DiffDeleted = int(diff.Deleted)
	}
	return state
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
