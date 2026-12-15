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
	"github.com/discobox-ai/discobox/pkg/sse"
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
// feature the box reports, never a path. Asked for no item, it reads every
// one, those the box comes to provision while it follows included: a box
// still fetching its bundles reports none yet.
func (h *handler) StreamSandboxProvisionLogs(ctx context.Context, params sandboxapi.StreamSandboxProvisionLogsParams) (sandboxapi.StreamSandboxProvisionLogsOK, error) {
	if h.provision == nil {
		return sandboxapi.StreamSandboxProvisionLogsOK{}, statusError{status: http.StatusConflict, message: "this sandbox has no provisioning"}
	}
	status := h.provision.Status()
	every := len(params.Item) == 0
	items := params.Item
	if every {
		items = slices.Sorted(maps.Keys(status.Features))
	}
	seen := make(map[string]bool, len(items))
	unique := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := status.Features[item]; !ok {
			return sandboxapi.StreamSandboxProvisionLogsOK{}, statusError{status: http.StatusBadRequest, message: fmt.Sprintf("the sandbox provisions no item %q", item)}
		}
		if !seen[item] {
			seen[item] = true
			unique = append(unique, item)
		}
	}
	tail := params.Tail.Or(defaultProvisionLogTail)
	if tail < 0 || tail > provisionspec.MaxLogTail {
		return sandboxapi.StreamSandboxProvisionLogsOK{}, statusError{status: http.StatusBadRequest, message: fmt.Sprintf("tail must be from 0 to %d", provisionspec.MaxLogTail)}
	}
	follow := provisionLogFollow{
		reader: &provision.LogReader{Dir: h.provisionLogs, Items: unique, Run: params.Run.Or(0)},
		status: status,
		tail:   tail,
		follow: params.Follow.Or(false),
		every:  every,
	}
	pipeReader, pipeWriter := io.Pipe()
	go h.writeProvisionLogs(ctx, pipeWriter, follow)
	return sandboxapi.StreamSandboxProvisionLogsOK{Data: pipeReader}, nil
}

// provisionLogFollow is one request for the provisioning log: its reader,
// the document as it stood when it came, and what it asked for. every is a
// request for every item, which reads each one the box comes to provision.
type provisionLogFollow struct {
	reader *provision.LogReader
	status provisionspec.Status
	tail   int
	follow bool
	every  bool
}

// writeProvisionLogs writes the stream: the status and the lines read, and
// when following, what comes after them.
func (h *handler) writeProvisionLogs(ctx context.Context, writer *io.PipeWriter, request provisionLogFollow) {
	reader := request.reader
	defer reader.Close()
	sent := request.status
	err := writeProvisionStatus(writer, sent)
	if err == nil {
		err = reader.Read(request.tail, func(record provisionspec.LogRecord) error {
			return writeSSE(writer, provisionspec.LogEventLine, record)
		})
	}
	if err != nil || !request.follow {
		if err != nil {
			_ = writeSSE(writer, "error", map[string]string{"error": err.Error()})
		}
		_ = writer.CloseWithError(err)
		return
	}
	reading := make(map[string]bool, len(reader.Items))
	for _, item := range reader.Items {
		reading[item] = true
	}
	poll := h.provisionLogPoll
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	// A log nothing is written to is pinged, as the event stream is: a reader
	// takes a stream quiet for sse.QuietAfter as dead.
	ping := h.provisionLogPing
	if ping <= 0 {
		ping = sse.PingEvery
	}
	wrote := time.Now()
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
		if request.every {
			for _, item := range slices.Sorted(maps.Keys(status.Features)) {
				if !reading[item] {
					reading[item] = true
					reader.Add(item, status.Run)
				}
			}
		}
		records, err := reader.Next()
		if err != nil {
			_ = writeSSE(writer, "error", map[string]string{"error": err.Error()})
			_ = writer.Close()
			return
		}
		err = writeProvisionRecords(writer, records)
		if len(records) > 0 {
			wrote = time.Now()
		}
		if err == nil && !reflect.DeepEqual(status, sent) {
			err, sent, wrote = writeProvisionStatus(writer, status), status, time.Now()
		}
		if err == nil && time.Since(wrote) >= ping {
			_, err = io.WriteString(writer, ": ping\n\n")
			wrote = time.Now()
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
