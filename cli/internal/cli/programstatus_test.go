package cli

import (
	"testing"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/programstatus"
)

func programStatusSandbox(state apiclientgen.SandboxRuntimeRuntimeState, sessions string) apimodel.Sandbox {
	sb := apimodel.Sandbox{}
	sb.Runtime.RuntimeState = apiclientgen.NewOptSandboxRuntimeRuntimeState(state)
	// A running box with a latched error displays as error; its agent is
	// still there.
	sb.Runtime.DisplayState = apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateError)
	status := apiclientgen.SandboxRuntimeAgentStatus{"sessions": []byte(sessions)}
	sb.Runtime.AgentStatus = apiclientgen.NewOptNilSandboxRuntimeAgentStatus(status)
	return sb
}

// The column is the newest primary session's reported state, with what a
// blocked one is blocked on, and `-` for anything else.
func TestProgramStatusColumn(t *testing.T) {
	const running = apiclientgen.SandboxRuntimeRuntimeStateRunning
	for name, tc := range map[string]struct {
		state    apiclientgen.SandboxRuntimeRuntimeState
		sessions string
		want     string
	}{
		"blocked": {running, `[{"primary":true,"programStatus":{"state":"blocked","kind":"permission","reportedAt":"2026-10-16T00:00:00Z"}}]`, "blocked:permission"},
		// A box tagged as waiting whose agent ended its turn is posted blocked
		// with the tag as its kind (ADR 26-12-04-064).
		"blocked on a needs-input tag": {running, `[{"primary":true,"programStatus":{"state":"blocked","kind":"needs-input","reportedAt":"2026-12-04T00:00:00Z"}}]`, "blocked:needs-input"},
		"blocked on a blocked tag":     {running, `[{"primary":true,"programStatus":{"state":"blocked","kind":"blocked","reportedAt":"2026-12-04T00:00:00Z"}}]`, "blocked:blocked"},
		"working":                      {running, `[{"primary":true,"programStatus":{"state":"working","progress":40,"futureField":1,"reportedAt":"2026-10-16T00:00:00Z"}}]`, "working"},
		"newest primary wins": {running, `[
			{"primary":true,"startedAt":"2026-10-16T01:00:00Z","programStatus":{"state":"idle","reportedAt":"2026-10-16T00:00:00Z"}},
			{"primary":true,"startedAt":"2026-10-16T00:00:00Z","programStatus":{"state":"error","reportedAt":"2026-10-16T00:00:00Z"}}]`, "idle"},
		"not the primary":  {running, `[{"primary":false,"programStatus":{"state":"working","reportedAt":"2026-10-16T00:00:00Z"}}]`, "-"},
		"nothing reported": {running, `[{"primary":true}]`, "-"},
		"unknown state":    {running, `[{"primary":true,"programStatus":{"state":"sleeping","reportedAt":"2026-10-16T00:00:00Z"}}]`, "-"},
		// A stopped box keeps the last status it posted; nothing is working in it.
		"stopped": {apiclientgen.SandboxRuntimeRuntimeStateStopped, `[{"primary":true,"programStatus":{"state":"working","reportedAt":"2026-10-16T00:00:00Z"}}]`, "-"},
	} {
		if got := programStatusColumn(programStatusSandbox(tc.state, tc.sessions)); got != tc.want {
			t.Errorf("%s: column = %q, want %q", name, got, tc.want)
		}
	}
}

// The program's text never reaches a terminal with a control sequence or a
// bidirectional override in it.
func TestSandboxProgramStatusMakesTextDisplayable(t *testing.T) {
	sb := programStatusSandbox(apiclientgen.SandboxRuntimeRuntimeStateRunning,
		`[{"primary":true,"programStatus":{"state":"blocked","msg":"Run \u202erm\u001b[2J?","reportedAt":"2026-10-16T00:00:00Z"}}]`)
	status, ok := sandboxProgramStatus(sb)
	if !ok || status.State != programstatus.Blocked || status.Msg != "Run rm[2J?" {
		t.Fatalf("status = %+v, %v", status, ok)
	}
}

// A running box whose primary terminal has ended — killed with its unit by the
// out-of-memory killer, say — must not read as a box with nothing to report.
func TestProgramStatusColumnSaysThePrimaryTerminalEnded(t *testing.T) {
	const running = apiclientgen.SandboxRuntimeRuntimeStateRunning
	for _, execStatus := range []string{"lost", "failed", "exited"} {
		sessions := `[{"primary":true,"execStatus":"` + execStatus + `"}]`
		if got := programStatusColumn(programStatusSandbox(running, sessions)); got == "-" {
			t.Errorf("primary terminal %s: column = %q, want it to say the terminal ended", execStatus, got)
		}
	}
}

// A primary terminal that ended after an out-of-memory kill in it, during its
// current run, reads as killed; a kill in another terminal, or in an earlier
// run of this one, does not.
func TestProgramStatusColumnSaysThePrimaryWasOOMKilled(t *testing.T) {
	const running = apiclientgen.SandboxRuntimeRuntimeStateRunning
	sessions := `[{"primary":true,"terminalId":"ex_p","execStatus":"exited","startedAt":"2026-12-02T10:00:00Z"}]`
	for name, tc := range map[string]struct {
		terminal string
		at       time.Time
		want     string
	}{
		"in it":                 {"ex_p", time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC), "oom-killed"},
		"in another terminal":   {"ex_o", time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC), "exited"},
		"before this run of it": {"ex_p", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), "exited"},
	} {
		sb := programStatusSandbox(running, sessions)
		sb.Runtime.OomKill = apiclientgen.NewOptSandboxOOMKill(apiclientgen.SandboxOOMKill{At: tc.at, Count: 1, TerminalId: apiclientgen.NewOptString(tc.terminal)})
		if got := programStatusColumn(sb); got != tc.want {
			t.Errorf("%s: column = %q, want %q", name, got, tc.want)
		}
	}
	// A stopped box says nothing of now.
	if got := programStatusColumn(programStatusSandbox(apiclientgen.SandboxRuntimeRuntimeStateStopped, sessions)); got != "-" {
		t.Errorf("stopped: column = %q, want -", got)
	}
}

// ERROR says the last out-of-memory kill, with what could be attributed of
// it, and says nothing a person can act on first: a reconcile failure, or a
// feature's provisioning, keeps the column.
func TestSandboxOOMKillSentence(t *testing.T) {
	const running = apiclientgen.SandboxRuntimeRuntimeStateRunning
	sessions := `[{"primary":true,"terminalId":"ex_p","execStatus":"running","startedAt":"2026-12-02T10:00:00Z"}]`
	at := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		kill apiclientgen.SandboxOOMKill
		want string
	}{
		"nothing attributed": {apiclientgen.SandboxOOMKill{At: at, Count: 1}, "out of memory: a process was killed"},
		"in the primary, the box's own memory": {apiclientgen.SandboxOOMKill{At: at, Count: 1,
			Command: apiclientgen.NewOptString("node"), TerminalId: apiclientgen.NewOptString("ex_p"),
			Limit: apiclientgen.NewOptSandboxOOMKillLimit(apiclientgen.SandboxOOMKillLimitBox), LimitBytes: apiclientgen.NewOptInt64(2 << 30)},
			"out of memory: killed node in the primary terminal (the box's 2.0GiB of memory)"},
		"in another terminal, shared memory": {apiclientgen.SandboxOOMKill{At: at, Count: 1,
			Command: apiclientgen.NewOptString("py\u001b[2J"), TerminalId: apiclientgen.NewOptString("ex_o"),
			Limit: apiclientgen.NewOptSandboxOOMKillLimit(apiclientgen.SandboxOOMKillLimitHost), LimitBytes: apiclientgen.NewOptInt64(3 << 30)},
			`out of memory: killed py\x1b[2J in terminal ex_o (the 3.0GiB of memory it shares with other boxes)`},
		"a limit inside the box": {apiclientgen.SandboxOOMKill{At: at, Count: 1, Command: apiclientgen.NewOptString("java")},
			"out of memory: killed java"},
	} {
		sb := programStatusSandbox(running, sessions)
		sb.Runtime.OomKill = apiclientgen.NewOptSandboxOOMKill(tc.kill)
		if got := sandboxOOMKillSentence(sb); got != tc.want {
			t.Errorf("%s: sentence = %q, want %q", name, got, tc.want)
		}
		if got := sandboxMessage(sb); got != "" {
			t.Errorf("%s: the kill is in sandboxMessage, which a dialog for a box that cannot start reads: %q", name, got)
		}
	}
	if got := sandboxOOMKillSentence(programStatusSandbox(running, sessions)); got != "" {
		t.Errorf("no kill: sentence = %q", got)
	}
}

// The console draws a running box's last kill as its warning, after anything
// a person can act on; a stopped box's is not drawn.
func TestTUISandboxWarnsOfTheLastOutOfMemoryKill(t *testing.T) {
	sessions := `[{"primary":true,"terminalId":"ex_p","execStatus":"running"}]`
	kill := apiclientgen.NewOptSandboxOOMKill(apiclientgen.SandboxOOMKill{At: time.Now(), Count: 1, Command: apiclientgen.NewOptString("node")})
	sb := programStatusSandbox(apiclientgen.SandboxRuntimeRuntimeStateRunning, sessions)
	sb.Runtime.OomKill = kill
	if got := toTUISandbox(sb, "host").Message; got != "out of memory: killed node" {
		t.Errorf("running: message = %q, want the kill", got)
	}
	sb.Runtime.ErrorMessage = apiclientgen.NewOptString("ensure failed")
	if got := toTUISandbox(sb, "host").Message; got != "ensure failed" {
		t.Errorf("with a reconcile failure: message = %q, want the failure", got)
	}
	stopped := programStatusSandbox(apiclientgen.SandboxRuntimeRuntimeStateStopped, sessions)
	stopped.Runtime.OomKill = kill
	if got := toTUISandbox(stopped, "host").Message; got != "" {
		t.Errorf("stopped: message = %q, want none", got)
	}
}

// The primary terminal's record is the newest primary session, ended or not,
// whatever its program reported.
func TestSandboxPrimaryTerminal(t *testing.T) {
	sb := programStatusSandbox(apiclientgen.SandboxRuntimeRuntimeStateRunning, `[
		{"primary":false,"terminalId":"other","execStatus":"running","startedAt":"2026-12-02T03:00:00Z"},
		{"primary":true,"terminalId":"old","execStatus":"running","startedAt":"2026-12-02T01:00:00Z","programStatus":{"state":"idle"}},
		{"primary":true,"terminalId":"new","execStatus":"lost","startedAt":"2026-12-02T02:00:00Z"}]`)
	got, ok := sandboxPrimaryTerminal(sb)
	if !ok || got.TerminalId.Or("") != "new" || got.ExecStatus.Or("") != "lost" || !terminalEnded(got) {
		t.Fatalf("got %+v, %v; want the newest primary, ended", got, ok)
	}
	if _, ok := sandboxPrimaryTerminal(programStatusSandbox(apiclientgen.SandboxRuntimeRuntimeStateRunning, `[{"primary":false,"terminalId":"x"}]`)); ok {
		t.Fatal("found a primary among no primary sessions")
	}
	if terminalEnded(apimodel.SandboxAgentSummaryPrimary{ExecStatus: apiclientgen.NewOptString("running")}) {
		t.Fatal("a running session reads as ended")
	}
}

// The ERROR column has one order wherever it is shown (ls, the single-box
// view, the console): a reconcile failure, then a feature's provisioning,
// then the last kill.
func TestSandboxErrorColumnPutsTheKillLast(t *testing.T) {
	kill := apiclientgen.NewOptSandboxOOMKill(apiclientgen.SandboxOOMKill{At: time.Now(), Count: 1, Command: apiclientgen.NewOptString("node")})
	sb := provisioningSandbox(apiclientgen.SandboxRuntimeRuntimeStateRunning, `{"state":"failed","ready":true,"features":{"browser":{"state":"failed","error":"exit status 1"}}}`)
	sb.Runtime.OomKill = kill
	if got, oomKill := sandboxErrorColumn(sb); got != "browser failed to provision: exit status 1" || oomKill {
		t.Errorf("with a failed feature: (%q, %t), want the feature", got, oomKill)
	}
	if got := toTUISandbox(sb, "host").Message; got != "" {
		t.Errorf("with a failed feature: console message = %q, want none (the feature is its own line)", got)
	}
	sb.Runtime.ErrorMessage = apiclientgen.NewOptString("ensure failed")
	if got, oomKill := sandboxErrorColumn(sb); got != "ensure failed" || oomKill {
		t.Errorf("with a reconcile failure: (%q, %t), want the failure", got, oomKill)
	}
	ready := provisioningSandbox(apiclientgen.SandboxRuntimeRuntimeStateRunning, `{"state":"ready","ready":true,"features":{"node":{"state":"ready"}}}`)
	ready.Runtime.OomKill = kill
	if got, oomKill := sandboxErrorColumn(ready); got != "out of memory: killed node" || !oomKill {
		t.Errorf("with nothing else: (%q, %t), want the kill", got, oomKill)
	}
}
