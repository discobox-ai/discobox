package cli

import (
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentsummary"
)

// summaryRow is sb as a summary listing serves it: no agent report, its
// summary in its place.
func summaryRow(t *testing.T, sb apimodel.Sandbox) apimodel.Sandbox {
	t.Helper()
	summary, ok := agentsummary.Derive(sb)
	sb.Runtime.AgentStatus.Reset()
	sb.Runtime.AgentStatusObservedAt.Reset()
	if ok {
		sb.Runtime.AgentSummary.SetTo(summary)
	}
	return sb
}

// A summary row reads as its full row does in everything a row shows of the
// report across the project: the program's state and kind, the primary
// source's Git state and diff, a final provisioning failure, and the harness
// change candidate. What only the full report holds — the program's text,
// the title, ports, the provisioning text — is the focused box's detail.
func TestASummaryRowReadsAsItsFullRow(t *testing.T) {
	full := gitStateSandbox(t, spawnSHA, "")
	full.Runtime.RuntimeState = apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateRunning)
	full.Runtime.DisplayState = apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateRunning)
	full.Runtime.AgentStatus = apiclientgen.NewOptNilSandboxRuntimeAgentStatus(apiclientgen.SandboxRuntimeAgentStatus{
		"sessions": []byte(`[{"primary":true,"title":"the title","programStatus":{"state":"blocked","kind":"question","msg":"which one?"}}]`),
		"sources": []byte(`[{"slug":"code","target":"/workspace","clean":false,"branch":"main","headCommit":"` + headSHA + `",` +
			`"diffBase":"` + spawnSHA + `","diffFiles":1,"diffAdded":3,"diffDeleted":2,"observedAt":"2026-08-12T00:00:00Z"}]`),
		"provision":              []byte(`{"state":"failed","error":"no disk"}`),
		"harnessConfigCandidate": []byte(`"cand"`),
		"ports":                  []byte(`[{"port":8080,"addresses":["0.0.0.0"],"protocol":"tcp","firstSeenAt":"2026-08-12T00:00:00Z"}]`),
	})
	summary := summaryRow(t, full)

	fullRow, summaryRow := toTUISandbox(full, ""), toTUISandbox(summary, "")
	if fullRow.Agent.State != summaryRow.Agent.State || fullRow.Agent.Kind != summaryRow.Agent.Kind || summaryRow.Agent.State != "blocked" {
		t.Errorf("agent: full %+v, summary %+v", fullRow.Agent, summaryRow.Agent)
	}
	if fullRow.Git != summaryRow.Git || !summaryRow.Git.Known || !summaryRow.Git.Dirty {
		t.Errorf("git: full %+v, summary %+v", fullRow.Git, summaryRow.Git)
	}
	if fullRow.Diff != summaryRow.Diff || !summaryRow.Diff.Known || summaryRow.Diff.Added != 3 {
		t.Errorf("diff: full %+v, summary %+v", fullRow.Diff, summaryRow.Diff)
	}
	if !fullRow.ProvisionFailed || !summaryRow.ProvisionFailed {
		t.Errorf("provisionFailed: full %v, summary %v", fullRow.ProvisionFailed, summaryRow.ProvisionFailed)
	}
	if fullRow.HarnessConfigCandidate != "cand" || summaryRow.HarnessConfigCandidate != "cand" {
		t.Errorf("candidate: full %q, summary %q", fullRow.HarnessConfigCandidate, summaryRow.HarnessConfigCandidate)
	}
	if got, want := programStatusColumn(summary), programStatusColumn(full); got != want {
		t.Errorf("AGENT column: summary %q, full %q", got, want)
	}
	if got, want := sandboxGitStatus(summary).changes(spawnSHA), sandboxGitStatus(full).changes(spawnSHA); got != want {
		t.Errorf("CHANGES: summary %q, full %q", got, want)
	}

	if summaryRow.Agent.Msg != "" || len(summaryRow.Ports) != 0 || summaryRow.Provisioning != "" {
		t.Errorf("summary row = %+v, want no detail", summaryRow)
	}
	if fullRow.Agent.Msg == "" || len(fullRow.Ports) == 0 || fullRow.Provisioning == "" {
		t.Errorf("full row = %+v, want its detail", fullRow)
	}
}

// A summary row's program state is held to the states this client knows, as
// a posted one is: a newer server's state reads as none.
func TestASummaryRowsUnknownProgramStateIsNone(t *testing.T) {
	var sb apimodel.Sandbox
	sb.Runtime.RuntimeState = apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateRunning)
	sb.Runtime.AgentSummary = apiclientgen.NewOptSandboxAgentSummary(apimodel.SandboxAgentSummary{
		Program: apiclientgen.NewOptSandboxAgentSummaryProgram(apimodel.SandboxAgentSummaryProgram{State: "pondering"}),
	})
	if status, ok := sandboxProgramStatus(sb); ok {
		t.Fatalf("sandboxProgramStatus() = %+v, want none", status)
	}
}
