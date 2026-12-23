package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/sse"
)

// sandboxEventReset is the stream's control event: it could not go on from
// the cursor, and the events after it are the current state
// (ADR 26-10-29-316 §4).
const sandboxEventReset = "reset"

// defaultEventsRetry is how long a dropped stream waits before reconnecting
// until the server has said (`retry:`).
const defaultEventsRetry = 2 * time.Second

// sandboxEventsIdle is how long a stream may send nothing before it is taken
// for dead: the server's own bound (sse.QuietAfter). A connection gone
// half-open — a laptop asleep, a NAT that forgot it — reads nothing and errs
// nothing until TCP gives up minutes later, and a follower holding it would go
// on trusting a stream that is not there. Nanoseconds, in a variable so a test
// need not wait it out, and atomic because a follower from an earlier test can
// still be reading it.
var sandboxEventsIdle atomic.Int64

func init() { sandboxEventsIdle.Store(int64(sse.QuietAfter)) }

// errSandboxEventsIdle is a stream that went quiet for sandboxEventsIdle.
var errSandboxEventsIdle = errors.New("read discobox events: the stream went quiet")

// newEventsCommand implements `discobox events`: the project's sandbox state
// changes as they happen, over the server's event stream (ADR 26-10-29-316).
func (a *App) newEventsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "events [DISCOBOX]",
		Short: "Print discoboxes' state changes as they happen",
		Long: `Print a line each time a discobox in the project is created, archived or
deleted, powers up or down, is renamed, or the program in it starts or stops
working, finishes, or is blocked on a person, or the kernel kills a process
in it for want of memory.

Each line names the discobox as "discobox ls" does, without what its program
says it is doing, then gives its ID. A discobox nobody named is called by its
primary terminal's window title, so a new title is a line too.

A discobox that powered itself down says why after its power, in the server's
words as power= is: why=idle when it was idle for its pool's idle timeout,
why=sleep when an agent in it went to sleep, why=exit when its primary
terminal's shell exited. One a restart of its pool's VM stopped says
why=pool-restart until it runs again. A discobox stopped by a person, or one
that went down any other way, a crash among them, has none.

A discobox with a diagnostic snapshot, what its pool recorded when a start, a
stop, or another power operation on it failed or stalled, says the latest one's
ID, diagnostic=. A new ID is a new failure. The ID stays once the discobox runs
again. Read the snapshot with "discobox admin box diagnose".

A line is also printed when what the console would show a band for changes:
approvals=N is how many requests the discobox filed wait on a person
(credentials, host trust and the rest, with their kinds after the count when
they are not all credential requests), rejected=N how many credentials an
upstream refused are shown on it. Each is left out when there is none. A
script that remembers the request IDs and refusals it has seen (-o json) can
tell a new one from one it was told about before.

A discobox in which the kernel has killed a process for want of memory says
how many it has killed since it started, oom-kills=, and the last one's name,
quoted, oom-killed=, whether it is running or not.

It begins with each discobox's state now, then follows. A dropped connection is
resumed where it left off: no event is printed twice and none is skipped. When
the server no longer has the events since then, it says so ("reset") and
prints each discobox's state again.

With DISCOBOX, only that discobox's events are printed. DISCOBOX is the NAME
"discobox ls" shows, its ID, or a short prefix of that ID.

With -o json each event is one line of JSON: its id, its event type and its
data, the discobox's state as the server documents it (SandboxEventData).`,
		Example: `  discobox events
  discobox events mybox
  discobox events -o json | jq 'select(.data.program.state == "blocked")'`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, err := a.projectIDValue()
			if err != nil {
				return err
			}
			sandboxID := ""
			if len(args) == 1 {
				apiClient, err := a.apiClient()
				if err != nil {
					return err
				}
				if sandboxID, err = a.resolveListedSandbox(cmd.Context(), apiClient, projectID, args[0]); err != nil {
					return err
				}
			}
			return a.followSandboxEvents(cmd, projectID, sandboxID)
		},
	}
	return cmd
}

// sandboxEvent is one event as the stream sent it. Its data is decoded
// through a local struct, as the server documents it (SandboxEventData in
// server.yaml): the schema has no generated type, since no operation's body
// is it.
type sandboxEvent struct {
	ID    string           `json:"id,omitempty"`
	Event string           `json:"event"`
	Data  sandboxEventData `json:"data"`
}

type sandboxEventData struct {
	ProjectID string `json:"projectId,omitempty"`
	SandboxID string `json:"sandboxId,omitempty"`
	// Name is what the discobox is called, as "discobox ls" names it
	// without its program's msg; Handle is the handle it was created with
	// (ADR 26-12-01-572).
	Name          string               `json:"name,omitempty"`
	Handle        string               `json:"handle,omitempty"`
	At            *time.Time           `json:"at,omitempty"`
	CreatedAt     *time.Time           `json:"createdAt,omitempty"`
	HarnessConfig json.RawMessage      `json:"harnessConfig,omitempty"`
	Pool          json.RawMessage      `json:"pool,omitempty"`
	Config        json.RawMessage      `json:"config,omitempty"`
	Meta          json.RawMessage      `json:"meta,omitempty"`
	OriginKey     *string              `json:"originKey,omitempty"`
	Origin        json.RawMessage      `json:"origin,omitempty"`
	DesiredState  string               `json:"desiredState,omitempty"`
	State         string               `json:"state,omitempty"`
	RuntimeState  string               `json:"runtimeState,omitempty"`
	ErrorMessage  *string              `json:"errorMessage,omitempty"`
	Program       *sandboxEventProgram `json:"program,omitempty"`
	// DisplayState, Tags and CreatedBySandboxID are ADR 26-11-01-560 §2's.
	DisplayState       string            `json:"displayState,omitempty"`
	Tags               map[string]string `json:"tags,omitempty"`
	ParentSandboxID    string            `json:"parentSandboxId,omitempty"`
	CreatedBySandboxID string            `json:"createdBySandboxId,omitempty"`
	PowerDownReason    string            `json:"powerDownReason,omitempty"`
	// Protected is that neither an archive nor a purge reaches the
	// discobox until a person clears it (ADR 26-12-21-993 §5).
	Protected bool `json:"protected,omitempty"`
	// PoolRestart is the restart of its pool's host that stopped the
	// discobox, until it runs again (ADR 26-12-02-200 §3).
	PoolRestart *sandboxEventPoolRestart `json:"poolRestart,omitempty"`
	// Approvals and Rejections are what raises a console band on the
	// discobox (ADR 26-12-02-358 §1). The harnessChanges an older server
	// sends is not read (ADR 26-12-18-506 §7).
	Approvals  []sandboxEventApproval  `json:"approvals,omitempty"`
	Rejections []sandboxEventRejection `json:"rejections,omitempty"`
	OOMKill    *sandboxEventOOMKill    `json:"oomKill,omitempty"`
	// LastDiagnostic is the discobox's latest diagnostic snapshot
	// (ADR 26-12-12-243 §2).
	LastDiagnostic *sandboxEventDiagnostic `json:"lastDiagnostic,omitempty"`
}

type sandboxEventDiagnostic struct {
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	Operation string    `json:"operation"`
	Outcome   string    `json:"outcome"`
}

type sandboxEventApproval struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

type sandboxEventRejection struct {
	SecretID        string     `json:"secretId"`
	Host            string     `json:"host"`
	FirstSeen       *time.Time `json:"firstSeen,omitempty"`
	HarnessConfigID string     `json:"harnessConfigId,omitempty"`
}

type sandboxEventPoolRestart struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

type sandboxEventOOMKill struct {
	At         time.Time `json:"at"`
	Count      int64     `json:"count"`
	Command    string    `json:"command,omitempty"`
	PID        int64     `json:"pid,omitempty"`
	TerminalID string    `json:"terminalId,omitempty"`
	Limit      string    `json:"limit,omitempty"`
	LimitBytes int64     `json:"limitBytes,omitempty"`
}

type sandboxEventProgram struct {
	State string `json:"state"`
	Kind  string `json:"kind,omitempty"`
	App   string `json:"app,omitempty"`
}

// followSandboxEvents prints events until the command is interrupted. The
// first connection's failure is the command's; a later one is waited out,
// since the cursor makes a reconnect lose nothing.
func (a *App) followSandboxEvents(cmd *cobra.Command, projectID, sandboxID string) error {
	return a.streamSandboxEvents(cmd.Context(), projectID, func(event sandboxEvent) error {
		if sandboxID != "" && event.Event != sandboxEventReset && event.Data.SandboxID != sandboxID {
			return nil
		}
		if err := a.writeSandboxEvent(cmd, event); err != nil {
			return eventsOutputError{err}
		}
		return nil
	}, func(err error, connected bool) error {
		var refused *sandboxEventsRefused
		var output eventsOutputError
		if !connected || errors.As(err, &refused) || errors.As(err, &output) {
			if err == nil {
				err = errors.New("the server ended the event stream")
			}
			return err
		}
		return nil
	})
}

// streamSandboxEvents follows a project's event stream until ctx ends,
// reconnecting with the last ID the stream gave whenever it drops, after the
// server's `retry:`. onEvent is given every event that says something (one
// with only an ID moves the cursor). onDrop is asked after each connection
// ends, with how it ended and whether any connection was ever opened: an
// error from it ends the follow with that error, nil reconnects. The follow
// ends with nil when ctx does.
func (a *App) streamSandboxEvents(ctx context.Context, projectID string, onEvent func(sandboxEvent) error, onDrop func(err error, connected bool) error) error {
	cursor := ""
	retry := defaultEventsRetry
	connected := false
	for {
		opened, err := a.readSandboxEvents(ctx, projectID, cursor, func(field, value string) {
			if field == "retry" {
				if ms, err := strconv.Atoi(value); err == nil && ms > 0 {
					retry = time.Duration(ms) * time.Millisecond
				}
			}
		}, nil, func(event sandboxEvent) error {
			if event.ID != "" {
				cursor = event.ID
			}
			if event.Event == "" {
				return nil
			}
			return onEvent(event)
		})
		connected = connected || opened
		select {
		case <-ctx.Done():
			// Interrupted, which is how a follow ends.
			return nil
		default:
		}
		if err := onDrop(err, connected); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
	}
}

// eventsOutputError is a failure to print an event — a closed pipe — which
// no reconnect mends.
type eventsOutputError struct{ err error }

func (e eventsOutputError) Error() string { return e.err.Error() }
func (e eventsOutputError) Unwrap() error { return e.err }

// sandboxEventsRefused is a stream the server answered with an error: asking
// again will not change the answer.
type sandboxEventsRefused struct{ message string }

func (e *sandboxEventsRefused) Error() string { return "read discobox events: " + e.message }

// readSandboxEvents reads one connection's events, from after cursor, until
// it ends. It reports whether the server opened the stream, and tells onOpen,
// when it is not nil, the moment it does: a quiet stream can stay open for
// minutes before its first event.
func (a *App) readSandboxEvents(ctx context.Context, projectID, cursor string, onField func(field, value string), onOpen func(), onEvent func(sandboxEvent) error) (bool, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	baseURL, httpClient, err := a.httpClient()
	if err != nil {
		return false, err
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return false, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/projects/" + url.PathEscape(projectID) + "/events"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if cursor != "" {
		req.Header.Set("Last-Event-ID", cursor)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		// A plain-text refusal is turned into an error by the client's own
		// transport before the status is looked at below: most often the
		// route an older server never had. It is refused all the same.
		var plain *plainStatusError
		if errors.As(err, &plain) && plain.code < http.StatusInternalServerError {
			return false, &sandboxEventsRefused{message: plain.Error()}
		}
		return false, fmt.Errorf("read discobox events: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		message := attachErrorMessage(body)
		if message == "" {
			message = resp.Status
		}
		if resp.StatusCode >= http.StatusInternalServerError {
			return false, errors.New("read discobox events: " + message)
		}
		return false, &sandboxEventsRefused{message: message}
	}
	if onOpen != nil {
		onOpen()
	}
	body := &idleReader{r: resp.Body, idle: time.Duration(sandboxEventsIdle.Load())}
	body.timer = time.AfterFunc(body.idle, func() { cancel(errSandboxEventsIdle) })
	defer body.timer.Stop()
	err = sse.Read(body, 1<<20, onField, func(id, event, data string) error {
		decoded := sandboxEvent{ID: id, Event: event}
		if data != "" {
			if err := json.Unmarshal([]byte(data), &decoded.Data); err != nil {
				return fmt.Errorf("read discobox events: event %s: %w", id, err)
			}
		}
		return onEvent(decoded)
	})
	if cause := context.Cause(ctx); errors.Is(cause, errSandboxEventsIdle) {
		return true, cause
	}
	return true, err
}

// idleReader is a stream's body that puts off its timer each time it reads
// something, so the timer goes off only after idle with nothing read.
type idleReader struct {
	r     io.Reader
	idle  time.Duration
	timer *time.Timer
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(r.idle)
	}
	return n, err
}

// writeSandboxEvent prints one event: a line of JSON with -o json, otherwise
// when, what happened, which discobox, and its state.
func (a *App) writeSandboxEvent(cmd *cobra.Command, event sandboxEvent) error {
	if a.output == "json" {
		return writeTerminalSafeJSONLine(cmd, event)
	}
	out := cmd.OutOrStdout()
	if event.Event == sandboxEventReset {
		_, err := fmt.Fprintln(out, "reset: events were missed; each discobox's state follows")
		return err
	}
	data := event.Data
	at := ""
	if data.At != nil {
		at = data.At.Local().Format(time.DateTime)
	}
	what := strings.TrimPrefix(event.Event, "sandbox.")
	fields := []string{at, fmt.Sprintf("%-7s", what), terminalSafe(data.Name), terminalSafe(data.SandboxID)}
	fields = append(fields, "state="+terminalSafe(data.State))
	if data.DesiredState != "" && data.DesiredState != "present" {
		fields = append(fields, "desired="+terminalSafe(data.DesiredState))
	}
	power := data.RuntimeState
	if power == "" {
		power = "-"
	}
	fields = append(fields, "power="+terminalSafe(power))
	switch {
	case data.PowerDownReason != "":
		fields = append(fields, "why="+terminalSafe(data.PowerDownReason))
	case data.PoolRestart != nil:
		// Why in a word, as power-down reasons are; -o json carries the
		// restart's time and reason.
		fields = append(fields, "why=pool-restart")
	}
	if program := data.Program; program != nil {
		agent := program.State
		if program.Kind != "" {
			agent += "(" + program.Kind + ")"
		}
		if program.App != "" {
			agent += " " + program.App
		}
		fields = append(fields, "agent="+terminalSafe(agent))
	}
	if kill := data.OOMKill; kill != nil {
		fields = append(fields, fmt.Sprintf("oom-kills=%d", kill.Count))
		if kill.Command != "" {
			// The process names itself, so its name is quoted: one that holds
			// " state=stopped" would otherwise read as a field of the line.
			fields = append(fields, "oom-killed="+terminalSafe(strconv.Quote(kill.Command)))
		}
	}
	// A protect or an unprotect is an event of its own, so the line says
	// which the discobox now is (ADR 26-12-21-993 §5).
	if data.Protected {
		fields = append(fields, "protected")
	}
	if diagnostic := data.LastDiagnostic; diagnostic != nil {
		fields = append(fields, "diagnostic="+terminalSafe(diagnostic.ID))
	}
	if tags := sandboxmeta.FormatTags(data.Tags); tags != "" {
		fields = append(fields, "tags="+terminalSafe(tags))
	}
	if approvals := formatApprovals(data.Approvals); approvals != "" {
		fields = append(fields, "approvals="+terminalSafe(approvals))
	}
	if len(data.Rejections) > 0 {
		fields = append(fields, "rejected="+strconv.Itoa(len(data.Rejections)))
	}
	_, err := fmt.Fprintln(out, strings.Join(fields, "  "))
	return err
}

// formatApprovals is how many requests wait on a person, followed by their
// kinds when any is not a credential request: "2", or "2(credential,trust)".
func formatApprovals(approvals []sandboxEventApproval) string {
	if len(approvals) == 0 {
		return ""
	}
	var kinds []string
	onlyCredentials := true
	for _, approval := range approvals {
		if approval.Kind != "credential" {
			onlyCredentials = false
		}
		if !slices.Contains(kinds, approval.Kind) {
			kinds = append(kinds, approval.Kind)
		}
	}
	count := strconv.Itoa(len(approvals))
	if onlyCredentials {
		return count
	}
	slices.Sort(kinds)
	return count + "(" + strings.Join(kinds, ",") + ")"
}
