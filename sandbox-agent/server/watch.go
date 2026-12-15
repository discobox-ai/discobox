package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/sse"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/store"
)

// The watch's event types (GET .../watch).
const (
	watchEventExecs = "execs"
	watchEventHook  = "hook"
)

// defaultWatchLive is how often a watch reads what its running execs'
// programs show: the title, the screen's change and the reported status,
// which no notification announces. It runs only while somebody watches.
const defaultWatchLive = 500 * time.Millisecond

// defaultWatchSpacing is the least time between two execs events: a burst of
// changes, a title redrawn many times a second, goes out as one.
const defaultWatchSpacing = 250 * time.Millisecond

// watchHookPage is how many hooks one read of the store takes while a watch
// catches up with what was recorded.
const watchHookPage = 100

// WatchSandboxAgent serves the sandbox's watch: every exec, whole, as an
// execs event first and again each time any of them changes, and each harness
// hook as a hook event once it is recorded, until the caller leaves.
func (h *handler) WatchSandboxAgent(ctx context.Context, _ sandboxapi.WatchSandboxAgentParams) (sandboxapi.WatchSandboxAgentOK, error) {
	pipeReader, pipeWriter := io.Pipe()
	go h.writeWatch(ctx, pipeWriter)
	return sandboxapi.WatchSandboxAgentOK{Data: pipeReader}, nil
}

// writeWatch writes the stream. Its exec list changes in two ways, and it
// learns of each its own way: a change to an exec's record (created,
// started, ended, deleted) is the store's ExecSignal, on which it reads the
// execs whole; what an exec's program shows is live in its shim and
// announced nowhere, so it reads that alone, on a tick it keeps while it
// runs.
func (h *handler) writeWatch(ctx context.Context, writer *io.PipeWriter) {
	live := cmp.Or(h.watchLive, defaultWatchLive)
	spacing := cmp.Or(h.watchSpacing, defaultWatchSpacing)
	ping := cmp.Or(h.watchPing, sse.PingEvery)

	// The signals and the hook cursor are taken before the first read, so a
	// change or a hook between the read and the loop still reaches it.
	// Without a store neither signal is ever closed.
	var (
		execChanged, hookRecorded <-chan struct{}
		hookCursor                time.Time
	)
	if h.store != nil {
		execChanged, hookRecorded = h.store.ExecSignal(), h.store.HarnessHookSignal()
		hookCursor = h.store.HarnessHookResumePoint()
	}
	list := h.execs.List()
	sent, err := h.writeWatchedExecs(writer, list, nil)
	if err != nil {
		_ = writer.CloseWithError(err)
		return
	}
	sentAt, wrote := time.Now(), time.Now()

	liveTick := time.NewTicker(live)
	defer liveTick.Stop()
	pingTimer := time.NewTimer(ping)
	defer pingTimer.Stop()
	// readRecords and readLive say what the next execs event must read: the
	// records whole, or only what their programs show. held is the timer
	// that sends it once spacing has passed since the last.
	var (
		readRecords, readLive bool
		held                  <-chan time.Time
	)
	for {
		select {
		case <-ctx.Done():
			_ = writer.Close()
			return
		case <-execChanged:
			execChanged = h.store.ExecSignal()
			readRecords = true
		case <-hookRecorded:
			hookRecorded = h.store.HarnessHookSignal()
			hookCursor, err = h.writeWatchHooks(ctx, writer, hookCursor)
			if err != nil {
				_ = writer.CloseWithError(err)
				return
			}
			wrote = time.Now()
		case <-liveTick.C:
			readLive = true
		case <-held:
			held = nil
		case <-pingTimer.C:
			if time.Since(wrote) >= ping {
				if _, err := io.WriteString(writer, ": ping\n\n"); err != nil {
					_ = writer.CloseWithError(err)
					return
				}
				wrote = time.Now()
			}
			pingTimer.Reset(ping - time.Since(wrote))
			continue
		}
		if !readRecords && !readLive || held != nil {
			continue
		}
		if wait := spacing - time.Since(sentAt); wait > 0 {
			held = time.After(wait)
			continue
		}
		if readRecords {
			list = h.execs.List()
		} else {
			list = h.execs.Live(ctx, list)
		}
		readRecords, readLive = false, false
		next, err := h.writeWatchedExecs(writer, list, sent)
		if err != nil {
			_ = writer.CloseWithError(err)
			return
		}
		if !bytes.Equal(next, sent) {
			sent, sentAt, wrote = next, time.Now(), time.Now()
		}
	}
}

// writeWatchedExecs sends the execs as an execs event, unless they encode as
// sent did: a read that found nothing new sends nothing. It returns the
// execs as encoded.
func (h *handler) writeWatchedExecs(writer io.Writer, list []execs.Exec, sent []byte) ([]byte, error) {
	var encoded bytes.Buffer
	encoded.WriteByte('[')
	for i, exec := range list {
		if i > 0 {
			encoded.WriteByte(',')
		}
		item, err := h.watchedExec(exec)
		if err != nil {
			return sent, err
		}
		encoded.Write(item)
	}
	encoded.WriteByte(']')
	if sent != nil && bytes.Equal(encoded.Bytes(), sent) {
		return sent, nil
	}
	observedAt, err := json.Marshal(time.Now().UTC())
	if err != nil {
		return sent, err
	}
	if _, err := fmt.Fprintf(writer, "event: %s\ndata: {\"observedAt\":%s,\"execs\":%s}\n\n", watchEventExecs, observedAt, encoded.Bytes()); err != nil {
		return sent, err
	}
	return encoded.Bytes(), nil
}

// watchedExec is an exec as the watch sends it, a WatchedExec: the exec as
// the listing has it, with what its program shows joined into the same
// object, so the listing's projection stays the one place an exec is made
// into its API shape.
func (h *handler) watchedExec(exec execs.Exec) ([]byte, error) {
	listed := h.sandboxExec(exec)
	base, err := listed.MarshalJSON()
	if err != nil {
		return nil, err
	}
	shows := struct {
		Title           string          `json:"title,omitempty"`
		ProgramStatus   json.RawMessage `json:"programStatus,omitempty"`
		ScreenChangedAt *time.Time      `json:"screenChangedAt,omitempty"`
	}{Title: exec.Title, ScreenChangedAt: exec.ScreenChangedAt}
	if exec.ProgramStatus != nil {
		status := sandboxAgentProgramStatus(*exec.ProgramStatus)
		if shows.ProgramStatus, err = status.MarshalJSON(); err != nil {
			return nil, err
		}
	}
	extra, err := json.Marshal(shows)
	if err != nil {
		return nil, err
	}
	if len(extra) <= 2 || len(base) < 2 || base[len(base)-1] != '}' {
		return base, nil
	}
	joined := append(base[:len(base)-1:len(base)-1], ',')
	return append(joined, extra[1:]...), nil
}

// writeWatchHooks sends each hook recorded after cursor as a hook event, in
// the order recorded, and returns the cursor past the last one sent. Hooks
// are stamped on the store's hook clock, which never hands out an instant
// twice, so the one just past a sent hook's stamp is past it alone.
func (h *handler) writeWatchHooks(ctx context.Context, writer io.Writer, cursor time.Time) (time.Time, error) {
	for {
		records, err := h.store.ListHarnessHooks(ctx, store.HarnessHookFilter{
			Since:     cursor.Add(time.Nanosecond),
			Ascending: true,
			Limit:     watchHookPage,
		})
		if err != nil {
			return cursor, err
		}
		for _, record := range records {
			hook := harnessHookLog(record)
			data, err := hook.MarshalJSON()
			if err != nil {
				return cursor, err
			}
			if _, err := fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", watchEventHook, data); err != nil {
				return cursor, err
			}
			cursor = record.CreatedAt
		}
		if len(records) < watchHookPage {
			return cursor, nil
		}
	}
}
