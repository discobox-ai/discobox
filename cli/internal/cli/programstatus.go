package cli

import (
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentsummary"
	"github.com/discobox-ai/discobox/pkg/programstatus"
)

// sandboxProgramStatus is what the program in the discobox's primary terminal
// last reported of itself over OSC 7501, as the discobox's agent last posted
// it (ADR 26-10-16-424 §§3, 5). It reports false while the discobox is not
// running, since a stopped discobox's row keeps the last status it posted and
// nothing is working, blocked or idle in a box that is off, and when the
// program reported nothing.
//
// Running is the runtime state, not the display state: a running box with a
// latched error displays as `error`, and its agent is still there to be
// blocked.
//
// Which session's status it is, and how the posted sessions are read, is
// programstatus.PrimaryPosted's, which the server's sandbox events share: the
// payload is whatever the box's agent sent, and the generated schema type
// refuses the fields a newer agent adds. A state or kind this client does not
// know reads as none.
//
// A summary row carries the state and kind alone (summaryProgramStatus).
//
// Its text is the program's, made displayable here: control characters,
// bidirectional overrides and invisible formatting never reach a terminal.
func sandboxProgramStatus(sb apimodel.Sandbox) (programstatus.Status, bool) {
	if state, ok := sb.Runtime.RuntimeState.Get(); !ok || state != apiclientgen.SandboxRuntimeRuntimeStateRunning {
		return programstatus.Status{}, false
	}
	if sb.Runtime.DisplayState.Or("") == apiclientgen.SandboxRuntimeDisplayStateDegraded {
		return programstatus.Status{}, false
	}
	agentStatus, ok := sb.Runtime.AgentStatus.Get()
	if !ok {
		return summaryProgramStatus(sb)
	}
	raw, ok := agentStatus["sessions"]
	if !ok {
		return programstatus.Status{}, false
	}
	status, ok := programstatus.PrimaryPosted(raw)
	if !ok {
		return programstatus.Status{}, false
	}
	status.App = terminalSafe(status.App)
	status.Title = terminalSafe(programstatus.Displayable(status.Title, programstatus.MaxTitle))
	status.Msg = terminalSafe(programstatus.Displayable(status.Msg, programstatus.MaxMsg))
	return status, true
}

// summaryProgramStatus is the program's state and kind from a summary row,
// which carries no text (ADR 26-12-07-683 §1). The server sent them, so they
// are held to what this client knows, as a posted status is.
func summaryProgramStatus(sb apimodel.Sandbox) (programstatus.Status, bool) {
	summary, ok := sb.Runtime.AgentSummary.Get()
	if !ok {
		return programstatus.Status{}, false
	}
	program, ok := summary.Program.Get()
	if !ok || !programstatus.KnownState(programstatus.State(program.State)) {
		return programstatus.Status{}, false
	}
	status := programstatus.Status{State: programstatus.State(program.State)}
	if kind := programstatus.Kind(program.Kind.Or("")); programstatus.KnownKind(kind) || programstatus.WaitingTagKind(kind) {
		status.Kind = kind
	}
	return status, true
}

// programStatusColumn is the AGENT column of `discobox ls`: the state, a
// blocked one with what it is blocked on, and `-` with none. A running box
// whose primary terminal has ended says so instead (ADR 26-12-01-242 §4):
// its program reports nothing once it is gone, and `-` would read as a box
// that never reported.
func programStatusColumn(sb apimodel.Sandbox) string {
	if ended, ok := sandboxPrimaryEnded(sb); ok {
		return ended
	}
	status, ok := sandboxProgramStatus(sb)
	if !ok {
		return "-"
	}
	if status.State == programstatus.Blocked && status.Kind != "" {
		return string(status.State) + ":" + string(status.Kind)
	}
	return string(status.State)
}

// sandboxPrimaryEnded is how a running box's primary terminal ended, when it
// has: its exec's status, or oom-killed when the last out-of-memory kill was
// in it during this run of it. A stopped box says nothing of now, as with the
// program's status.
func sandboxPrimaryEnded(sb apimodel.Sandbox) (string, bool) {
	if state, ok := sb.Runtime.RuntimeState.Get(); !ok || state != apiclientgen.SandboxRuntimeRuntimeStateRunning {
		return "", false
	}
	primary, ok := sandboxPrimaryTerminal(sb)
	if !ok || !terminalEnded(primary) {
		return "", false
	}
	// The agent records no end time; a kill in the terminal at or after its
	// run started, now ended, is the kill it ended at.
	if kill, ok := sb.Runtime.OomKill.Get(); ok && primary.TerminalId.Or("") != "" &&
		kill.TerminalId.Or("") == primary.TerminalId.Value && !kill.At.Before(primary.StartedAt.Or(time.Time{})) {
		return "oom-killed", true
	}
	return terminalSafe(primary.ExecStatus.Or("")), true
}

// terminalEnded reports whether a terminal's process has ended: it exited,
// failed to start or run, or its unit was lost.
func terminalEnded(terminal apimodel.SandboxAgentSummaryPrimary) bool {
	switch terminal.ExecStatus.Or("") {
	case "exited", "failed", "lost":
		return true
	}
	return false
}

// sandboxPrimaryTerminal is the box's primary terminal, from its agent report,
// or from the summary a compact listing has in place of the report. A summary
// listing's row has neither.
func sandboxPrimaryTerminal(sb apimodel.Sandbox) (apimodel.SandboxAgentSummaryPrimary, bool) {
	if report, ok := sb.Runtime.AgentStatus.Get(); ok {
		return agentsummary.PrimaryTerminal(report["sessions"])
	}
	return sb.Runtime.AgentSummary.Value.Primary.Get()
}
