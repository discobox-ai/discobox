package cli

import (
	"encoding/json"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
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
	primary, ok := sandboxPrimarySession(sb)
	if !ok || !primary.Ended() {
		return "", false
	}
	// The agent records no end time; a kill in the terminal at or after its
	// run started, now ended, is the kill it ended at.
	if kill, ok := sb.Runtime.OomKill.Get(); ok && primary.TerminalID != "" &&
		kill.TerminalId.Or("") == primary.TerminalID && !kill.At.Before(primary.StartedAt) {
		return "oom-killed", true
	}
	return terminalSafe(primary.ExecStatus), true
}

// primarySession is the primary terminal's record among the sessions a box's
// agent posts: the most recently started primary session, live or ended,
// whatever its program reported. ExecStatus is its exec's status as posted.
type primarySession struct {
	TerminalID string    `json:"terminalId"`
	ExecStatus string    `json:"execStatus"`
	StartedAt  time.Time `json:"startedAt"`
	Primary    bool      `json:"primary"`
}

// Ended reports whether the session's process has ended: it exited, failed to
// start or run, or its unit was lost.
func (s primarySession) Ended() bool {
	switch s.ExecStatus {
	case "exited", "failed", "lost":
		return true
	}
	return false
}

// sandboxPrimarySession is the primary terminal's record from the box's last
// posted status, read through a local struct for the reason
// sandboxProgramStatus's is: the payload is whatever the box's agent sent.
func sandboxPrimarySession(sb apimodel.Sandbox) (primarySession, bool) {
	agentStatus, ok := sb.Runtime.AgentStatus.Get()
	if !ok {
		return primarySession{}, false
	}
	raw, ok := agentStatus["sessions"]
	if !ok {
		return primarySession{}, false
	}
	var posted []primarySession
	if json.Unmarshal(raw, &posted) != nil {
		return primarySession{}, false
	}
	var (
		found primarySession
		have  bool
	)
	for _, session := range posted {
		if !session.Primary || (have && !session.StartedAt.After(found.StartedAt)) {
			continue
		}
		found, have = session, true
	}
	return found, have
}
