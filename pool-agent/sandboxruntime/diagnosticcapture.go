package sandboxruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/pkg/version"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/diagnosticoutbox"
	"github.com/discobox-ai/discobox/pool-agent/handover"
)

// captureTimeout bounds what a snapshot asks of the provider and the guest,
// and so how much longer than its operation a snapshot keeps the power lock
// (ADR 26-12-12-243 §3). A variable so tests can shorten it.
var captureTimeout = 30 * time.Second

// diagnosticRepeat is how long an outcome like one already captured names that
// capture rather than take another.
const diagnosticRepeat = 10 * time.Minute

// diagnosticsRecordName is, per sandbox, what the pool has captured of it, in
// the sandbox's tree.
const diagnosticsRecordName = "diagnostics.json"

// diagnosticsRecord is a sandbox's captures, as the next outcome reads them.
//
// An operation writes it holding the sandbox's power lock; SendDiagnostics
// brings it up to the outbox with none, and diagnosticsMu orders the two
// within a process. Across the two agents of a handover a write can be lost,
// which costs one snapshot more than needed or one marked first twice.
type diagnosticsRecord struct {
	// Last is the newest capture recorded here.
	Last string `json:"last,omitempty"`
	// Open is that the sandbox has not been brought up since a capture: the
	// next is not the first of its run of failures.
	Open bool `json:"open,omitempty"`
	// Captures holds the latest capture of each key (captureKey).
	Captures map[string]capture `json:"captures,omitempty"`
}

type capture struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

// captureKey is what makes one outcome a repeat of another.
func captureKey(operation sandboxdiagnostic.Operation) string {
	return strings.Join([]string{operation.Kind, operation.Outcome, operation.Step, operation.ProblemType}, "|")
}

// diagnosticOutbox is the pool's outbox of diagnostic snapshots.
func (r *sandboxCore) diagnosticOutbox() *diagnosticoutbox.Outbox {
	r.outboxOnce.Do(func() {
		r.outbox = diagnosticoutbox.New(
			r.root.PoolDiagnostics(r.projectID, r.poolID),
			filepath.Join(r.root.PoolLocks(r.projectID, r.poolID), "diagnostics.outbox"))
	})
	return r.outbox
}

func (r *sandboxCore) diagnosticsRecordPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), diagnosticsRecordName)
}

// readDiagnostics is the sandbox's record, with every capture the outbox holds
// that it does not name: an entry is written before the record, so a process
// that exited between the two left the record short. The caller holds
// diagnosticsMu.
func (r *sandboxCore) readDiagnostics(sandboxID string) (diagnosticsRecord, bool) {
	var record diagnosticsRecord
	data, err := os.ReadFile(r.diagnosticsRecordPath(sandboxID))
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("read what a sandbox's diagnostic snapshots recorded; starting again", "sandboxId", sandboxID, "error", err)
		record = diagnosticsRecord{}
	}
	pending, err := r.diagnosticOutbox().Pending(sandboxID)
	if err != nil {
		slog.Warn("read a sandbox's diagnostic snapshots still to be sent", "sandboxId", sandboxID, "error", err)
	}
	replayed := false
	for _, document := range pending {
		if document.ID > record.Last {
			record.add(document)
			replayed = true
		}
	}
	return record, replayed
}

func (d *diagnosticsRecord) add(document sandboxdiagnostic.Document) {
	if d.Captures == nil {
		d.Captures = map[string]capture{}
	}
	for key, earlier := range d.Captures {
		if document.At.Sub(earlier.At) >= diagnosticRepeat {
			delete(d.Captures, key)
		}
	}
	d.Last, d.Open = document.ID, true
	d.Captures[captureKey(document.Operation)] = capture{ID: document.ID, At: document.At}
}

// writeDiagnostics keeps the record of a sandbox the pool still holds; the
// tree of one removed is never made again for it. The caller holds
// diagnosticsMu.
func (r *sandboxCore) writeDiagnostics(sandboxID string, record diagnosticsRecord) {
	if !r.hostsSandbox(sandboxID) {
		return
	}
	data, err := json.Marshal(record)
	if err == nil {
		err = fsdurable.WriteFile(r.diagnosticsRecordPath(sandboxID), data, 0o600)
	}
	if err != nil {
		slog.Warn("record a sandbox's diagnostic snapshots", "sandboxId", sandboxID, "error", err)
	}
}

// closeStreak ends a sandbox's run of failures: an operation brought it up.
func (r *sandboxCore) closeStreak(sandboxID string) {
	r.diagnosticsMu.Lock()
	defer r.diagnosticsMu.Unlock()
	record, _ := r.readDiagnostics(sandboxID)
	if !record.Open {
		return
	}
	record.Open = false
	r.writeDiagnostics(sandboxID, record)
}

// SendDiagnostics sends the pool's diagnostic snapshots to the control plane
// until ctx ends. Every sandbox's record is first brought up to what the
// outbox holds, since a snapshot sent leaves the outbox.
func (r *sandboxCore) SendDiagnostics(ctx context.Context, logger *slog.Logger, send func(context.Context, sandboxdiagnostic.Document) error) {
	sandboxes, err := r.diagnosticOutbox().Sandboxes()
	if err != nil {
		logger.Warn("list the diagnostic snapshots waiting to be sent", "error", err)
	}
	for _, sandboxID := range sandboxes {
		r.diagnosticsMu.Lock()
		if record, replayed := r.readDiagnostics(sandboxID); replayed {
			r.writeDiagnostics(sandboxID, record)
		}
		r.diagnosticsMu.Unlock()
	}
	r.diagnosticOutbox().Send(ctx, logger, send)
}

// diagnose is the snapshot attempt's outcome names: the one an outcome like it
// took in the last diagnosticRepeat, or a new one, whose first version is
// written when this returns. It returns no ID when the snapshot could not be
// kept. What it returns beside the ID lets go of the power lock: at once, or
// after it has read a new snapshot's provider and guest sections, on a
// goroutine of its own.
func (r *sandboxCore) diagnose(attempt *powerAttempt, err error, outcome string) (string, func()) {
	document := attempt.document(err, outcome)
	attempt.mu.Lock()
	refusesStarts := attempt.refusesStartsAfter
	attempt.mu.Unlock()
	entry, id := r.recordCapture(&document, !refusesStarts)
	if id != "" {
		attempt.nameIn(id, entry != nil)
	}
	if entry == nil {
		return id, attempt.hold.release
	}
	return id, func() {
		done := r.background.Begin()
		go func() {
			defer done()
			defer attempt.hold.release()
			r.captureOutside(attempt.ctx, attempt.sandboxID, &document)
			if err := entry.Finish(document); err != nil {
				slog.Warn("a diagnostic snapshot keeps its first version", "sandboxId", attempt.sandboxID, "diagnosticId", document.ID, "error", err)
			}
		}()
	}
}

// recordCapture gives document its ID, writes it to the outbox and records it,
// in that order, unless it may repeat a recent capture and does, whose ID it
// returns with no entry. A failure that records what refuses every later
// start may not: each of those refusals names its snapshot, which has to be
// of that failure.
func (r *sandboxCore) recordCapture(document *sandboxdiagnostic.Document, mayRepeat bool) (*diagnosticoutbox.Entry, string) {
	r.diagnosticsMu.Lock()
	defer r.diagnosticsMu.Unlock()
	record, _ := r.readDiagnostics(document.SandboxID)
	if earlier, ok := record.Captures[captureKey(document.Operation)]; ok && mayRepeat {
		if age := document.At.Sub(earlier.At); age >= 0 && age < diagnosticRepeat {
			return nil, earlier.ID
		}
	}
	document.ID = sandboxdiagnostic.NewID(document.At)
	document.First = !record.Open
	entry, err := r.diagnosticOutbox().Begin(*document)
	if err != nil {
		slog.Error("a diagnostic snapshot was not kept", "sandboxId", document.SandboxID, "operation", document.Operation.Kind, "operationId", document.Operation.ID, "error", err)
		return nil, ""
	}
	record.add(*document)
	r.writeDiagnostics(document.SandboxID, record)
	return entry, document.ID
}

// notRead is what the first version of a snapshot says of the sections still
// to be read: it is sent only if the agent exited before it read them.
const notRead = "the pool agent exited before it was read"

// document is the snapshot's first version: everything known without asking
// the provider or the guest.
func (a *powerAttempt) document(err error, outcome string) sandboxdiagnostic.Document {
	now := time.Now().UTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	step := a.failedStep
	if step == "" && len(a.steps) > 0 {
		step = a.steps[len(a.steps)-1].Name
	}
	document := sandboxdiagnostic.Document{
		SandboxID: a.sandboxID,
		At:        now,
		Operation: sandboxdiagnostic.Operation{
			ID: a.id, Kind: a.kind, Trigger: string(a.trigger), Began: a.began.UTC(), Ended: now,
			Outcome: outcome, Step: step, Message: err.Error(),
		},
		Steps:    &sandboxdiagnostic.Steps{Steps: append([]sandboxdiagnostic.Step(nil), a.steps...)},
		Provider: &sandboxdiagnostic.Provider{Status: sandboxdiagnostic.Status{Error: notRead}},
		Guest:    &sandboxdiagnostic.Guest{Status: sandboxdiagnostic.Status{Error: notRead}},
	}
	switch {
	case outcome == sandboxdiagnostic.OutcomeStalled:
		document.Operation.ProblemType = workerapimodel.ErrorTypeOperationStalled
	case errors.Is(err, ErrRootLost):
		document.Operation.ProblemType = workerapimodel.ErrorTypeSandboxRootLost
	}
	document.Pool = a.core.describePool(a.sandboxID)
	held := a.hold.began.UTC()
	document.Pool.PowerLock = &sandboxdiagnostic.PowerLock{
		Held: true, Holder: a.kind, OperationID: a.id, Began: &held, Waiting: a.core.powerWaiting(a.sandboxID),
	}
	return document
}

// nameIn keeps the snapshot's ID with what the operation left for a later one
// to meet: the driver calls it abandoned, and what refuses every later start.
// The record that refuses starts keeps only a snapshot of its own (fresh): a
// repeat may be of an unlike failure that shares no more than its key, as a
// start refused before its first step shares a key with any other.
func (a *powerAttempt) nameIn(id string, fresh bool) {
	a.mu.Lock()
	abandoned, keepsRefusal := a.abandoned, a.keepsRefusal
	a.mu.Unlock()
	for _, call := range abandoned {
		call.name(id)
	}
	if keepsRefusal && fresh {
		if err := a.core.boxes.recordRefusalDiagnostic(a.sandboxID, id); err != nil {
			slog.Warn("record the diagnostic snapshot of a failure that refuses every start", "sandboxId", a.sandboxID, "diagnosticId", id, "error", err)
		}
	}
}

// describePool is the pool's own records of a sandbox, read from its tree
// alone. A record that cannot be read is said so, and is a finding.
func (r *sandboxCore) describePool(sandboxID string) *sandboxdiagnostic.Pool {
	pool := &sandboxdiagnostic.Pool{PoolAgentVersion: version.String()}
	var errs []error
	placed, ok, err := r.readPlaced(sandboxID)
	if err != nil {
		errs = append(errs, fmt.Errorf("read what was last placed: %w", err))
	}
	if ok {
		pool.Layer = placed.Layer
		for _, pin := range placed.Pins {
			pool.Pins = append(pool.Pins, pin.Name+"@"+pin.Digest)
		}
	}
	// The pool knows the placed agent by its bundle, not by a release.
	delivery, err := assetcache.ReadRecord(r.sandboxRoot(sandboxID))
	if err != nil {
		errs = append(errs, fmt.Errorf("read what it is delivered: %w", err))
	}
	if delivery.PlacesAgent() {
		pool.SandboxAgentVersion = delivery.Agent.Name + "@" + delivery.Agent.Digest
	}
	if err := r.boxes.describeRecord(sandboxID, pool); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		pool.Error = err.Error()
	}
	return pool
}

// captureOutside reads the snapshot's provider and guest sections. Each is
// read on a goroutine of its own and given up on at captureTimeout: a driver
// that ignored the operation's context may ignore this one too. The sandbox's
// capture mark is held until both have returned, and a capture that finds it
// held reads neither.
func (r *sandboxCore) captureOutside(ctx context.Context, sandboxID string, document *sandboxdiagnostic.Document) {
	mark, held, err := handover.TryAcquire(r.captureMarkPath(sandboxID))
	if err != nil || !held {
		reason := "an earlier snapshot of this discobox was still being taken"
		if err != nil {
			reason = fmt.Sprintf("the pool could not mark that it was reading: %v", err)
		}
		document.Provider.Error, document.Guest.Error = reason, reason
		return
	}
	ctx, cancel := context.WithTimeout(ctx, captureTimeout)
	unanswered := fmt.Sprintf("did not answer within %s", captureTimeout)
	provider := make(chan sandboxdiagnostic.Provider, 1)
	guest := newGuestReading()
	var reading sync.WaitGroup
	reading.Go(func() {
		read, err := r.boxes.describeProvider(ctx, sandboxID)
		if err != nil {
			read.Error = err.Error()
		}
		provider <- read
	})
	reading.Go(func() { r.captureGuest(ctx, sandboxID, guest) })
	go func() {
		// Not counted in background: a driver that never returns would hold a
		// draining agent for as long as it hangs.
		reading.Wait()
		cancel()
		_ = mark.Release()
	}()
	document.Provider = &sandboxdiagnostic.Provider{Status: sandboxdiagnostic.Status{Error: unanswered}}
	providerRead, guestRead := (<-chan sandboxdiagnostic.Provider)(provider), (<-chan struct{})(guest.done)
	for providerRead != nil || guestRead != nil {
		select {
		case read := <-providerRead:
			document.Provider, providerRead = &read, nil
		case <-guestRead:
			guestRead = nil
		case <-ctx.Done():
			// A driver that heeds the deadline answers with it; one that
			// answered as it passed is taken.
			select {
			case read := <-provider:
				document.Provider = &read
			default:
			}
			providerRead, guestRead = nil, nil
		}
	}
	document.Guest = guest.section(unanswered)
}

// guestQuestions are what a snapshot asks of a sandbox's own system.
var guestQuestions = []struct {
	name string
	argv []string
	// into is where its answer goes.
	into func(*sandboxdiagnostic.Guest) *string
	// limit bounds what the pool keeps of it, since the guest's binaries are
	// the sandbox's.
	limit int
}{
	{"systemctl is-system-running", []string{"systemctl", "is-system-running"}, func(g *sandboxdiagnostic.Guest) *string { return &g.SystemState }, sandboxdiagnostic.GuestAnswerBytes},
	{"systemctl list-jobs", []string{"systemctl", "list-jobs", "--no-pager"}, func(g *sandboxdiagnostic.Guest) *string { return &g.Jobs }, sandboxdiagnostic.GuestAnswerBytes},
	{"systemctl list-units --failed", []string{"systemctl", "list-units", "--failed", "--no-pager"}, func(g *sandboxdiagnostic.Guest) *string { return &g.FailedUnits }, sandboxdiagnostic.GuestAnswerBytes},
	{"journalctl", []string{"journalctl", "-n", "200", "--no-pager", "-o", "short-iso"}, func(g *sandboxdiagnostic.Guest) *string { return &g.Journal }, sandboxdiagnostic.GuestBytes},
}

// guestReading are the answers so far, read at the deadline while questions
// may still be unanswered.
type guestReading struct {
	mu       sync.Mutex
	guest    sandboxdiagnostic.Guest
	answered map[string]bool
	// whole is why no question was asked.
	whole string
	errs  []string
	// done is closed once every question is answered, or none will be.
	done chan struct{}
}

func newGuestReading() *guestReading {
	return &guestReading{answered: map[string]bool{}, done: make(chan struct{})}
}

// section is the guest section as far as it got.
func (g *guestReading) section(unanswered string) *sandboxdiagnostic.Guest {
	g.mu.Lock()
	defer g.mu.Unlock()
	guest := g.guest
	if g.whole != "" {
		guest.Error = g.whole
		return &guest
	}
	errs := append([]string(nil), g.errs...)
	if len(g.answered) == 0 {
		errs = append(errs, unanswered)
	} else {
		for _, question := range guestQuestions {
			if !g.answered[question.name] {
				errs = append(errs, question.name+" "+unanswered)
			}
		}
	}
	guest.Error = strings.Join(errs, "; ")
	return &guest
}

// captureGuest asks a sandbox's system each question at once, so one that
// hangs costs no other its answer.
func (r *sandboxCore) captureGuest(ctx context.Context, sandboxID string, answers *guestReading) {
	defer close(answers.done)
	run, err := r.boxes.guestCommands(ctx, sandboxID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		answers.mu.Lock()
		answers.whole = err.Error()
		answers.mu.Unlock()
		return
	}
	var asking sync.WaitGroup
	for _, question := range guestQuestions {
		asking.Go(func() {
			stdout, stderr := &tailBuffer{limit: question.limit}, &tailBuffer{limit: stopAgentStderrLimit}
			// Its exit code says nothing more: is-system-running exits 1 for
			// a degraded system, having answered.
			_, err := run(ctx, question.argv, stdout, stderr)
			if ctx.Err() != nil {
				return
			}
			answers.mu.Lock()
			defer answers.mu.Unlock()
			answers.answered[question.name] = true
			*question.into(&answers.guest) = stdout.text()
			switch {
			case err != nil:
				answers.errs = append(answers.errs, fmt.Sprintf("%s: %v", question.name, err))
			case stdout.text() == "" && stderr.text() != "":
				answers.errs = append(answers.errs, question.name+": "+stderr.text())
			}
		})
	}
	asking.Wait()
}

// guestCommand runs a command in a sandbox as its administrator.
type guestCommand func(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error)
