package cli

import (
	"cmp"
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
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/pkg/sse"
)

// provisionLogQuery is what a discobox's provisioning log is asked for (ADR
// 26-11-25-752 §4).
type provisionLogQuery struct {
	items  []string
	tail   int
	run    int
	follow bool
}

// errProvisionLogsUnsupported is a discobox whose agent, pool or server
// predates the provisioning log.
var errProvisionLogsUnsupported = errors.New("it cannot serve its provisioning log: its sandbox agent, its pool or the server predates it")

// provisionLogsRefused is the route's own refusal, a discobox that is not
// running among them: asking again does not change the answer.
type provisionLogsRefused struct {
	code    int
	message string
}

func (e *provisionLogsRefused) Error() string { return e.message }

// provisionLogsIdle is how long a followed provisioning log may send nothing
// before it is taken for dead: the agent pings a quiet follow every
// sse.PingEvery, so a stream quiet for sse.QuietAfter is a connection gone
// half-open. Nanoseconds, in a variable so a test need not wait it out.
var provisionLogsIdle atomic.Int64

func init() { provisionLogsIdle.Store(int64(sse.QuietAfter)) }

// errProvisionLogsQuiet is a followed log that went quiet for
// provisionLogsIdle; errProvisionLogsEnded is one whose stream ended while it
// was still followed: the discobox stopped, or the connection was cut.
var (
	errProvisionLogsQuiet = errors.New("read the provisioning log: the stream went quiet")
	errProvisionLogsEnded = errors.New("read the provisioning log: the stream ended")
)

// readProvisionLogs reads a discobox's provisioning log stream: each status
// event to onStatus and each line to onLine, until the stream ends, ctx
// does, or either returns an error. Every string in what they are given was
// written by the discobox. A follow ends only with ctx: its stream ending,
// or going quiet, is an error.
func (a *App) readProvisionLogs(ctx context.Context, projectID, sandboxID string, query provisionLogQuery, onStatus func(provisionspec.Status) error, onLine func(provisionspec.LogRecord) error) error {
	parent := ctx
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	baseURL, httpClient, err := a.httpClient()
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/projects/" + url.PathEscape(projectID) + "/sandboxes/" + url.PathEscape(sandboxID) + "/agent/provision/logs"
	values := url.Values{}
	for _, item := range query.items {
		values.Add("item", item)
	}
	values.Set("tail", strconv.Itoa(query.tail))
	if query.run > 0 {
		values.Set("run", strconv.Itoa(query.run))
	}
	if query.follow {
		values.Set("follow", "true")
	}
	u.RawQuery = values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := httpClient.Do(req)
	var plain *plainStatusError
	switch {
	case errors.As(err, &plain) && plain.code == http.StatusNotFound && plain.body == "404 page not found":
		// The route is missing on the way: a proxy or an agent older than it.
		return errProvisionLogsUnsupported
	case errors.As(err, &plain):
		return &provisionLogsRefused{code: plain.code, message: terminalSafe(cmp.Or(plain.body, plain.status))}
	case err != nil:
		return fmt.Errorf("read the provisioning log: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		message := attachErrorMessage(body)
		if message == "" {
			message = resp.Status
		}
		return &provisionLogsRefused{code: resp.StatusCode, message: terminalSafe(message)}
	}
	var body io.Reader = resp.Body
	var idle *idleReader
	if query.follow {
		idle = &idleReader{r: resp.Body, idle: time.Duration(provisionLogsIdle.Load())}
		idle.timer = time.AfterFunc(idle.idle, func() { cancel(errProvisionLogsQuiet) })
		defer idle.timer.Stop()
		body = idle
	}
	// handlerFailed is a read ended by its handling of an event, which is
	// returned as it is: any other error is the stream's own.
	handlerFailed := false
	err = sse.Read(body, 1<<20, nil, func(_, event, data string) error {
		err := handleProvisionLogEvent(event, data, onStatus, onLine, idle)
		handlerFailed = err != nil
		return err
	})
	switch {
	case parent.Err() != nil:
		return nil
	case errors.Is(context.Cause(ctx), errProvisionLogsQuiet):
		return errProvisionLogsQuiet
	case err == nil && query.follow:
		return errProvisionLogsEnded
	case err != nil && !handlerFailed && query.follow:
		// The connection broke under the follow: the discobox stopped,
		// or a hop between went away.
		return fmt.Errorf("%w (%w)", errProvisionLogsEnded, err)
	case err != nil && !handlerFailed:
		return fmt.Errorf("read the provisioning log: %w", err)
	}
	return err
}

// handleProvisionLogEvent hands one of the stream's events to onStatus or
// onLine, the follow's idle clock stopped while it does.
func handleProvisionLogEvent(event, data string, onStatus func(provisionspec.Status) error, onLine func(provisionspec.LogRecord) error, idle *idleReader) error {
	if idle != nil {
		// A reader slow to take a line (a pager not scrolled) is not
		// the stream gone quiet: the wait is the stream's only while
		// nothing is being handled.
		idle.timer.Stop()
		defer idle.timer.Reset(idle.idle)
	}
	switch event {
	case provisionspec.LogEventStatus:
		var status provisionspec.Status
		if err := json.Unmarshal([]byte(data), &status); err != nil {
			return fmt.Errorf("read the provisioning log: %w", err)
		}
		return onStatus(status)
	case provisionspec.LogEventLine:
		var record provisionspec.LogRecord
		if err := json.Unmarshal([]byte(data), &record); err != nil {
			return fmt.Errorf("read the provisioning log: %w", err)
		}
		return onLine(record)
	case "error":
		var answer struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(data), &answer)
		return errors.New("read the provisioning log: " + terminalSafe(answer.Error))
	}
	return nil
}

// newProvisionCommand implements `discobox provision`: a discobox's
// provisioning items, and with -f their log (ADR 26-11-25-752 §7).
func (a *App) newProvisionCommand() *cobra.Command {
	var (
		items  []string
		follow bool
		tail   int
		run    int
	)
	cmd := &cobra.Command{
		Use:   "provision DISCOBOX",
		Short: "Show a discobox's provisioning, and follow its log",
		Long: `Show what a discobox provisions: each item (a feature such as core, node or
a harness), its state, how it was provisioned, when it started and how long it
took, the step it is on, and why it failed.

With -f, then print the items' log, every item's lines merged in time order,
and follow it until interrupted. --item reads one item's log (repeat it for
more), --tail says how many lines come before following (at most 10000, or
0 for every line kept), and --run reads only one provisioning run's lines. --item, --tail or
--run without -f prints those lines and stops.

The discobox keeps each item's current log and the one before it. A URL's
password or a token given as its user name, and the values of URL parameters
named like a credential, are replaced with REDACTED, but a credential printed any other way is shown as it
was: the log is not safe to share. A discobox that is not running cannot serve
its log; its last reported items are shown instead.`,
		Example: `  discobox provision mybox
  discobox provision mybox -f
  discobox provision mybox --item node --tail 0`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			if tail < 0 || tail > provisionspec.MaxLogTail {
				return fmt.Errorf("--tail must be from 0 to %d", provisionspec.MaxLogTail)
			}
			flags := cmd.Flags()
			lines := follow || flags.Changed("item") || flags.Changed("tail") || flags.Changed("run")
			printer := &provisionPrinter{cmd: cmd, json: a.output == "json", withItem: len(items) != 1}
			query := provisionLogQuery{items: items, tail: tail, run: run, follow: follow}
			if !lines {
				// The list alone: the stream's status, ahead of the least
				// of its lines there is to ask for, which is not read.
				query.tail, query.items = 1, nil
			}
			listed := false
			err = app.readProvisionLogs(cmd.Context(), projectID, sandboxID, query, func(status provisionspec.Status) error {
				if listed {
					return nil
				}
				listed = true
				if err := printer.items(status); err != nil {
					return err
				}
				if !lines {
					return errStopReading
				}
				return nil
			}, func(record provisionspec.LogRecord) error {
				if !lines {
					return errStopReading
				}
				return printer.line(record)
			})
			if errors.Is(err, errStopReading) {
				return nil
			}
			if provisionLogsUnavailable(err) {
				return app.provisionRecorded(cmd, printer, client, projectID, sandboxID, lines, err)
			}
			return err
		},
	}
	cmd.Flags().StringArrayVar(&items, "item", nil, "Read only this `ITEM`'s log; repeat for more")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Print the log and follow it until interrupted")
	cmd.Flags().IntVar(&tail, "tail", 200, "How many `LINES` of the log to print before following; 0 for every line kept")
	cmd.Flags().IntVar(&run, "run", 0, "Read only this provisioning `RUN`'s lines")
	return cmd
}

// errStopReading ends a stream once what was asked of it is read.
var errStopReading = errors.New("stop reading")

// provisionLogsUnavailable reports whether err is a discobox that cannot
// serve its provisioning log, so that what it last reported stands in: one
// that is not running, or one older than the log.
func provisionLogsUnavailable(err error) bool {
	var refused *provisionLogsRefused
	return errors.Is(err, errProvisionLogsUnsupported) || errors.As(err, &refused) && refused.code == http.StatusConflict
}

// recordedProvision is the provisioning a discobox last reported, as its
// record holds it.
func recordedProvision(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (provisionspec.Status, bool, error) {
	res, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return provisionspec.Status{}, false, err
	}
	sandbox, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return provisionspec.Status{}, false, err
	}
	status, ok := sandboxcreate.RecordedProvision(sandbox.Runtime)
	return status, ok, nil
}

// provisionRecorded lists what a discobox that cannot serve its log last
// reported, and says why there is no log: a failure when lines were asked
// for, a note when only the list was, which is printed.
func (a *App) provisionRecorded(cmd *cobra.Command, printer *provisionPrinter, client *apiclientgen.Client, projectID, sandboxID string, lines bool, why error) error {
	status, ok, err := recordedProvision(cmd.Context(), client, projectID, sandboxID)
	if err != nil {
		return err
	}
	if ok {
		if err := printer.items(status); err != nil {
			return err
		}
	}
	// The server's refusal of a box that is not running names it already;
	// a pool's, or another of the server's, may not.
	if !strings.Contains(why.Error(), sandboxID) {
		why = fmt.Errorf("discobox %s: %w", sandboxID, why)
	}
	if ok && !lines {
		_, err := fmt.Fprintf(cmd.ErrOrStderr(), "%v; listed what it last reported\n", why)
		return err
	}
	return why
}

// provisionPrinter prints a provisioning's items and its log lines, as a
// table and lines or as JSON.
type provisionPrinter struct {
	cmd      *cobra.Command
	json     bool
	withItem bool
}

func (p *provisionPrinter) items(status provisionspec.Status) error {
	if p.json {
		return writeTerminalSafeJSONLine(p.cmd, status)
	}
	_, err := io.WriteString(p.cmd.OutOrStdout(), sandboxcreate.ProvisionTable(status, time.Now()))
	return err
}

func (p *provisionPrinter) line(record provisionspec.LogRecord) error {
	if p.json {
		return writeTerminalSafeJSONLine(p.cmd, record)
	}
	at := "        "
	if !record.Time.IsZero() {
		at = record.Time.Local().Format(time.TimeOnly)
	}
	_, err := fmt.Fprintf(p.cmd.OutOrStdout(), "%s %s\n", at, sandboxcreate.ProvisionLogText(record, p.withItem))
	return err
}

// provisionWait is where a wait on a discobox's provisioning narrates: its
// line, the rows under it (nil off a terminal), and a line that stays.
type provisionWait struct {
	line   func(string)
	detail func([]string)
	print  func(format string, args ...any)
	// pick, when set, is the item whose log the rows show, "" for every
	// running one; it is given the items there are to pick from, before
	// each redraw. The console's wait has one; a terminal's has none.
	pick func(items []string) string
}

// statusLineWait narrates a wait on status: on a terminal, the provisioning
// log under the line; off one, the line alone (ADR 26-11-25-752 §7).
func statusLineWait(status *statusLine) provisionWait {
	wait := provisionWait{line: status.set}
	if status.tty {
		wait.detail, wait.print = status.setDetail, status.print
	}
	return wait
}

// provisionWaitLines is how many log lines a wait shows under its items.
const provisionWaitLines = 5

// provisionWaitRedraw is how often a wait redraws for its log: a step
// printing thousands of lines a second must not cost a redraw for each.
const provisionWaitRedraw = 200 * time.Millisecond

// followProvisionWait follows a discobox's provisioning log while a command
// waits on it, drawing the items readiness waits for and the last lines of
// their log, until ctx ends or readiness is decided. A blocking item that
// fails is told, with its last lines, in lines that stay; told is those
// items. It reports served false when the discobox could not serve the log.
func (a *App) followProvisionWait(ctx context.Context, projectID, sandboxID string, wait provisionWait) (told []string, served bool) {
	view := &sandboxcreate.ProvisionWait{Lines: provisionWaitLines}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var (
		mu    sync.Mutex
		dirty bool
	)
	redraw := func() {
		mu.Lock()
		if wait.pick != nil {
			if item := wait.pick(view.Pickable()); item != view.Item {
				view.Item, dirty = item, true
			}
		}
		rows, changed := view.Rows(time.Now()), dirty
		dirty = false
		mu.Unlock()
		if changed {
			wait.detail(rows)
		}
	}
	drawing := make(chan struct{})
	go func() {
		defer close(drawing)
		ticker := time.NewTicker(provisionWaitRedraw)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				redraw()
			}
		}
	}()
	err := a.readProvisionLogs(ctx, projectID, sandboxID, provisionLogQuery{tail: provisionWaitLines, follow: true}, func(status provisionspec.Status) error {
		mu.Lock()
		failed := view.Status(status)
		var lines []string
		for _, name := range failed {
			lines = append(lines, view.Failure(name)...)
		}
		ready := view.Ready()
		dirty = true
		mu.Unlock()
		if len(lines) > 0 && wait.print != nil {
			wait.print("%s", strings.Join(lines, "\n"))
			told = append(told, failed...)
		}
		if ready {
			stop()
		}
		return nil
	}, func(record provisionspec.LogRecord) error {
		mu.Lock()
		view.Line(record)
		dirty = true
		mu.Unlock()
		return nil
	})
	stop()
	<-drawing
	wait.detail(nil)
	return told, err == nil
}

// tellProvisionFailure tells on out, after a wait on a discobox ended in an
// error, each item readiness waited for that failed, with its error and
// last lines, but those the wait's follow already told: readiness fails at
// once, and the follow, a poll behind the log, has usually not seen it yet
// when the wait returns (ADR 26-11-25-752 §7). A discobox that cannot say,
// or that failed nothing, is told nothing.
func (a *App) tellProvisionFailure(ctx context.Context, out io.Writer, projectID, sandboxID string, told []string) {
	ctx, cancel := context.WithTimeout(ctx, provisionFailureWait)
	defer cancel()
	var status provisionspec.Status
	err := a.readProvisionLogs(ctx, projectID, sandboxID, provisionLogQuery{tail: 1}, func(read provisionspec.Status) error {
		status = read
		return errStopReading
	}, func(provisionspec.LogRecord) error { return errStopReading })
	if err != nil && !errors.Is(err, errStopReading) {
		return
	}
	for _, name := range sandboxcreate.ProvisionItems(status) {
		feature := status.Features[name]
		if feature.Async || feature.State != provisionspec.StateFailed || slices.Contains(told, name) {
			continue
		}
		view := &sandboxcreate.ProvisionWait{}
		view.Status(status)
		_ = a.readProvisionLogs(ctx, projectID, sandboxID, provisionLogQuery{items: []string{name}, tail: sandboxcreate.ProvisionFailureLines}, func(provisionspec.Status) error {
			return nil
		}, func(record provisionspec.LogRecord) error {
			view.Line(record)
			return nil
		})
		fmt.Fprintln(out, strings.Join(view.Failure(name), "\n"))
	}
}

// provisionFailureWait bounds what telling a failure may add to a command
// that has already failed.
const provisionFailureWait = 5 * time.Second
