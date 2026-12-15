package gitcache

import (
	"context"
	"log/slog"
	"time"

	"github.com/discobox-ai/discobox/pkg/gitprogress"
)

// pullTrace times one pull or refresh and logs it: a line as it starts, and
// one as it ends with how long it waited for each lock, how long each step
// took and how much it moved. A source slow to reach its sandbox is then read
// from the pool's journal, step by step, rather than reproduced (#2261).
//
// It is used by one goroutine at a time: the pull's own, and the goroutine
// reading git's progress, which ends before fetch returns. Its methods do
// nothing on a nil trace, so a shared helper that a pull and a push both call
// takes one only from the pull.
type pullTrace struct {
	op      string
	attrs   []any
	started time.Time
	mark    time.Time
	steps   []any
	counts  []any
	// sharedWait is how long the pull waited for the cache's shared-write
	// lock, over every time it took it.
	sharedWait time.Duration
	// received is the most git said it received: objects and, once the
	// fetch is slow enough to show a throughput, bytes.
	received gitprogress.Progress
	// fetchError is why the fetch from the remote failed, which the pull
	// answers with a status rather than an error.
	fetchError string
}

// startPullTrace logs the start of op ("pull" or "refresh") of key for one
// source of one sandbox and starts its clock.
func startPullTrace(ctx context.Context, op, key, sandboxID, slug string) *pullTrace {
	now := time.Now()
	t := &pullTrace{
		op:      op,
		attrs:   []any{"sandboxId", sandboxID, "slug", slug, "cacheKey", key},
		started: now,
		mark:    now,
	}
	slog.InfoContext(ctx, "git cache "+op+" started", t.attrs...)
	return t
}

// step records the step that just ended under name: how long it took since
// the one before it ended.
func (t *pullTrace) step(name string) {
	if t == nil {
		return
	}
	now := time.Now()
	t.steps = append(t.steps, slog.Duration(name, now.Sub(t.mark)))
	t.mark = now
}

// count records how many of something a step moved.
func (t *pullTrace) count(name string, n int) {
	if t == nil {
		return
	}
	t.counts = append(t.counts, slog.Int(name, n))
}

// shared records whether the pull read a fetch another pull ran
// (fetchRemote).
func (t *pullTrace) shared(joined bool) {
	if t == nil {
		return
	}
	t.counts = append(t.counts, slog.Bool("sharedFetch", joined))
}

// merge takes the steps, counts and lock waits of a fetch run for this pull
// (fetchFlight) as its own, its clock going on from now.
func (t *pullTrace) merge(fetch *pullTrace) {
	if t == nil || fetch == nil {
		return
	}
	t.steps = append(t.steps, fetch.steps...)
	t.counts = append(t.counts, fetch.counts...)
	t.sharedWait += fetch.sharedWait
	if fetch.fetchError != "" {
		t.fetchError = fetch.fetchError
	}
	t.mark = time.Now()
}

// waitedShared adds a wait for the cache's shared-write lock.
func (t *pullTrace) waitedShared(waited time.Duration) {
	if t == nil {
		return
	}
	t.sharedWait += waited
}

// fetchFailed records why the fetch from the remote failed.
func (t *pullTrace) fetchFailed(err error) {
	if t == nil || err == nil {
		return
	}
	t.fetchError = err.Error()
}

// progress is report, recording what git received on the way.
func (t *pullTrace) progress(report func(gitprogress.Progress)) func(gitprogress.Progress) {
	return func(progress gitprogress.Progress) {
		if progress.Stage == gitprogress.Receiving {
			t.received.Objects = max(t.received.Objects, progress.Objects)
		}
		t.received.Bytes = max(t.received.Bytes, progress.Bytes)
		if report != nil {
			report(progress)
		}
	}
}

// finish logs the end of the pull: the status it answered and any error,
// how long it took in all and step by step, and what it moved.
func (t *pullTrace) finish(ctx context.Context, status string, err error) {
	attrs := append([]any{}, t.attrs...)
	attrs = append(attrs,
		"status", status,
		"took", time.Since(t.started),
		slog.Group("steps", t.steps...),
		"sharedLockWait", t.sharedWait,
		"objectsReceived", t.received.Objects,
		"bytesReceived", t.received.Bytes,
	)
	attrs = append(attrs, t.counts...)
	if t.fetchError != "" {
		attrs = append(attrs, "fetchError", t.fetchError)
	}
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
		attrs = append(attrs, "error", err)
	}
	slog.Log(ctx, level, "git cache "+t.op+" finished", attrs...)
}
