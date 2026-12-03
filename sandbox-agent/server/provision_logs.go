package server

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/sandbox-agent/provision"
)

// defaultProvisionLogTail is how many lines the provisioning log route sends
// before following when the caller names no tail, as a snapshot build's log
// route does.
const defaultProvisionLogTail = 200

// StreamSandboxProvisionLogs serves the box's provisioning log (ADR
// 26-11-25-752 §4): the document's status, then the lines of the items asked
// for, merged in time order and redacted (§5), and with follow, each new
// line and each change of the document until the caller leaves. It reads
// only the feature logs of the agent's own log directory, and an item is a
// feature the box reports, never a path.
func (h *handler) StreamSandboxProvisionLogs(ctx context.Context, params sandboxapi.StreamSandboxProvisionLogsParams) (sandboxapi.StreamSandboxProvisionLogsOK, error) {
	if h.provision == nil {
		return sandboxapi.StreamSandboxProvisionLogsOK{}, statusError{status: http.StatusConflict, message: "this sandbox has no provisioning"}
	}
	status := h.provision.Status()
	items := params.Item
	if len(items) == 0 {
		items = slices.Sorted(maps.Keys(status.Features))
	}
	for _, item := range items {
		if _, ok := status.Features[item]; !ok {
			return sandboxapi.StreamSandboxProvisionLogsOK{}, statusError{status: http.StatusBadRequest, message: fmt.Sprintf("the sandbox provisions no item %q", item)}
		}
	}
	items = slices.Compact(items)
	tail := params.Tail.Or(defaultProvisionLogTail)
	if tail < 0 {
		return sandboxapi.StreamSandboxProvisionLogsOK{}, statusError{status: http.StatusBadRequest, message: "tail cannot be negative"}
	}
	reader := &provision.LogReader{Dir: h.provisionLogs, Items: items, Run: params.Run.Or(0)}
	records, err := reader.Read(tail)
	if err != nil {
		reader.Close()
		return sandboxapi.StreamSandboxProvisionLogsOK{}, fmt.Errorf("read the provisioning log: %w", err)
	}
	pipeReader, pipeWriter := io.Pipe()
	go h.writeProvisionLogs(ctx, pipeWriter, reader, status, records, params.Follow.Or(false))
	return sandboxapi.StreamSandboxProvisionLogsOK{Data: pipeReader}, nil
}

// writeProvisionLogs writes the stream: the status and the lines read, and
// when following, what comes after them.
func (h *handler) writeProvisionLogs(ctx context.Context, writer *io.PipeWriter, reader *provision.LogReader, status provisionspec.Status, records []provisionspec.LogRecord, follow bool) {
	defer reader.Close()
	err := writeProvisionStatus(writer, status)
	sent := status
	if err == nil {
		err = writeProvisionRecords(writer, records)
	}
	if err != nil || !follow {
		_ = writer.CloseWithError(err)
		return
	}
	poll := h.provisionLogPoll
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = writer.Close()
			return
		case <-ticker.C:
		}
		// The document is read before the lines and sent after them, so a
		// change of it reaches the client behind every line written before
		// it: a feature that failed comes after its step's last output and
		// the agent's note of the failure, which the client tells with it.
		// The document is compared rather than waited on (Tracker.Changes):
		// that never moves on a step, which the client draws.
		status := h.provision.Status()
		records, err := reader.Next()
		if err != nil {
			_ = writeSSE(writer, "error", map[string]string{"error": err.Error()})
			_ = writer.Close()
			return
		}
		err = writeProvisionRecords(writer, records)
		if err == nil && !reflect.DeepEqual(status, sent) {
			err, sent = writeProvisionStatus(writer, status), status
		}
		if err != nil {
			_ = writer.CloseWithError(err)
			return
		}
	}
}

// writeProvisionStatus sends the document as a status event, as the status
// report carries it.
func writeProvisionStatus(writer io.Writer, status provisionspec.Status) error {
	report := sandboxAgentProvisionStatus(status)
	data, err := report.MarshalJSON()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", provisionspec.LogEventStatus, data)
	return err
}

func writeProvisionRecords(writer io.Writer, records []provisionspec.LogRecord) error {
	for _, record := range records {
		if err := writeSSE(writer, provisionspec.LogEventLine, record); err != nil {
			return err
		}
	}
	return nil
}

// flushEachWrite sends what a handler writes as it writes it.
func flushEachWrite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(flushingWriter{ResponseWriter: w, controller: http.NewResponseController(w)}, r)
	})
}

type flushingWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
}

func (w flushingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}

func (w flushingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
