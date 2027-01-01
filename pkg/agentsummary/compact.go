package agentsummary

import (
	"encoding/json"
	"time"

	"github.com/go-faster/jx"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// Compact leaves in sb what a compact listing's row has (ADR 27-01-01-612 §1):
// the agent report's summary in place of the report, whether an upgrade is
// available and nothing else of it, and the token totals without the counts by
// model. The server does it to every row of a compact listing. The CLI
// does it to the rows of a server older than compact, so both print the same.
//
// A row with a report gets the two parts of the summary that only a compact
// listing has, the primary terminal and the unfinished provisioning: they are
// what `discobox ls` prints that Derive does not hold. A row that a summary
// listing already summarized has no report, and keeps its summary as it is.
func Compact(sb *apimodel.Sandbox) {
	if summary, ok := Derive(*sb); ok {
		report := sb.Runtime.AgentStatus.Value
		if primary, ok := PrimaryTerminal(report["sessions"]); ok {
			summary.Primary.SetTo(primary)
		}
		if sb.Runtime.RuntimeState.Or("") == apigen.SandboxRuntimeRuntimeStateRunning {
			if left, ok := unfinishedProvision(report["provision"]); ok {
				summary.Provision.SetTo(left)
			}
		}
		sb.Runtime.AgentSummary.SetTo(summary)
		sb.Runtime.AgentStatus.Reset()
		sb.Runtime.AgentStatusObservedAt.Reset()
	}
	if upgrade, ok := sb.Runtime.Upgrade.Get(); ok {
		sb.Runtime.Upgrade.SetTo(apimodel.SandboxUpgrade{Available: upgrade.Available})
	}
	if usage, ok := sb.Usage.Get(); ok {
		usage.Models = nil
		if task, ok := usage.Task.Get(); ok {
			task.Models = nil
			usage.Task.SetTo(task)
		}
		sb.Usage.SetTo(usage)
	}
}

// PrimaryTerminal is the most recently started primary session among the
// sessions a report posts, live or ended, whatever its program reported. They
// are read through a local struct because the payload is whatever the box's
// agent sent, and the generated type could refuse it.
func PrimaryTerminal(sessions []byte) (apimodel.SandboxAgentSummaryPrimary, bool) {
	var posted []struct {
		TerminalID string    `json:"terminalId"`
		ExecStatus string    `json:"execStatus"`
		StartedAt  time.Time `json:"startedAt"`
		Primary    bool      `json:"primary"`
	}
	if len(sessions) == 0 || json.Unmarshal(sessions, &posted) != nil {
		return apimodel.SandboxAgentSummaryPrimary{}, false
	}
	found := -1
	for i, session := range posted {
		if session.Primary && (found < 0 || session.StartedAt.After(posted[found].StartedAt)) {
			found = i
		}
	}
	if found < 0 {
		return apimodel.SandboxAgentSummaryPrimary{}, false
	}
	var primary apimodel.SandboxAgentSummaryPrimary
	if id := posted[found].TerminalID; id != "" {
		primary.TerminalId.SetTo(id)
	}
	if status := posted[found].ExecStatus; status != "" {
		primary.ExecStatus.SetTo(status)
	}
	if at := posted[found].StartedAt; !at.IsZero() {
		// To the second, which is all the API sends of a time. An older
		// server's row, reduced in the CLI, then agrees with a newer one's
		// on whether a kill came after this start.
		primary.StartedAt.SetTo(at.Truncate(time.Second))
	}
	return primary, true
}

// unfinishedProvision is the part of a provisioning report that says what is
// still to come or went wrong: the report without its ready and switched-off
// features, and without what nobody reads of the others. It reports false when
// there is nothing to say.
func unfinishedProvision(provision []byte) (apigen.SandboxAgentSummaryProvision, bool) {
	var status provisionspec.Status
	if len(provision) == 0 || json.Unmarshal(provision, &status) != nil {
		return nil, false
	}
	left := provisionspec.Status{
		State: status.State, Ready: status.Ready, Error: status.Error,
		UpdatedAt: status.UpdatedAt, Retry: status.Retry,
		Features: map[string]provisionspec.FeatureStatus{},
	}
	for name, feature := range status.Features {
		if feature.State == provisionspec.StateReady || feature.State == provisionspec.StateOff {
			continue
		}
		left.Features[name] = provisionspec.FeatureStatus{State: feature.State, Error: feature.Error, Progress: feature.Progress}
	}
	if len(left.Features) == 0 && left.State != provisionspec.StateFailed {
		return nil, false
	}
	encoded, err := json.Marshal(left)
	if err != nil {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(encoded, &fields) != nil {
		return nil, false
	}
	// jx.Raw holds JSON as RawMessage does, but encoding/json cannot decode
	// into it.
	summary := make(apigen.SandboxAgentSummaryProvision, len(fields))
	for name, value := range fields {
		summary[name] = jx.Raw(value)
	}
	return summary, true
}
