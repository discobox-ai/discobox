// Package reconcile is a small level-triggered reconciliation engine.
//
// Callers mark a resource dirty (optionally not-before a future time) and a
// registered Reconciler converges it by reading the latest persisted state.
// See DESIGN.md for the model: dirty set, lease-based multi-node claiming,
// seq-based re-mark detection, failure backoff, and periodic scan backstop.
package reconcile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
)

// Reconciler converges one resource. Implementations read desired and observed
// state from the store themselves and must be idempotent: a reconcile may be
// re-run at any time, including concurrently with newer intent being written.
type Reconciler interface {
	Reconcile(ctx context.Context, id string) (Result, error)
}

// Result is what a successful reconcile reports beyond "no error". The zero
// Result settles the resource: the dirty row is removed and nothing runs again
// until new intent arrives or a scan finds work.
type Result struct {
	// RequeueAt asks the engine to run this resource again no earlier than this
	// instant. It is the timer primitive for deadlines only the reconciler can
	// know — "this sandbox parked at T and gives up at T+timeout" — where the
	// resource is otherwise converged and nothing else would ever wake it.
	//
	// It is the ONLY way for a reconciler to schedule its own re-run. Marking
	// your own resource dirty mid-run cannot work: the engine settles a row by
	// deleting it under a seq guard, so a self-mark's seq bump makes that delete
	// miss every time and the row runs again immediately, forever. MarkDirtyAtTx
	// rejects it with ErrSelfMark.
	RequeueAt time.Time

	// Failure is a failure the reconciler recorded on the resource and settled:
	// the run failed at what it was for, and retrying it would not help. It is
	// also the failure of a part of a run that keeps its own timer (RequeueAt),
	// where a backoff would delay the part that succeeded. The engine counts it
	// (Engine.CountFailure) and settles the row as the rest of the Result says,
	// with no backoff. It does not log it, so the reconciler logs one it records
	// nowhere else.
	Failure error
}

// RequeueAt returns a Result that re-runs this resource at `at`.
func RequeueAt(at time.Time) Result { return Result{RequeueAt: at} }

// RequeueAfter returns a Result that re-runs this resource after `d`.
func RequeueAfter(d time.Duration) Result { return Result{RequeueAt: time.Now().Add(d)} }

// ErrSelfMark is returned when a reconciler marks the resource it is currently
// reconciling. See Result.RequeueAt for why this can never work and what to do
// instead.
var ErrSelfMark = errors.New("reconcile: a reconciler cannot mark its own resource dirty; return Result.RequeueAt instead")

// inFlightKey carries the resource a goroutine is currently reconciling, so a
// mark can be recognized as a self-mark however deep in the call stack it is
// made. The engine sets it on the context it hands to Reconcile.
type inFlightKey struct{}

type inFlight struct{ resourceType, resourceID string }

func withInFlight(ctx context.Context, resourceType, resourceID string) context.Context {
	return context.WithValue(ctx, inFlightKey{}, inFlight{resourceType: resourceType, resourceID: resourceID})
}

// isSelfMark reports whether marking (resourceType, id) would be the in-flight
// reconcile marking itself. Marking a DIFFERENT resource is ordinary and stays
// allowed: a pool reconcile marking its sandboxes is how work propagates.
func isSelfMark(ctx context.Context, resourceType, id string) bool {
	current, ok := ctx.Value(inFlightKey{}).(inFlight)
	return ok && current.resourceType == resourceType && current.resourceID == id
}

// ErrSuperseded marks a reconcile that lost a generation-guarded write because
// newer intent arrived mid-run. Reconcilers treat it as a clean settle: the
// newer intent's own transactional mark re-runs the reconcile against current
// state.
var ErrSuperseded = errors.New("reconcile superseded")

type supersededError struct{ message string }

func (e supersededError) Error() string {
	if e.message == "" {
		return ErrSuperseded.Error()
	}
	return e.message
}

func (e supersededError) Unwrap() error { return ErrSuperseded }

// Superseded wraps message as an ErrSuperseded so errors.Is matches.
func Superseded(message string) error { return supersededError{message: message} }

// Scanner is optionally implemented by a Reconciler to report resources that
// need attention independent of any explicit mark (the level-triggered
// backstop). The canonical implementation is one query, e.g.
// `SELECT id FROM sandboxes WHERE desired_generation > observed_generation`.
type Scanner interface {
	ScanDirty(ctx context.Context) ([]string, error)
}

// Options configures an Engine.
type Options struct {
	// WorkerID identifies this process in claims. Defaults to hostname plus a
	// random suffix.
	WorkerID string

	// SingleNode clears every claim at startup, restoring instant recovery of
	// rows claimed by a previous crashed run instead of waiting out leases. It
	// also turns off the lapse fence: a claim not renewed in time no longer
	// cancels its run, and renewals timed out behind a long write (SQLite's
	// one write connection) are tried again and cancel nothing. Safe only when
	// no other process shares the database (e.g. embedded SQLite): with
	// another, both would clear live claims and run past lapsed ones.
	SingleNode bool

	// Lease is how long a claim is valid without renewal. A node that dies
	// releases its claims implicitly after this long. Default 30s.
	Lease time.Duration

	// PollInterval is how often the runner looks for claimable rows beyond
	// in-process wakeups. Default 5s.
	PollInterval time.Duration

	// ScanInterval is how often Scanner reconcilers are asked for dirty ids.
	// Default 60s.
	ScanInterval time.Duration

	// BackoffBase is the first retry delay after a failed reconcile; it doubles
	// per consecutive failure up to BackoffMax. Defaults DefaultBackoffBase and
	// DefaultBackoffMax.
	BackoffBase time.Duration
	BackoffMax  time.Duration

	// DefaultConcurrency caps simultaneous reconciles per resource type on this
	// node when Register is not given WithConcurrency. Default 4.
	DefaultConcurrency int
}

// The engine's default failure backoff: 2s, doubling per consecutive failure,
// to a 5m ceiling.
const (
	DefaultBackoffBase = 2 * time.Second
	DefaultBackoffMax  = 5 * time.Minute
)

// Backoff is the delay after the given number of consecutive failures before
// it (0 for the first failure), base doubling to ceiling. The engine paces a
// failing row with it; a reconciler whose own record outlives the row's
// failure count (a successful pass resets it) paces itself with the same
// schedule.
func Backoff(base, ceiling time.Duration, failures int) time.Duration {
	if failures < 0 {
		failures = 0
	}
	if failures >= 63 {
		return ceiling
	}
	if backoff := base << failures; backoff > 0 && backoff <= ceiling {
		return backoff
	}
	return ceiling
}

func (o Options) withDefaults() Options {
	if o.WorkerID == "" {
		host, _ := os.Hostname()
		var b [4]byte
		_, _ = rand.Read(b[:])
		o.WorkerID = host + "-" + hex.EncodeToString(b[:])
	}
	if o.Lease <= 0 {
		o.Lease = 30 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 5 * time.Second
	}
	if o.ScanInterval <= 0 {
		o.ScanInterval = 60 * time.Second
	}
	if o.BackoffBase <= 0 {
		o.BackoffBase = DefaultBackoffBase
	}
	if o.BackoffMax <= 0 {
		o.BackoffMax = DefaultBackoffMax
	}
	if o.DefaultConcurrency < 1 {
		o.DefaultConcurrency = 4
	}
	return o
}

// RegisterOption configures one registered reconciler.
type RegisterOption func(*registration)

// WithConcurrency caps simultaneous reconciles of this type on one node.
func WithConcurrency(n int) RegisterOption {
	return func(r *registration) {
		if n >= 1 {
			r.concurrency = n
		}
	}
}

// WithPartitionKey limits each nonempty partition to half the type's slots on
// this node. key returns a SQL expression evaluated against reconcile_dirty
// when selecting claims. A null or empty key uses only the per-type limit.
func WithPartitionKey(key func(*gorm.DB) clause.Expression) RegisterOption {
	return func(r *registration) {
		r.partitionKey = key
	}
}

// WithErrorType names the kind of a failure of this type's reconciles that the
// engine cannot know, for the failure counter's error.type. It answers one of
// a small fixed set of names, never anything read from the error's text, and
// "" for a failure it has no name for, which the engine then names itself
// (errorType).
func WithErrorType(classify func(error) string) RegisterOption {
	return func(r *registration) {
		r.errorType = classify
	}
}

// dirtyRow is one entry in the dirty set: this resource may need attention.
// Primary-key upsert makes marking coalescing by construction.
type dirtyRow struct {
	ResourceType string     `gorm:"primaryKey;size:64"`
	ResourceID   string     `gorm:"primaryKey;size:128"`
	Seq          int64      // bumped on every mark; detects re-marks during a run
	NotBefore    time.Time  `gorm:"index"` // earliest claim time (timers, backoff)
	Attempts     int        // consecutive failures since last success
	LastError    *string    `gorm:"type:text"` // why the last run failed; nil once a run succeeds
	ClaimedBy    *string    `gorm:"size:128"`
	LeaseExpires *time.Time // claim is void after this; dead nodes release implicitly
	MarkedAt     time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
	PartitionKey string `gorm:"->;-:migration"` // selected at claim time only
}

func (dirtyRow) TableName() string { return "reconcile_dirty" }

// DirtyResource is one pending entry in the dirty set, for observability.
type DirtyResource struct {
	ResourceType string
	ResourceID   string
	// NotBefore is the earliest claim time. In the future it means one of two
	// things, told apart by Attempts: a failure backoff (Attempts > 0) or a
	// reconciler timer armed via Result.RequeueAt (Attempts == 0).
	NotBefore time.Time
	// Attempts counts consecutive failures since the last success.
	Attempts int
	// LastError is the error of the most recent failed run, cleared by the next
	// success. Set exactly when Attempts > 0.
	LastError *string
	ClaimedBy *string
	// MarkedAt is the latest mark; every re-mark moves it.
	MarkedAt time.Time
	// CreatedAt is when the row's current wait began: its first mark since it
	// last settled, which re-marks keep, or the moment a run re-armed it as a
	// requeue timer.
	CreatedAt time.Time
}

// ListDirty returns the current dirty set (optionally filtered by resource
// type), ordered by not_before. Intended for observability and tests.
func (e *Engine) ListDirty(ctx context.Context, resourceType ...string) ([]DirtyResource, error) {
	q := e.db.WithContext(ctx).Model(&dirtyRow{}).Order("not_before ASC")
	if len(resourceType) > 0 {
		q = q.Where("resource_type IN ?", resourceType)
	}
	var rows []dirtyRow
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DirtyResource, 0, len(rows))
	for _, r := range rows {
		out = append(out, DirtyResource{
			ResourceType: r.ResourceType,
			ResourceID:   r.ResourceID,
			NotBefore:    r.NotBefore,
			Attempts:     r.Attempts,
			LastError:    r.LastError,
			ClaimedBy:    r.ClaimedBy,
			MarkedAt:     r.MarkedAt,
			CreatedAt:    r.CreatedAt,
		})
	}
	return out, nil
}

// MarkDirty flags a resource for reconciliation as soon as possible.
func (e *Engine) MarkDirty(ctx context.Context, resourceType, id string) error {
	return e.MarkDirtyTx(ctx, e.db, resourceType, id)
}

// MarkDirtyAt flags a resource for reconciliation no earlier than `at`. This is
// the timer primitive ("re-check this provider at now+timeout"). Marking
// earlier than an existing not_before pulls the row forward; marking later
// never pushes it back.
func (e *Engine) MarkDirtyAt(ctx context.Context, resourceType, id string, at time.Time) error {
	return e.MarkDirtyAtTx(ctx, e.db, resourceType, id, at)
}

// MarkDirtyTx is MarkDirty inside the caller's transaction, so intent writes
// and the dirty mark commit atomically.
func (e *Engine) MarkDirtyTx(ctx context.Context, tx *gorm.DB, resourceType, id string) error {
	return e.MarkDirtyAtTx(ctx, tx, resourceType, id, time.Now())
}

// MarkDirtyDrift marks a resource dirty for a drift-driven reconcile: someone
// observed that the world may have moved, rather than asking for something new.
//
// It differs from MarkDirty in exactly one way, and only on a row that is
// already failing: it does not shorten an active failure backoff. A drift mark
// carries no new information for a reconcile that just failed -- the reconciler
// would read the same state and fail the same way -- so pulling the row forward
// only costs an attempt, and it costs it immediately, because the mark lands as
// soon as the failure is observed.
//
// That is how a backoff stops existing. Anything watching a broken resource
// marks it, the mark cancels the wait, the retry fails, and the watcher marks
// it again: a pool whose VM will not start collects thousands of attempts a
// minute, one per observer per failure, and the exponential backoff that was
// supposed to space them out is overwritten before it is ever waited on.
//
// Intent still wins. MarkDirty and MarkDirtyTx are unchanged, so a caller that
// changed what the resource should be -- a repair, a delete, a new generation
// -- still preempts the backoff, which is the one case worth interrupting it
// for.
func (e *Engine) MarkDirtyDrift(ctx context.Context, resourceType, id string) error {
	return e.MarkDirtyDriftTx(ctx, e.db, resourceType, id)
}

// MarkDirtyDriftTx is MarkDirtyDrift inside the caller's transaction, so an
// observation and the mark it earns commit atomically.
func (e *Engine) MarkDirtyDriftTx(ctx context.Context, tx *gorm.DB, resourceType, id string) error {
	return e.markDirtyAtTx(ctx, tx, resourceType, id, time.Now(), false)
}

// MarkDirtyAtTx is MarkDirtyAt inside the caller's transaction.
func (e *Engine) MarkDirtyAtTx(ctx context.Context, tx *gorm.DB, resourceType, id string, at time.Time) error {
	return e.markDirtyAtTx(ctx, tx, resourceType, id, at, true)
}

// markDirtyAtTx is MarkDirtyAtTx and MarkDirtyDriftTx: the one mark
// (writeMark), then a wake, so the engine claims it without waiting for its
// next poll.
func (e *Engine) markDirtyAtTx(ctx context.Context, tx *gorm.DB, resourceType, id string, at time.Time, overrideBackoff bool) error {
	if err := writeMark(ctx, tx, resourceType, id, at, overrideBackoff); err != nil {
		return err
	}
	e.wake()
	return nil
}

// MarkTx is MarkDirtyTx for a writer that runs with no engine: a database
// upgrade, which runs before any engine exists. It writes the same mark, and
// whatever engine starts afterwards claims it from the table. Anything that
// runs beside an engine marks through it instead, so the engine is woken.
func MarkTx(ctx context.Context, tx *gorm.DB, resourceType, id string) error {
	return writeMark(ctx, tx, resourceType, id, time.Now(), true)
}

// ForgetTypeTx deletes every mark of resourceType, a type no server of the
// cluster registers any longer, so its rows are not listed as pending work
// that nothing will claim. Only a caller that knows no server still claims
// the type calls it.
func ForgetTypeTx(ctx context.Context, tx *gorm.DB, resourceType string) error {
	return tx.WithContext(ctx).Where("resource_type = ?", resourceType).Delete(&dirtyRow{}).Error
}

// MarkAtTx is MarkDirtyAtTx for a writer below the engine: the store, which
// arms a timer in the transaction that writes what it is for, and the
// database upgrade. A mark for a later instant needs no wake — the engine's
// poll claims it when it falls due — so it is written the same with or
// without one.
func MarkAtTx(ctx context.Context, tx *gorm.DB, resourceType, id string, at time.Time) error {
	return writeMark(ctx, tx, resourceType, id, at, true)
}

// writeMark is the one implementation of a mark. overrideBackoff says whether
// it may pull a row forward out of a failure backoff; see MarkDirtyDrift.
//
// In one of the store's transactions the mark is put off until the
// transaction has taken its other locks (lockorder.Tx.Defer): a mark locks its
// row, and two transactions that mark the same resources at different points
// would wait for each other. The marks are written just before the commit, by
// resource type and ID, so none can be read back earlier in the transaction.
func writeMark(ctx context.Context, tx *gorm.DB, resourceType, id string, at time.Time, overrideBackoff bool) error {
	if resourceType == "" || id == "" {
		return fmt.Errorf("reconcile: resource type and id are required")
	}
	if isSelfMark(ctx, resourceType, id) {
		return fmt.Errorf("%w (%s %s)", ErrSelfMark, resourceType, id)
	}
	now := time.Now()
	row := dirtyRow{
		ResourceType: resourceType,
		ResourceID:   id,
		Seq:          1,
		NotBefore:    at,
		MarkedAt:     now,
	}
	if locks := lockorder.Of(tx); locks != nil {
		locks.Defer(lockorder.Key(resourceType, id), func(tx *gorm.DB) error {
			return upsertMark(ctx, tx, row, overrideBackoff)
		})
		return nil
	}
	return upsertMark(ctx, tx, row, overrideBackoff)
}

func upsertMark(ctx context.Context, tx *gorm.DB, row dirtyRow, overrideBackoff bool) error {
	return tx.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "resource_type"}, {Name: "resource_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"seq":       gorm.Expr("reconcile_dirty.seq + 1"),
			"marked_at": row.MarkedAt,
			// Pull forward, never push back. `excluded` works on SQLite and Postgres.
			"not_before": gorm.Expr(pullForwardExpr(overrideBackoff)),
			"updated_at": row.MarkedAt,
		}),
	}).Create(&row).Error
}

// pullForwardExpr builds the not_before assignment for an upsert.
//
// attempts is the whole distinction: release() sets it on every failed
// reconcile and complete() clears it on every successful one, so `attempts > 0`
// means "the last attempt failed and this not_before is its backoff" -- as
// opposed to a reconciler's own requeue timer, which settles attempts to 0 and
// which drift may still pull forward, because a timer is a guess about when to
// look again and an observation beats it.
func pullForwardExpr(overrideBackoff bool) string {
	guard := "reconcile_dirty.attempts = 0 AND "
	if overrideBackoff {
		guard = ""
	}
	return "CASE WHEN " + guard +
		"excluded.not_before < reconcile_dirty.not_before THEN excluded.not_before ELSE reconcile_dirty.not_before END"
}
