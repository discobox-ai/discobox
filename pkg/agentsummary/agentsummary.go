// Package agentsummary derives the row observations a sandbox listing serves
// in place of a sandbox's agent report (ADR 26-12-07-683 §1): the primary
// program's state, the primary source's Git position, whether provisioning
// failed for good, and the harness config change candidate.
//
// The server serves it for a summary listing, and the CLI derives it the same
// way from a full row, so a row reads the same whichever view, or whichever
// server's version, it came from.
package agentsummary

import (
	"encoding/json"
	"strings"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// Of is the summary of sb's agent report as sb carries it: its served summary
// when the row is a summary row, otherwise the one derived from its full
// report. It reports false when the row has no report.
func Of(sb apimodel.Sandbox) (apimodel.SandboxAgentSummary, bool) {
	if summary, ok := sb.Runtime.AgentSummary.Get(); ok {
		return summary, true
	}
	return Derive(sb)
}

// Derive summarizes sb's full agent report, runtime.agentStatus. It reports
// false when there is no report; a report with no readable observation is an
// empty summary, so a summary row says it had a report to read in detail.
//
// The program's state and the provisioning failure are a running sandbox's
// only: a stopped sandbox keeps the last report it posted, which says nothing
// of now. A degraded sandbox's program is not reported either, as the event
// stream does not report it.
func Derive(sb apimodel.Sandbox) (apimodel.SandboxAgentSummary, bool) {
	report, ok := sb.Runtime.AgentStatus.Get()
	if !ok {
		return apimodel.SandboxAgentSummary{}, false
	}
	var summary apimodel.SandboxAgentSummary
	running := sb.Runtime.RuntimeState.Or("") == apigen.SandboxRuntimeRuntimeStateRunning
	if running && sb.Runtime.DisplayState.Or("") != apigen.SandboxRuntimeDisplayStateDegraded {
		if program, ok := primaryProgram(report["sessions"]); ok {
			summary.Program.SetTo(program)
		}
	}
	if source, ok := sb.Config.Source.Get(); ok {
		if git, ok := primaryGit(report["sources"], strings.TrimSpace(source.Slug.Or(""))); ok {
			summary.Git.SetTo(git)
		}
	}
	if running && provisionFailed(report["provision"]) {
		summary.ProvisionFailed.SetTo(true)
	}
	var candidate string
	if json.Unmarshal(report["harnessConfigCandidate"], &candidate) == nil {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			summary.HarnessConfigCandidate.SetTo(candidate)
		}
	}
	return summary, true
}

// primaryProgram is the primary session's state and kind, read by the rule
// every reader of the sessions shares (programstatus.PrimaryPosted).
func primaryProgram(sessions []byte) (apimodel.SandboxAgentSummaryProgram, bool) {
	if len(sessions) == 0 {
		return apimodel.SandboxAgentSummaryProgram{}, false
	}
	status, ok := programstatus.PrimaryPosted(sessions)
	if !ok {
		return apimodel.SandboxAgentSummaryProgram{}, false
	}
	program := apimodel.SandboxAgentSummaryProgram{State: string(status.State)}
	if status.Kind != "" {
		program.Kind.SetTo(string(status.Kind))
	}
	return program, true
}

// postedSource is the part of a posted Git observation
// (SandboxAgentGitSourceStatus in the sandbox API) a summary reads. It is a
// local struct, not the generated type, because the generated type refuses a
// field it does not know: a field an agent newer than this code adds must
// not blank every row's Git.
type postedSource struct {
	Slug                    string            `json:"slug"`
	Clean                   bool              `json:"clean"`
	Branch                  string            `json:"branch"`
	HeadCommit              string            `json:"headCommit"`
	Error                   string            `json:"error"`
	DiffBase                string            `json:"diffBase"`
	DiffFiles               int64             `json:"diffFiles"`
	DiffAdded               int64             `json:"diffAdded"`
	DiffDeleted             int64             `json:"diffDeleted"`
	UninitializedSubmodules []json.RawMessage `json:"uninitializedSubmodules"`
}

// primaryGit is the Git observation of the source slug names, the sandbox's
// primary one. An observation that reports an error carries no position, and
// a diff with no base is unknown, not empty.
func primaryGit(sources []byte, slug string) (apimodel.SandboxAgentSummaryGit, bool) {
	if len(sources) == 0 {
		return apimodel.SandboxAgentSummaryGit{}, false
	}
	var posted []postedSource
	if json.Unmarshal(sources, &posted) != nil {
		return apimodel.SandboxAgentSummaryGit{}, false
	}
	for _, source := range posted {
		if source.Slug != slug {
			continue
		}
		if strings.TrimSpace(source.Error) != "" {
			return apimodel.SandboxAgentSummaryGit{}, false
		}
		git := apimodel.SandboxAgentSummaryGit{Clean: source.Clean}
		if branch := strings.TrimSpace(source.Branch); branch != "" {
			git.Branch.SetTo(branch)
		}
		if head := strings.TrimSpace(source.HeadCommit); head != "" {
			git.HeadCommit.SetTo(head)
		}
		if len(source.UninitializedSubmodules) > 0 {
			git.SubmodulesMissing.SetTo(true)
		}
		if strings.TrimSpace(source.DiffBase) != "" {
			git.Diff.SetTo(apimodel.SandboxAgentSummaryDiff{
				Files:   source.DiffFiles,
				Added:   source.DiffAdded,
				Deleted: source.DiffDeleted,
			})
		}
		return git, true
	}
	return apimodel.SandboxAgentSummaryGit{}, false
}

// provisionFailed is whether provisioning failed with no retry to come: the
// console's final failure, which a failure being retried is not.
func provisionFailed(provision []byte) bool {
	if len(provision) == 0 {
		return false
	}
	var status provisionspec.Status
	if json.Unmarshal(provision, &status) != nil {
		return false
	}
	return status.FailedForGood()
}
