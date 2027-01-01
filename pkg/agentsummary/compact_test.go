package agentsummary

import (
	"encoding/json"
	"testing"
	"time"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

func summaryJSON(t *testing.T, sb apimodel.Sandbox) map[string]json.RawMessage {
	t.Helper()
	if sb.Runtime.AgentStatus.IsSet() || sb.Runtime.AgentStatusObservedAt.IsSet() {
		t.Fatalf("a compact row still has its report: %+v", sb.Runtime.AgentStatus)
	}
	encoded, err := json.Marshal(&sb.Runtime.AgentSummary.Value)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

// A compact row has the summary a summary listing has, and the two parts that
// `discobox ls` also prints: the newest primary terminal, and the provisioning
// that is not finished.
func TestCompactSummarizesTheReport(t *testing.T) {
	sb := reported(t, apigen.SandboxRuntimeRuntimeStateRunning, map[string]string{
		"sessions": `[{"primary":true,"terminalId":"old","execStatus":"running","startedAt":"2026-12-02T01:00:00Z"},` +
			`{"primary":true,"terminalId":"new","execStatus":"lost","startedAt":"2026-12-02T02:00:00.7Z","newerField":1},` +
			`{"primary":false,"terminalId":"other","startedAt":"2026-12-02T03:00:00Z"}]`,
		"provision": `{"state":"failed","ready":true,"updatedAt":"2026-12-02T01:00:00Z","run":4,"features":{` +
			`"core":{"state":"ready","version":"1"},"bun":{"state":"off"},` +
			`"go":{"state":"failed","error":"no disk","log":"/var/log/go","step":"install"}}}`,
		"resources": `{"processes":[{"command":"make"}]}`,
		"ports":     `[{"port":8080}]`,
	})
	sb.Runtime.AgentStatusObservedAt.SetTo(time.Now())
	Compact(&sb)
	if at := sb.Runtime.AgentSummary.Value.Primary.Value.StartedAt.Value; at.Nanosecond() != 0 {
		t.Errorf("primary started at %v, want it to the second, as the API sends it", at)
	}
	fields := summaryJSON(t, sb)
	for key, want := range map[string]string{
		"primary":         `{"terminalId":"new","execStatus":"lost","startedAt":"2026-12-02T02:00:00Z"}`,
		"provisionFailed": `true`,
	} {
		if got := string(fields[key]); got != want {
			t.Errorf("%s = %s, want %s", key, got, want)
		}
	}
	var provision struct {
		State    string                       `json:"state"`
		Features map[string]map[string]string `json:"features"`
	}
	if err := json.Unmarshal(fields["provision"], &provision); err != nil {
		t.Fatal(err)
	}
	if goFeature := provision.Features["go"]; provision.State != "failed" || len(provision.Features) != 1 || len(goFeature) != 2 || goFeature["error"] != "no disk" {
		t.Errorf("provision = %s, want the failed feature alone, with its state and error", fields["provision"])
	}
}

// Nothing is said of provisioning that has finished, or of a box that is not
// running. The primary terminal is said of both, since an out-of-memory kill
// names it after the box has stopped.
func TestCompactLeavesOutSettledProvisioning(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     apigen.SandboxRuntimeRuntimeState
		provision string
	}{
		{"ready", apigen.SandboxRuntimeRuntimeStateRunning, `{"state":"ready","ready":true,"features":{"go":{"state":"ready"},"bun":{"state":"off"}}}`},
		{"stopped", apigen.SandboxRuntimeRuntimeStateStopped, `{"state":"failed","error":"no disk"}`},
		{"unreadable", apigen.SandboxRuntimeRuntimeStateRunning, `"later"`},
	} {
		sb := reported(t, tc.state, map[string]string{"sessions": blockedSession, "provision": tc.provision})
		Compact(&sb)
		if fields := summaryJSON(t, sb); fields["provision"] != nil || fields["primary"] == nil {
			t.Errorf("%s: summary = %s, want the primary terminal and no provisioning", tc.name, fields)
		}
	}
}

// The rest of a compact row: an upgrade is only whether there is one, and
// usage keeps its totals. A row with a summary already keeps that summary, and
// one with no report is given none.
func TestCompactTrimsUpgradeAndUsage(t *testing.T) {
	var sb apimodel.Sandbox
	sb.Runtime.AgentSummary.SetTo(apimodel.SandboxAgentSummary{ProvisionFailed: apigen.NewOptBool(true)})
	sb.Runtime.Upgrade.SetTo(apimodel.SandboxUpgrade{Available: true, TargetBundleDigest: apigen.NewOptString("sha256:1")})
	sb.Usage.SetTo(apimodel.SandboxModelUsage{
		Models: []apimodel.ModelTokenCounts{{Model: "m"}}, Total: apimodel.TokenTotals{InputTokens: 7}, PlanSecretIds: []string{"s"},
		Task: apigen.NewOptSandboxTaskUsage(apimodel.SandboxTaskUsage{Models: []apimodel.ModelTokenCounts{{Model: "m"}}, Total: apimodel.TokenTotals{InputTokens: 3}}),
	})
	Compact(&sb)
	if got := sb.Runtime.Upgrade.Value; got != (apimodel.SandboxUpgrade{Available: true}) {
		t.Errorf("upgrade = %+v, want available alone", got)
	}
	if got := sb.Usage.Value; got.Models != nil || got.Total.InputTokens != 7 || len(got.PlanSecretIds) != 1 {
		t.Errorf("usage = %+v, want its totals and logins, and no models", got)
	}
	if got := sb.Usage.Value.Task.Value; got.Models != nil || got.Total.InputTokens != 3 {
		t.Errorf("usage.task = %+v, want its total and no models", got)
	}
	if got := sb.Runtime.AgentSummary.Value; !got.ProvisionFailed.Value || got.Primary.IsSet() {
		t.Errorf("summary = %+v, want it unchanged", got)
	}
	var none apimodel.Sandbox
	Compact(&none)
	if none.Runtime.AgentSummary.IsSet() || none.Runtime.Upgrade.IsSet() || none.Usage.IsSet() {
		t.Errorf("a row with nothing to trim was given something: %+v", none)
	}
}
