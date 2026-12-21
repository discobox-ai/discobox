// Package diagnosticoutbox keeps the diagnostic snapshots a pool has taken
// until the control plane has them (ADR 26-12-12-243 §4). Each is one file in
// the pool's durable data, written before it is sent, so a restart of the
// agent, its container or its host loses none.
package diagnosticoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/pool-agent/handover"
)

const (
	// keptPerSandbox is how many of a sandbox's newest snapshots wait to be
	// sent, beside the newest that began a run of failures.
	keptPerSandbox = 3
	// maxBytes bounds the whole outbox.
	maxBytes = 16 << 20
	// keptFor is how long a snapshot the control plane does not take is
	// retried.
	keptFor = 24 * time.Hour
	// sendTimeout bounds one post.
	sendTimeout = 30 * time.Second
	// markWait bounds taking an entry's writing mark, which nothing else
	// holds.
	markWait = 5 * time.Second
	// idleLook is how often an outbox with nothing due is listed again:
	// another agent of the pool writes to it without telling this one.
	idleLook = 30 * time.Second
	// firstRetry and lastRetry pace a snapshot that was not taken.
	firstRetry = 5 * time.Second
	lastRetry  = 5 * time.Minute

	entrySuffix   = ".json"
	writingSuffix = ".writing"
	firstName     = "first"
	laterName     = "later"
)

// Outbox is a pool's outbox. Both agents of a handover write to it, and the
// one that holds its lock sends from it.
type Outbox struct {
	dir string
	// lock is the file the sending agent holds, in the pool's lock tree.
	lock string
	// wrote wakes the sender once an entry is ready.
	wrote chan struct{}
	// mu orders this process's prunes.
	mu sync.Mutex
}

// New is the outbox in dir, sent by the process that holds lock.
func New(dir, lock string) *Outbox {
	return &Outbox{dir: dir, lock: lock, wrote: make(chan struct{}, 1)}
}

// Entry is a snapshot still being taken: it is in the outbox, and is not sent
// until Finish.
type Entry struct {
	outbox *Outbox
	path   string
	mark   *handover.Lock
}

// Begin writes a snapshot's first version. Its writing mark is held from
// before the entry exists until Finish, or until this process exits, and the
// sender leaves an entry whose mark is held: the control plane keeps the first
// post of an ID, and must not get this version while the whole one is coming.
func (o *Outbox) Begin(document sandboxdiagnostic.Document) (*Entry, error) {
	if !sandboxdiagnostic.ValidID(document.ID) || document.SandboxID == "" || strings.ContainsAny(document.SandboxID, `./\`) {
		return nil, fmt.Errorf("diagnostic snapshot %q of sandbox %q cannot name a file", document.ID, document.SandboxID)
	}
	if err := os.MkdirAll(o.dir, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), markWait)
	defer cancel()
	mark, err := handover.Mark(ctx, o.writingPath(document.ID))
	if err != nil {
		return nil, fmt.Errorf("mark diagnostic snapshot %s as being written: %w", document.ID, err)
	}
	name := laterName
	if document.First {
		name = firstName
	}
	entry := &Entry{
		outbox: o,
		path:   filepath.Join(o.dir, document.ID+"."+document.SandboxID+"."+name+entrySuffix),
		mark:   mark,
	}
	if err := entry.write(document); err != nil {
		entry.release()
		return nil, err
	}
	return entry, nil
}

// Finish replaces the entry with the whole snapshot and lets it be sent. One
// that cannot be replaced is sent as Begin wrote it.
func (e *Entry) Finish(document sandboxdiagnostic.Document) error {
	defer e.release()
	return e.write(document)
}

func (e *Entry) write(document sandboxdiagnostic.Document) error {
	document.Bound()
	data, err := json.Marshal(document)
	if err != nil {
		return err
	}
	if err := fsdurable.WriteFile(e.path, data, 0o600); err != nil {
		return fmt.Errorf("write diagnostic snapshot %s: %w", document.ID, err)
	}
	e.outbox.prune()
	return nil
}

func (e *Entry) release() {
	path := e.mark.Path()
	_ = e.mark.Release()
	_ = handover.Remove(path)
	select {
	case e.outbox.wrote <- struct{}{}:
	default:
	}
}

func (o *Outbox) writingPath(id string) string {
	return filepath.Join(o.dir, id+writingSuffix)
}

// file is one entry as its name describes it.
type file struct {
	path, id, sandboxID string
	first               bool
	size                int64
	written             time.Time
}

// files are the outbox's entries, oldest first.
func (o *Outbox) files() ([]file, error) {
	entries, err := os.ReadDir(o.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []file
	for _, entry := range entries {
		parts := strings.Split(entry.Name(), ".")
		if len(parts) != 4 || "."+parts[3] != entrySuffix || !sandboxdiagnostic.ValidID(parts[0]) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		files = append(files, file{
			path: filepath.Join(o.dir, entry.Name()), id: parts[0], sandboxID: parts[1],
			first: parts[2] == firstName, size: info.Size(), written: info.ModTime(),
		})
	}
	slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.id, b.id) })
	return files, nil
}

// Pending are a sandbox's snapshots still in the outbox, oldest first. One
// that cannot be read is left out.
func (o *Outbox) Pending(sandboxID string) ([]sandboxdiagnostic.Document, error) {
	files, err := o.files()
	if err != nil {
		return nil, err
	}
	var documents []sandboxdiagnostic.Document
	for _, file := range files {
		if file.sandboxID != sandboxID {
			continue
		}
		if document, ok := read(file.path); ok {
			documents = append(documents, document)
		}
	}
	return documents, nil
}

// Sandboxes are the sandboxes with a snapshot in the outbox.
func (o *Outbox) Sandboxes() ([]string, error) {
	files, err := o.files()
	if err != nil {
		return nil, err
	}
	var sandboxes []string
	for _, file := range files {
		if !slices.Contains(sandboxes, file.sandboxID) {
			sandboxes = append(sandboxes, file.sandboxID)
		}
	}
	return sandboxes, nil
}

func read(path string) (sandboxdiagnostic.Document, bool) {
	var document sandboxdiagnostic.Document
	data, err := os.ReadFile(path) //nolint:gosec // G304: an entry this package listed
	if err != nil || json.Unmarshal(data, &document) != nil {
		return sandboxdiagnostic.Document{}, false
	}
	return document, true
}

// prune drops what the outbox does not keep.
func (o *Outbox) prune() {
	o.mu.Lock()
	defer o.mu.Unlock()
	files, err := o.files()
	if err != nil {
		slog.Warn("list the diagnostic snapshots waiting to be sent", "error", err)
		return
	}
	for _, file := range dropped(files) {
		slog.Warn("dropped a diagnostic snapshot that was not sent: the outbox is full", "sandboxId", file.sandboxID, "diagnosticId", file.id)
		o.remove(file)
	}
}

// dropped are the files, of files oldest first, past what the outbox keeps:
// each sandbox's newest keptPerSandbox and its newest first; then, while the
// whole is over maxBytes, the oldest that is not a first, then the oldest
// first.
func dropped(files []file) []file {
	var drop, kept []file
	held, first := map[string]int{}, map[string]bool{}
	var total int64
	for i := len(files) - 1; i >= 0; i-- {
		file := files[i]
		if held[file.sandboxID] >= keptPerSandbox && (!file.first || first[file.sandboxID]) {
			drop = append(drop, file)
			continue
		}
		held[file.sandboxID]++
		first[file.sandboxID] = first[file.sandboxID] || file.first
		total += file.size
		kept = append(kept, file)
	}
	slices.Reverse(kept)
	for _, firsts := range []bool{false, true} {
		for _, file := range kept {
			if total <= maxBytes {
				return drop
			}
			if file.first == firsts {
				total -= file.size
				drop = append(drop, file)
			}
		}
	}
	return drop
}

func (o *Outbox) remove(file file) {
	if err := os.Remove(file.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("remove a diagnostic snapshot from the outbox", "diagnosticId", file.id, "error", err)
	}
}

// RefusedError is the control plane's final refusal of a snapshot, by its
// problem type (sandboxdiagnostic.ErrorTypeNotHosted and the rest): the
// snapshot is dropped. After any other error it is sent again.
type RefusedError struct {
	Type   string
	Detail string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("the control plane refused the diagnostic snapshot (%s): %s", e.Type, e.Detail)
}

// retry is when an entry that was not taken is sent again.
type retry struct {
	at    time.Time
	after time.Duration
}

// Send sends the outbox's snapshots, oldest first, until ctx ends. It waits to
// hold the outbox's lock first, so that during a handover one agent sends.
func (o *Outbox) Send(ctx context.Context, logger *slog.Logger, send func(context.Context, sandboxdiagnostic.Document) error) {
	lock, err := handover.Acquire(ctx, o.lock)
	if err != nil {
		if ctx.Err() == nil {
			logger.Error("lock the outbox of diagnostic snapshots; none are sent", "error", err)
		}
		return
	}
	defer func() { _ = lock.Release() }()
	retries := map[string]retry{}
	for ctx.Err() == nil {
		wait := o.sendDue(ctx, logger, send, retries)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-o.wrote:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// sendDue sends every entry due now, and returns how long until the next.
func (o *Outbox) sendDue(ctx context.Context, logger *slog.Logger, send func(context.Context, sandboxdiagnostic.Document) error, retries map[string]retry) time.Duration {
	files, err := o.files()
	if err != nil {
		logger.Warn("list the diagnostic snapshots waiting to be sent", "error", err)
		return idleLook
	}
	listed := make(map[string]bool, len(files))
	wait := idleLook
	for _, file := range files {
		if ctx.Err() != nil {
			return wait
		}
		listed[file.id] = true
		if due := time.Until(retries[file.id].at); due > 0 {
			wait = min(wait, due)
			continue
		}
		writing, err := handover.Held(o.writingPath(file.id))
		if err != nil || writing {
			// Its Finish wakes this process; another's is seen at the next
			// look.
			wait = min(wait, firstRetry)
			continue
		}
		if again, ok := o.sendOne(ctx, logger, file, send, retries[file.id].after); ok {
			retries[file.id] = again
			wait = min(wait, again.after)
		} else {
			delete(retries, file.id)
		}
	}
	for id := range retries {
		if !listed[id] {
			delete(retries, id)
		}
	}
	return wait
}

// sendOne sends one entry and drops it once nothing more is to be done with
// it. It answers when to send it again, if it is.
func (o *Outbox) sendOne(ctx context.Context, logger *slog.Logger, file file, send func(context.Context, sandboxdiagnostic.Document) error, waited time.Duration) (retry, bool) {
	logger = logger.With("sandboxId", file.sandboxID, "diagnosticId", file.id)
	done := func() (retry, bool) {
		o.remove(file)
		// Left by a process that exited while it wrote the entry.
		_ = handover.Remove(o.writingPath(file.id))
		return retry{}, false
	}
	document, ok := read(file.path)
	if !ok {
		if _, err := os.Stat(file.path); errors.Is(err, os.ErrNotExist) {
			return retry{}, false
		}
		logger.Error("dropped a diagnostic snapshot that cannot be read")
		return done()
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	err := send(sendCtx, document)
	if err == nil {
		return done()
	}
	if refused := (*RefusedError)(nil); errors.As(err, &refused) {
		if refused.Type == sandboxdiagnostic.ErrorTypeNotHosted {
			logger.Info("dropped a diagnostic snapshot of a sandbox this pool no longer hosts", "error", err)
		} else {
			logger.Error("dropped a diagnostic snapshot the control plane refused", "error", err)
		}
		return done()
	}
	if time.Since(file.written) >= keptFor {
		logger.Error("dropped a diagnostic snapshot that could not be sent", "after", keptFor, "error", err)
		return done()
	}
	after := min(max(waited*2, firstRetry), lastRetry)
	logger.Warn("a diagnostic snapshot was not taken; it is sent again", "retryIn", after, "error", err)
	return retry{at: time.Now().Add(after), after: after}, true
}
