package sandboxcreate

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// What a client shows of a discobox's provisioning log (ADR 26-11-25-752
// §§7–8): its items with their state and times, and the lines of their log.
// Every string here was written by the discobox, and is escaped on its way
// out of this file.

// ProvisionItems is the document's items in the order they are shown: by
// name.
func ProvisionItems(status provisionspec.Status) []string {
	return slices.Sorted(maps.Keys(status.Features))
}

// ProvisionTable is the item list both frontends show, escaped: a row per
// item, with its state and how it was provisioned, when it started, how long
// it took or has taken, and its step and progress while it runs, its error
// once it failed, or why it is off. A discobox with no items is told in a
// sentence: one whose provisioning has not started yet, fetching what it
// provisions, has none to report so far.
func ProvisionTable(status provisionspec.Status, now time.Time) string {
	if len(status.Features) == 0 {
		if !status.State.Done() {
			return "the discobox has not started provisioning yet\n"
		}
		return "the discobox provisions nothing: its tools are its image's\n"
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	_, _ = io.WriteString(w, "ITEM\tSTATE\tHOW\tSTARTED\tTOOK\tSTEP / ERROR\n")
	for _, row := range provisionItemRows(status, now) {
		_, _ = io.WriteString(w, strings.Join([]string{row.name, row.state, dash(row.how), dash(row.started), dash(row.took), row.detail}, "\t")+"\n")
	}
	_ = w.Flush()
	return b.String()
}

// dash stands in for a column with nothing to say.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// provisionItemRow is one item of the list, escaped.
type provisionItemRow struct {
	name, state, how, started, took, detail string
}

func provisionItemRows(status provisionspec.Status, now time.Time) []provisionItemRow {
	rows := make([]provisionItemRow, 0, len(status.Features))
	for _, name := range ProvisionItems(status) {
		feature := status.Features[name]
		row := provisionItemRow{name: OneLine(name), state: OneLine(string(feature.State)), how: OneLine(string(feature.How))}
		if feature.Async && !feature.State.Done() {
			row.state += " (background)"
		}
		if !feature.StartedAt.IsZero() {
			row.started = feature.StartedAt.Local().Format(time.TimeOnly)
			end := feature.EndedAt
			if end.IsZero() || end.Before(feature.StartedAt) {
				end = now
			}
			row.took = end.Sub(feature.StartedAt).Truncate(time.Second).String()
		}
		switch feature.State {
		case provisionspec.StateFailed:
			row.detail = OneLine(feature.Error)
		case provisionspec.StateOff:
			row.detail = OneLine(feature.Reason)
		case provisionspec.StatePending, provisionspec.StateProvisioning:
			row.detail = provisionStepText(feature, now)
		}
		rows = append(rows, row)
	}
	return rows
}

// provisionStepText is a running item's step, how long it has run, and how
// far it has got.
func provisionStepText(feature provisionspec.FeatureStatus, now time.Time) string {
	if feature.Step == "" {
		return ""
	}
	text := OneLine(feature.Step)
	if !feature.StepStartedAt.IsZero() {
		if took := now.Sub(feature.StepStartedAt).Truncate(time.Second); took >= time.Second {
			text += " (" + took.String() + ")"
		}
	}
	if progress := ProgressText(feature.Progress, now); progress != "" {
		text += ": " + progress
	}
	return text
}

// ProvisionLogText is one log line as a client shows it: the item it is of
// when several are shown, and the agent's own lines marked as such. A line a
// progress meter rewrote with carriage returns shows what it said last.
func ProvisionLogText(record provisionspec.LogRecord, withItem bool) string {
	text := record.Text
	if i := strings.LastIndexByte(strings.TrimRight(text, "\r"), '\r'); i >= 0 {
		text = text[i+1:]
	}
	text = OneLine(text)
	if record.Stream == provisionspec.LogAgent {
		if record.Step != "" {
			text = "-- " + OneLine(record.Step) + ": " + text
		} else {
			text = "-- " + text
		}
	}
	if withItem {
		text = OneLine(record.Item) + " | " + text
	}
	return text
}

// ProvisionWait is what a client waiting on a discobox's provisioning shows
// under its line (ADR 26-11-25-752 §7): each item readiness waits for that
// is not ready yet, and the last lines of the log of those running. It is fed
// the provisioning log stream's events.
type ProvisionWait struct {
	// Lines is how many log lines it shows.
	Lines int
	// Item, when set, is the only item whose log it shows; otherwise every
	// running item's.
	Item string

	status provisionspec.Status
	// recent is the last lines of every blocking item, and byItem each one's
	// own, kept to tell of one that failed.
	recent []provisionspec.LogRecord
	byItem map[string][]provisionspec.LogRecord
}

// ProvisionFailureLines is how many of a failed item's lines are told with
// its error.
const ProvisionFailureLines = 10

// Status takes the document's status, and reports each item readiness waits
// for that has failed since the last.
func (w *ProvisionWait) Status(status provisionspec.Status) (failed []string) {
	for _, name := range ProvisionItems(status) {
		feature := status.Features[name]
		if feature.Async || feature.State != provisionspec.StateFailed {
			continue
		}
		if previous, ok := w.status.Features[name]; ok && previous.State == provisionspec.StateFailed {
			continue
		}
		failed = append(failed, name)
	}
	w.status = status
	return failed
}

// Ready reports whether what readiness waits for is in place, or failed:
// there is nothing left to wait for.
func (w *ProvisionWait) Ready() bool {
	return w.status.Ready || w.status.State == provisionspec.StateFailed
}

// Line takes one of the log's lines.
func (w *ProvisionWait) Line(record provisionspec.LogRecord) {
	if feature, ok := w.status.Features[record.Item]; ok && feature.Async {
		return
	}
	if w.byItem == nil {
		w.byItem = map[string][]provisionspec.LogRecord{}
	}
	w.byItem[record.Item] = appendBounded(w.byItem[record.Item], record, ProvisionFailureLines)
	w.recent = appendBounded(w.recent, record, max(w.Lines, 1)*4)
}

func appendBounded(records []provisionspec.LogRecord, record provisionspec.LogRecord, limit int) []provisionspec.LogRecord {
	records = append(records, record)
	if len(records) > limit {
		records = slices.Delete(records, 0, len(records)-limit)
	}
	return records
}

// waitedOn reports whether the wait draws an item: one readiness waits for
// that is not ready.
func waitedOn(feature provisionspec.FeatureStatus) bool {
	return !feature.Async && feature.State != provisionspec.StateReady && feature.State != provisionspec.StateOff
}

// Pickable is the items whose log Item may pick: those the rows show.
func (w *ProvisionWait) Pickable() []string {
	var items []string
	for _, name := range ProvisionItems(w.status) {
		if waitedOn(w.status.Features[name]) {
			items = append(items, name)
		}
	}
	return items
}

// Rows is what is drawn under the wait's line, escaped: a row per item
// readiness waits for that is not ready, and beneath them the last lines of
// the log of those running, or of Item alone.
func (w *ProvisionWait) Rows(now time.Time) []string {
	var rows []string
	running := map[string]bool{}
	for _, name := range w.Pickable() {
		feature := w.status.Features[name]
		// Every field the box wrote is escaped as the row is built, the
		// state too: nothing holds it to the states there are.
		row := fmt.Sprintf("  %s  %s", OneLine(name), OneLine(string(feature.State)))
		if detail := provisionStepText(feature, now); detail != "" {
			row += "  " + detail
		}
		rows = append(rows, row)
		running[name] = feature.State == provisionspec.StateProvisioning
	}
	var lines []string
	for _, record := range slices.Backward(w.recent) {
		if len(lines) == w.Lines {
			break
		}
		if w.Item != "" && record.Item != w.Item || w.Item == "" && !running[record.Item] {
			continue
		}
		lines = append(lines, "    "+ProvisionLogText(record, w.Item == ""))
	}
	slices.Reverse(lines)
	return append(rows, lines...)
}

// Failure is what is told of an item readiness waited for that failed: its
// last lines and its error, escaped.
func (w *ProvisionWait) Failure(name string) []string {
	feature := w.status.Features[name]
	lines := []string{fmt.Sprintf("%s failed to provision: %s", OneLine(name), OneLine(feature.Error))}
	for _, record := range w.byItem[name] {
		lines = append(lines, "  "+ProvisionLogText(record, false))
	}
	return lines
}
