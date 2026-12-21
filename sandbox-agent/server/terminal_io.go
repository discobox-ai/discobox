package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/shimproxy"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
	"github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

// A terminal read, typed into, and waited on without attaching (ADR 0137).

// maxTerminalWait bounds one wait; a caller waiting longer asks again with the
// resume point it was last given (ADR 0137 §3).
const maxTerminalWait = 60 * time.Second

func (h *handler) GetSandboxExecScreen(ctx context.Context, params sandboxapi.GetSandboxExecScreenParams) (*sandboxapi.SandboxExecScreen, error) {
	execID, err := h.resolveExecIDReadOnly(ctx, params.ExecId)
	if err != nil {
		return nil, execResolveStatusError(err)
	}
	// The record precedes installation and the shim. A starting terminal has
	// no screen yet; that is preparation, not an ended session.
	if exec, ok := h.execs.Get(ctx, execID); ok && exec.Status == execs.StatusStarting {
		return nil, statusError{status: http.StatusConflict, message: "discobox terminal is still preparing; retry when preparation finishes"}
	}
	screen, err := h.execs.Screen(ctx, execID, int(params.Scrollback.Or(0)))
	if err != nil {
		return nil, terminalError(err)
	}
	out := &sandboxapi.SandboxExecScreen{
		Rows:          int64(screen.Rows),
		Cols:          int64(screen.Cols),
		CursorRow:     int64(screen.CursorRow),
		CursorCol:     int64(screen.CursorCol),
		CursorVisible: screen.CursorVisible,
		AltScreen:     screen.AltScreen,
		Exited:        screen.Exited,
		Lines:         screen.Lines,
		Scrollback:    screen.Scrollback,
	}
	if screen.Title != "" {
		out.Title = sandboxapi.NewOptString(screen.Title)
	}
	if screen.OutputAt != nil {
		out.OutputAt = sandboxapi.NewOptDateTime(*screen.OutputAt)
	}
	return out, nil
}

func (h *handler) SendSandboxExecInput(ctx context.Context, req *sandboxapi.SandboxExecInputBody, params sandboxapi.SendSandboxExecInputParams) (*sandboxapi.SandboxExecInputResult, error) {
	execID, err := h.resolveExecIDReadOnly(ctx, params.ExecId)
	if err != nil {
		return nil, execResolveStatusError(err)
	}
	parts := make([]shimruntime.InputPart, 0, len(req.Input))
	for _, part := range req.Input {
		parts = append(parts, shimruntime.InputPart{Text: part.Text.Or(""), Key: part.Key.Or("")})
	}
	// Taken before the input is delivered, so a wait resuming from it finds a
	// hook the input causes however soon after it is recorded.
	resumeAfter := h.store.HarnessHookResumePoint()
	if err := h.execs.Input(ctx, requestCaller(ctx), execID, parts); err != nil {
		return nil, terminalError(err)
	}
	return &sandboxapi.SandboxExecInputResult{ResumeAfter: formatResumePoint(resumeAfter)}, nil
}

func (h *handler) WaitSandboxExec(ctx context.Context, req *sandboxapi.SandboxExecWaitBody, params sandboxapi.WaitSandboxExecParams) (*sandboxapi.SandboxExecWaitResult, error) {
	execID, err := h.resolveExecIDReadOnly(ctx, params.ExecId)
	if err != nil {
		return nil, execResolveStatusError(err)
	}
	until := req.Until
	hookEvents := until.HookEvents
	quiet := int(until.QuietSeconds.Or(0))
	exit := until.Exit.Or(false)
	program := programMatches(until.ProgramStates)
	if len(hookEvents) == 0 && quiet == 0 && !exit && len(program) == 0 {
		return nil, statusError{status: http.StatusBadRequest, message: "a wait needs something to wait for: hookEvents, quietSeconds, exit, or programStates"}
	}
	if len(hookEvents) > 0 && h.store == nil {
		return nil, statusError{status: http.StatusServiceUnavailable, message: "this sandbox agent keeps no harness hook record"}
	}
	after, fromLastInput := until.After.Or(""), until.FromLastInput.Or(false)
	if after != "" && fromLastInput {
		return nil, statusError{status: http.StatusBadRequest, message: "a wait counts from after or from the last input, not both"}
	}
	timeout := min(time.Duration(req.TimeoutSeconds)*time.Second, maxTerminalWait)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Where the wait counts from: the resume point a previous call answered
	// with, the terminal's last input, or the start of this one. Hooks and
	// program reports count after it, and quiet from no earlier than it. A
	// wait that ends on anything but a hook or a report answers with this
	// same point, so the next resumes where this one began and a hook
	// recorded while it returned is not lost between them.
	since := h.store.HarnessHookResumePoint()
	switch {
	case after != "":
		if since, err = parseResumePoint(after); err != nil {
			return nil, statusError{status: http.StatusBadRequest, message: "after is not a resume point this agent answered with"}
		}
	case fromLastInput:
		// The shim stamps each write the input route makes, and not an
		// attach's frames, which carry what a person's terminal sends unasked
		// (ADR 26-11-04-204 §4). One never sent to counts from the start of
		// its current run, whose launch carried its first input: a harness
		// that ended before the wait was made, and said so, is not missed
		// (ADR 26-12-01-895 §3).
		screen, err := h.execs.Screen(ctx, execID, 0)
		if programExited(err) {
			return h.waitResult(ctx, execID, shimruntime.WaitExit, nil, since), nil
		}
		if err != nil {
			return nil, terminalError(err)
		}
		if screen.SentAt != nil {
			since = *screen.SentAt
		} else if exec, ok := h.execs.Get(ctx, execID); ok && exec.StartedAt != nil {
			since = *exec.StartedAt
		}
	}

	// The shim waits on what only it sees — output, input, exit and the
	// program's reports — while this waits on the hooks the collector
	// records. Whichever holds first answers. Every wait asks the shim, a
	// hook-only one too, since exit ends any wait: a terminal that has exited
	// will never go quiet, report or run a hook again. It answers exit from
	// its shim during the post-exit linger, and from here once the shim is
	// gone (programExited).
	type shimAnswer struct {
		result execs.ShimWaitResult
		err    error
	}
	shimDone := make(chan shimAnswer, 1)
	go func() {
		result, err := h.execs.AwaitTerminal(ctx, execID, execs.ShimWait{Since: &since, QuietSeconds: quiet, Program: program, TimeoutSeconds: int(timeout / time.Second)})
		shimDone <- shimAnswer{result, err}
	}()

	// A box tagged as waiting is blocked once its primary's program has ended
	// its turn (ADR 26-12-04-064 §3). The shim matches only its program's own
	// reports and never reads the box's tags, so a wait that could end on that
	// also reads them here: on each pass, and each second, since a tag set
	// says nothing to anyone. Whichever holds first answers, the shim's report
	// or this.
	var waitingTick <-chan time.Time
	joinWaiting := h.meta != nil && waitsOnWaitingTag(program)
	if joinWaiting {
		if exec, ok := h.execs.Get(ctx, execID); ok && terminal.IsPrimary(exec) {
			ticker := time.NewTicker(waitingTagPoll)
			defer ticker.Stop()
			waitingTick = ticker.C
		} else {
			joinWaiting = false
		}
	}

	for {
		if joinWaiting {
			if status := h.waitingStatus(ctx, execID, program, since, nil); status != nil {
				out := h.waitResult(ctx, execID, shimruntime.WaitProgram, nil, since)
				out.ProgramStatus = sandboxapi.NewOptSandboxAgentProgramStatus(sandboxAgentProgramStatus(*status))
				out.ResumeAfter = formatResumePoint(status.ReportedAt)
				return out, nil
			}
		}
		// Taken before the read, so a hook recorded between the read and the
		// select still wakes this. Waiting on no hooks, it stays nil and never
		// fires.
		var signal <-chan struct{}
		if len(hookEvents) > 0 {
			signal = h.store.HarnessHookSignal()
			hook, err := h.store.FirstHarnessHookSince(ctx, execID, since, hookEvents)
			if err != nil && ctx.Err() == nil {
				return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
			}
			if hook != nil {
				return h.waitResult(ctx, execID, "hook", hook, since), nil
			}
		}
		select {
		case answer := <-shimDone:
			if answer.err != nil {
				if ctx.Err() != nil {
					return h.waitResult(ctx, execID, shimruntime.WaitTimeout, nil, since), nil
				}
				if programExited(answer.err) {
					return h.waitResult(ctx, execID, shimruntime.WaitExit, nil, since), nil
				}
				return nil, terminalError(answer.err)
			}
			out := &sandboxapi.SandboxExecWaitResult{Reason: sandboxapi.SandboxExecWaitResultReason(answer.result.Reason), ResumeAfter: formatResumePoint(since)}
			status := answer.result.Program
			if joinWaiting && status != nil {
				// A waiting box's program ending its turn is the moment it
				// becomes blocked, and the shim answers that report at once:
				// judged on its own it would answer a wait that also names
				// blocked with the program's idle, whatever the tags say.
				if derived := h.waitingStatus(ctx, execID, program, since, status); derived != nil {
					status = derived
				}
			}
			if status != nil {
				// Resumed just past the report, so the next wait does not
				// end on the same one again.
				out.ProgramStatus = sandboxapi.NewOptSandboxAgentProgramStatus(sandboxAgentProgramStatus(*status))
				out.ResumeAfter = formatResumePoint(status.ReportedAt)
			}
			if answer.result.OutputAt != nil {
				out.OutputAt = sandboxapi.NewOptDateTime(*answer.result.OutputAt)
			}
			return out, nil
		case <-signal:
		case <-waitingTick:
		case <-ctx.Done():
			return h.waitResult(context.Background(), execID, shimruntime.WaitTimeout, nil, since), nil
		}
	}
}

// programMatches is a wait's program states as the shim matches them.
func programMatches(states []sandboxapi.SandboxExecWaitProgramState) []shimruntime.ProgramMatch {
	matches := make([]shimruntime.ProgramMatch, 0, len(states))
	for _, state := range states {
		matches = append(matches, shimruntime.ProgramMatch{
			State: programstatus.State(state.State),
			Kind:  programstatus.Kind(state.Kind.Or("")),
		})
	}
	return matches
}

// waitingTagPoll is how often a wait that could end on a waiting tag reads
// the box's tags while it holds.
const waitingTagPoll = time.Second

// waitsOnWaitingTag reports whether a wait for program could end on a box's
// waiting tag: it names blocked with no kind, or a tag's kind.
func waitsOnWaitingTag(program []shimruntime.ProgramMatch) bool {
	for _, match := range program {
		if match.State == programstatus.Blocked && (match.Kind == "" || programstatus.WaitingTagKind(match.Kind)) {
			return true
		}
	}
	return false
}

// waitingStatus is what the box's waiting tag adds to a wait on its primary
// terminal execID: the status it ends on, or nil. It reads the meta file, and
// the shim's record unless reported is the one the shim just answered with;
// one that does not read is taken as not waiting yet.
func (h *handler) waitingStatus(ctx context.Context, execID string, program []shimruntime.ProgramMatch, since time.Time, reported *programstatus.Status) *programstatus.Status {
	current, taggedAt, err := h.meta.Read()
	if err != nil {
		return nil
	}
	if _, waiting := sandboxmeta.WaitingKind(current.Tags); !waiting {
		return nil
	}
	if reported == nil {
		if reported, err = h.execs.ProgramStatus(ctx, execID); err != nil || reported == nil {
			return nil
		}
	}
	return waitingMatch(program, *reported, current.Tags, taggedAt, since)
}

// waitingMatch is the status a wait for program ends on because the box is
// tagged as waiting (sandboxmeta.AgentStatus): blocked, once the program has
// ended its turn, when one of program matches it and it began after since —
// the later of the program's report and the tag. It is nil when the tag
// changes nothing: the program's own reports are the shim's to match.
//
// The tag's kind is answered only to a wait that named it. One for plain
// blocked is answered plain blocked: every client released before the
// waiting kinds existed asks that way, and its generated client refuses a
// response whose kind its enum does not hold, so the wait would fail instead
// of ending.
func waitingMatch(program []shimruntime.ProgramMatch, reported programstatus.Status, tags map[string]string, taggedAt, since time.Time) *programstatus.Status {
	status := sandboxmeta.AgentStatus(reported, tags, taggedAt)
	if status.State == reported.State || !status.ReportedAt.After(since) {
		return nil
	}
	for _, match := range program {
		if match.Kind != "" && match.Holds(status) {
			return &status
		}
	}
	for _, match := range program {
		if match.Kind == "" && match.Holds(status) {
			status.Kind = ""
			return &status
		}
	}
	return nil
}

// waitResult reports what a wait ended on, with the terminal's last output
// time when its screen can still be read, and where the next wait resumes:
// after the hook it ended on, or from since, where this one began.
func (h *handler) waitResult(ctx context.Context, execID, reason string, hook *store.HarnessHookRecord, since time.Time) *sandboxapi.SandboxExecWaitResult {
	out := &sandboxapi.SandboxExecWaitResult{Reason: sandboxapi.SandboxExecWaitResultReason(reason), ResumeAfter: formatResumePoint(since)}
	if hook != nil {
		out.Hook = sandboxapi.NewOptHarnessHookLog(harnessHookLog(*hook))
		out.ResumeAfter = formatResumePoint(hook.CreatedAt)
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if screen, err := h.execs.Screen(readCtx, execID, 0); err == nil && screen.OutputAt != nil {
		out.OutputAt = sandboxapi.NewOptDateTime(*screen.OutputAt)
	}
	return out
}

// programExited reports whether a terminal call failed because the exec's
// program exited or failed and its shim is gone, which a wait answers as exit.
// A lost exec is not one: a primary terminal lost with an earlier boot is
// revived in place, and a wait on it is refused as before, for the caller to
// ask again.
func programExited(err error) bool {
	return errors.Is(err, execs.ErrSessionGone) && !errors.Is(err, execs.ErrExecLost)
}

// terminalError maps a terminal call's failure onto the status it means.
func terminalError(err error) error {
	var shimErr *shimproxy.ShimError
	switch {
	case errors.Is(err, execs.ErrNotFound):
		return statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
	case errors.Is(err, execs.ErrSessionGone):
		return statusError{status: http.StatusConflict, message: execs.ExecEndedMessage}
	case errors.Is(err, execs.ErrNotUp):
		return statusError{status: http.StatusConflict, message: execs.ErrNotUp.Error()}
	case errors.Is(err, shimruntime.ErrInvalidInput):
		return statusError{status: http.StatusBadRequest, message: err.Error()}
	case errors.As(err, &shimErr):
		return statusError{status: shimErr.Status, message: shimErr.Message}
	default:
		return statusError{status: http.StatusBadGateway, message: err.Error()}
	}
}

// A resume point is where a terminal wait counts hooks from: the recorded time
// a hook came after, at the precision the hook record keeps. It travels as an
// opaque string rather than a date-time because an API date-time is whole
// seconds, and a point rounded down to its second finds the hook it resumes
// after again.
func formatResumePoint(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

func parseResumePoint(value string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, value)
}
