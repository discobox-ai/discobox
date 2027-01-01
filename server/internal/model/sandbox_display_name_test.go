package model

import "testing"

// reportedSandbox is a sandbox with the last status its agent reported. The
// facts are read out of the status as the store reads them, whenever the name
// is asked for.
type reportedSandbox struct {
	*Sandbox
	report SandboxAgentReport
}

func (r reportedSandbox) DisplayName() string {
	r.AgentFacts = SandboxAgentFactsOf(r.report.Status, r.GivenName() != "")
	return r.Sandbox.DisplayName(r.report)
}

// titledSandbox builds a running sandbox named "generated-name" whose agent
// status carries the given sessions payload, empty for no report at all.
func titledSandbox(sessions string) reportedSandbox {
	sandbox := reportedSandbox{Sandbox: &Sandbox{ID: "sbx_abc12345000000p3", ProjectID: "p1", CreatedByUserID: "u1", Name: "generated-name", RuntimeState: SandboxRuntimeStateRunning}}
	if sessions != "" {
		sandbox.report.Status = []byte(`{"sources":[],"observedAt":"2026-08-12T00:00:00Z","sessions":` + sessions + `}`)
	}
	return sandbox
}

func TestSandboxDisplayNameRule(t *testing.T) {
	cases := []struct {
		name     string
		sessions string
		want     string
	}{
		{
			name: "no report yet",
			want: "generated-name",
		},
		{
			// Written by an older sandbox-agent, which reported a derived
			// harness "state" this server no longer knows. Rows like this are
			// already in every live database and a stopped sandbox's row is
			// never rewritten, so an unknown field must not cost the title.
			name:     "primary titled itself (agent-status row from an older agent)",
			sessions: `[{"terminalId":"exc_1","primary":true,"title":"fix the reaper","state":"running","lastEvent":"Stop","attacherCount":0,"execStatus":"running"}]`,
			want:     "fix the reaper",
		},
		{
			name:     "primary titled itself",
			sessions: `[{"terminalId":"exc_1","primary":true,"title":"fix the reaper","attacherCount":0,"execStatus":"running"}]`,
			want:     "fix the reaper",
		},
		{
			name:     "primary never titled itself",
			sessions: `[{"terminalId":"exc_1","primary":true,"state":"running","attacherCount":0,"execStatus":"running"}]`,
			want:     "generated-name",
		},
		{
			// A shell's title is not the sandbox's name; only the primary's is.
			name:     "only a non-primary titled itself",
			sessions: `[{"terminalId":"exc_2","primary":false,"title":"vim","state":"running","attacherCount":0,"execStatus":"running"}]`,
			want:     "generated-name",
		},
		{
			// Sessions live and ended alike are on the record; the newest
			// primary is the one whose title the user last saw.
			name: "newest primary wins",
			sessions: `[
				{"terminalId":"exc_old","primary":true,"title":"old work","startedAt":"2026-08-10T00:00:00Z","state":"exited","attacherCount":0,"execStatus":"exited"},
				{"terminalId":"exc_new","primary":true,"title":"new work","startedAt":"2026-08-12T00:00:00Z","state":"running","attacherCount":0,"execStatus":"running"}]`,
			want: "new work",
		},
		{
			// A harness that reports over OSC 7501 says what it is doing in
			// its msg, which follows the window title rather than hiding it.
			name:     "primary reported a msg",
			sessions: `[{"terminalId":"exc_1","primary":true,"title":"Claude Code","programStatus":{"app":"claude-code","state":"working","msg":"fix the reaper","reportedAt":"2026-08-12T00:00:00Z"},"attacherCount":0,"execStatus":"running"}]`,
			want:     "Claude Code: fix the reaper",
		},
		{
			name:     "primary reported a status with no msg",
			sessions: `[{"terminalId":"exc_1","primary":true,"title":"Claude Code","programStatus":{"app":"claude-code","state":"idle","reportedAt":"2026-08-12T00:00:00Z"},"attacherCount":0,"execStatus":"running"}]`,
			want:     "Claude Code",
		},
		{
			// The msg is a program's text: what a terminal would act on is
			// not part of a name.
			name:     "msg is made displayable",
			sessions: `[{"terminalId":"exc_1","primary":true,"programStatus":{"state":"working","msg":"fix\u0007 the\u202e reaper"},"attacherCount":0,"execStatus":"running"}]`,
			want:     "generated-name: fix the reaper",
		},
		{
			name: "newest primary's msg wins over an older one's",
			sessions: `[
				{"terminalId":"exc_old","primary":true,"programStatus":{"state":"idle","msg":"old work"},"startedAt":"2026-08-10T00:00:00Z","attacherCount":0,"execStatus":"exited"},
				{"terminalId":"exc_new","primary":true,"title":"new work","startedAt":"2026-08-12T00:00:00Z","attacherCount":0,"execStatus":"running"}]`,
			want: "new work",
		},
		{
			name:     "blank title is no title",
			sessions: `[{"terminalId":"exc_1","primary":true,"title":"   ","state":"running","attacherCount":0,"execStatus":"running"}]`,
			want:     "generated-name",
		},
		{
			name:     "unreadable report falls back to the configured name",
			sessions: `"not an array"`,
			want:     "generated-name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := titledSandbox(tc.sessions).DisplayName(); got != tc.want {
				t.Fatalf("display name = %q, want %q", got, tc.want)
			}
		})
	}
}

// A sandbox with no name of its own is still identifiable: the ID is the last
// fallback, so a listing never shows a blank cell.
func TestSandboxDisplayNameFallsBackToID(t *testing.T) {
	sandbox := titledSandbox("")
	sandbox.Name = ""
	if got := sandbox.DisplayName(); got != sandbox.ID {
		t.Fatalf("display name = %q, want the sandbox ID %q", got, sandbox.ID)
	}
}

// A name set in the sandbox's meta replaces the title its harness wrote
// (ADR 26-10-12-026 §3, ADR 26-10-31-618): it is what a person or the agent
// chose to call the sandbox. It is reported in meta, and the configured name is
// left alone.
func TestSandboxDisplayNamePrefersTheMetaName(t *testing.T) {
	sandbox := titledSandbox(`[{"terminalId":"exc_1","primary":true,"title":"Commit files","attacherCount":0,"execStatus":"running"}]`)
	name := "  Daily GH Check In "
	sandbox.MetaName = &name
	if got := sandbox.DisplayName(); got != "Daily GH Check In" {
		t.Fatalf("display name = %q, want the name the sandbox was given in the title's place", got)
	}

	// What the program reports as its msg follows the name it was given.
	sandbox.report.Status = []byte(`{"sessions":[{"terminalId":"exc_1","primary":true,"title":"Reaper cleanup","programStatus":{"app":"claude-code","state":"working","msg":"Commit files"},"attacherCount":0,"execStatus":"running"}]}`)
	if got := sandbox.DisplayName(); got != "Daily GH Check In: Commit files" {
		t.Fatalf("display name with a msg = %q, want the name then the msg", got)
	}

	// A stopped box's row keeps the last status its agent posted; nothing is
	// doing what it says, so the name stands alone again.
	sandbox.RuntimeState = SandboxRuntimeStateStopped
	if got := sandbox.DisplayName(); got != "Daily GH Check In" {
		t.Fatalf("display name of a stopped box = %q, want the name alone", got)
	}
	sandbox.RuntimeState = SandboxRuntimeStateRunning

	// Cleared, the title takes the name's place, and the msg follows it.
	blank := " "
	sandbox.MetaName = &blank
	if got := sandbox.DisplayName(); got != "Reaper cleanup: Commit files" {
		t.Fatalf("display name with no name set = %q, want the title then the msg", got)
	}

	// Idle, the program reports no msg: the title says what the session is.
	sandbox.report.Status = []byte(`{"sessions":[{"terminalId":"exc_1","primary":true,"title":"Reaper cleanup","programStatus":{"app":"claude-code","state":"idle"},"attacherCount":0,"execStatus":"running"}]}`)
	sandbox.MetaName = &name
	if got := sandbox.DisplayName(); got != "Daily GH Check In" {
		t.Fatalf("display name of an idle box = %q, want the name alone", got)
	}
	sandbox.MetaName = &blank

	// With no msg either, the title does.
	sandbox.report.Status = []byte(`{"sessions":[{"terminalId":"exc_1","primary":true,"title":"Commit files","attacherCount":0,"execStatus":"running"}]}`)
	if got := sandbox.DisplayName(); got != "Commit files" {
		t.Fatalf("display name with no name set = %q, want the title", got)
	}
}
