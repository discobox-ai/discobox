package agentsummary

import (
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// reported is a sandbox whose primary source is "code", in runtimeState
// (empty for one no pool has reported on), carrying report as its agent's.
func reported(t *testing.T, runtimeState apigen.SandboxRuntimeRuntimeState, report map[string]string) apimodel.Sandbox {
	t.Helper()
	var sb apimodel.Sandbox
	sb.Config.Source = apigen.NewOptGitSource(apimodel.GitSource{Slug: apigen.NewOptString("code")})
	if runtimeState != "" {
		sb.Runtime.RuntimeState = apigen.NewOptSandboxRuntimeRuntimeState(runtimeState)
		sb.Runtime.DisplayState = apigen.NewOptSandboxRuntimeDisplayState(apigen.SandboxRuntimeDisplayState(runtimeState))
	}
	if report != nil {
		status := apigen.SandboxRuntimeAgentStatus{}
		for k, v := range report {
			status[k] = []byte(v)
		}
		sb.Runtime.AgentStatus = apigen.NewOptNilSandboxRuntimeAgentStatus(status)
	}
	return sb
}

func encoded(t *testing.T, summary apimodel.SandboxAgentSummary, ok bool) string {
	t.Helper()
	if !ok {
		return "none"
	}
	out, err := summary.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

const (
	blockedSession = `[{"primary":false,"startedAt":"2026-01-01T00:00:03Z","programStatus":{"state":"working"}},` +
		`{"primary":true,"startedAt":"2026-01-01T00:00:01Z","programStatus":{"state":"idle"}},` +
		`{"primary":true,"startedAt":"2026-01-01T00:00:02Z","title":"t","programStatus":{"state":"blocked","kind":"permission","msg":"may I?","progress":40}}]`
	gitSources = `[{"slug":"other","target":"/o","clean":false,"observedAt":"2026-01-01T00:00:00Z"},` +
		`{"slug":"code","target":"/workspace","clean":true,"branch":" main ","headCommit":"abc","diffBase":"base","diffFiles":2,"diffAdded":5,"diffDeleted":1,` +
		`"uninitializedSubmodules":[{"path":"vendor/x","reason":"not_checked_out"}],"observedAt":"2026-01-01T00:00:00Z"}]`
)

func TestDerive(t *testing.T) {
	running, stopped := apigen.SandboxRuntimeRuntimeStateRunning, apigen.SandboxRuntimeRuntimeStateStopped
	cases := []struct {
		name string
		sb   apimodel.Sandbox
		want string
	}{
		{"no report", reported(t, running, nil), "none"},
		{
			name: "a field a newer agent adds does not blank the observation",
			sb:   reported(t, running, map[string]string{"sources": `[{"slug":"code","target":"/w","clean":true,"branch":"b","observedAt":"2026-01-01T00:00:00Z","lfsObjects":3}]`}),
			want: `{"git":{"branch":"b","clean":true}}`,
		},
		{"an empty report", reported(t, running, map[string]string{}), `{}`},
		{
			name: "the primary session's state and kind, none of its text",
			sb:   reported(t, running, map[string]string{"sessions": blockedSession}),
			want: `{"program":{"state":"blocked","kind":"permission"}}`,
		},
		{
			name: "a stopped box's program says nothing of now",
			sb:   reported(t, stopped, map[string]string{"sessions": blockedSession}),
			want: `{}`,
		},
		{
			name: "a state this protocol does not define is none",
			sb:   reported(t, running, map[string]string{"sessions": `[{"primary":true,"programStatus":{"state":"pondering"}}]`}),
			want: `{}`,
		},
		{
			name: "the primary source's position and diff, whatever the box's state",
			sb:   reported(t, stopped, map[string]string{"sources": gitSources}),
			want: `{"git":{"branch":"main","headCommit":"abc","clean":true,"submodulesMissing":true,"diff":{"files":2,"added":5,"deleted":1}}}`,
		},
		{
			name: "a diff with no base is unknown, and a known empty one is zero",
			sb:   reported(t, running, map[string]string{"sources": `[{"slug":"code","target":"/w","clean":true,"diffFiles":3,"observedAt":"2026-01-01T00:00:00Z"}]`}),
			want: `{"git":{"clean":true}}`,
		},
		{
			name: "a known empty diff",
			sb:   reported(t, running, map[string]string{"sources": `[{"slug":"code","target":"/w","clean":true,"diffBase":"b","observedAt":"2026-01-01T00:00:00Z"}]`}),
			want: `{"git":{"clean":true,"diff":{"files":0,"added":0,"deleted":0}}}`,
		},
		{
			name: "a failed observation has no position",
			sb:   reported(t, running, map[string]string{"sources": `[{"slug":"code","target":"/w","clean":true,"error":"git failed","observedAt":"2026-01-01T00:00:00Z"}]`}),
			want: `{}`,
		},
		{
			name: "an unreadable observation is left out, and the rest kept",
			sb:   reported(t, running, map[string]string{"sources": `{"not":"a list"}`, "provision": `{"state":"failed","ready":false,"error":"boom"}`}),
			want: `{"provisionFailed":true}`,
		},
		{
			name: "provisioning that failed for good",
			sb:   reported(t, running, map[string]string{"provision": `{"state":"failed","ready":false,"error":"boom"}`}),
			want: `{"provisionFailed":true}`,
		},
		{
			name: "a failure being retried is not final",
			sb:   reported(t, running, map[string]string{"provision": `{"state":"failed","error":"boom","retry":{"attempt":1,"at":"2026-01-01T00:00:00Z"}}`}),
			want: `{}`,
		},
		{
			name: "a stopped box's provisioning says nothing of now",
			sb:   reported(t, stopped, map[string]string{"provision": `{"state":"failed","error":"boom"}`}),
			want: `{}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			summary, ok := Derive(tc.sb)
			if got := encoded(t, summary, ok); got != tc.want {
				t.Fatalf("Derive() = %s, want %s", got, tc.want)
			}
		})
	}
}

// A degraded box's program is not reported, as the event stream does not
// report it.
func TestDeriveLeavesADegradedBoxsProgramOut(t *testing.T) {
	sb := reported(t, apigen.SandboxRuntimeRuntimeStateRunning, map[string]string{"sessions": blockedSession})
	sb.Runtime.DisplayState = apigen.NewOptSandboxRuntimeDisplayState(apigen.SandboxRuntimeDisplayStateDegraded)
	if summary, ok := Derive(sb); !ok || summary.Program.Set {
		t.Fatalf("Derive() = %+v, want an empty summary", summary)
	}
}

// Of reads a summary row's served summary, and summarizes a full row.
func TestOfPrefersTheServedSummary(t *testing.T) {
	full := reported(t, apigen.SandboxRuntimeRuntimeStateRunning, map[string]string{"provision": `{"state":"failed","ready":false,"error":"boom"}`, "harnessConfigCandidate": `"from an older agent"`})
	if summary, ok := Of(full); !ok || !summary.ProvisionFailed.Or(false) {
		t.Fatalf("Of(full) = %+v, %v", summary, ok)
	}
	var row apimodel.Sandbox
	row.Runtime.AgentSummary = apigen.NewOptSandboxAgentSummary(apimodel.SandboxAgentSummary{ProvisionFailed: apigen.NewOptBool(true)})
	if summary, ok := Of(row); !ok || !summary.ProvisionFailed.Or(false) {
		t.Fatalf("Of(summary row) = %+v, %v", summary, ok)
	}
}
