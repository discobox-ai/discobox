// Package lockorder holds every write transaction to one order of row locks,
// so that no two of them can wait for each other (ADR 27-01-01-848 §2).
//
// PostgreSQL aborts one of two transactions that each hold a row the other
// waits for. A deadlock needs two transactions to meet at the right moment,
// but the mistake behind it, a lock taken out of order, shows in one
// transaction alone. So the package records the locks a transaction takes, as
// GORM callbacks see its statements, and reports one taken out of order: a
// test fails, on SQLite as well, and a running server logs it and goes on.
//
// store/REVIEW.md states the order and the rules for a person. This package is
// where a statement is checked against them.
package lockorder

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"
)

// Strength is how strong a row lock is, as PostgreSQL names them.
type Strength int

// The lock strengths, weakest first. A foreign key check takes KeyShare on the
// parent, and only Update conflicts with it.
const (
	KeyShare Strength = iota + 1
	Share
	NoKeyUpdate
	Update
)

// SQL is the strength as a locking clause spells it.
func (s Strength) SQL() string {
	switch s {
	case KeyShare:
		return "KEY SHARE"
	case Share:
		return "SHARE"
	case NoKeyUpdate:
		return "NO KEY UPDATE"
	default:
		return "UPDATE"
	}
}

func parseStrength(sql string) Strength {
	for _, strength := range []Strength{KeyShare, Share, NoKeyUpdate} {
		if strings.EqualFold(sql, strength.SQL()) {
			return strength
		}
	}
	return Update
}

// order is every table a transaction locks rows of, in the order it locks
// them. A table that a transaction locks and that is not here is a mistake:
// give it a place, here and in store/REVIEW.md.
var order = []string{
	// What is the server's rather than one project's.
	"server_leases",
	"server_state",
	"users",
	"peers",
	"verified_bundles",
	"o_id_c_issuers",
	// Written by triggers (database/child_authority.go) on a write of the one
	// row each of its rows stands for, whose lock covers it.
	"child_authority_versions",

	"projects",
	// The rest of a project's own settings, which its row's lock covers.
	"project_members",
	"project_gateways",
	"project_skills_sources",
	"ssh_keys",
	"o_id_c_rules",

	"sandbox_provider_instances",
	"pools",
	"harness_configs",

	// What was last reported about a sandbox. A report that changes nothing
	// the server acts on locks these and not the sandbox (ADR 26-12-31-025 §4).
	"sandbox_agent_reports",
	"sandbox_resource_reports",
	"sandbox_state_watermarks",

	"sandboxes",

	// What belongs to one sandbox.
	"sandbox_model_usage_totals",
	"sandbox_model_usages",
	"sandbox_skills",
	"sandbox_managed_skills",
	"sandbox_skill_revisions",
	"sandbox_source_resets",
	"sandbox_suspend_receipts",

	"secrets",
	"secret_bindings",
	"secret_binding_events",
	// A sandbox's sentinels, which are made from its bindings.
	"sandbox_secrets",
	"secret_plan_observations",

	"secret_requests",
	"secret_refresh_requests",
	"host_trust_requests",
	"host_trusts",
	"api_access_requests",
	"adoption_requests",
	"secret_rejections",

	// A project's data key, which goes when nothing sealed with it is left.
	"encryption_keys",

	"reconcile_dirty",

	"sandbox_event_log",
	"sandbox_events",
	"sandbox_latest_events",
}

var ranks = func() map[string]int {
	out := make(map[string]int, len(order))
	for i, table := range order {
		out[table] = i
	}
	return out
}()

// ErrOrder is a lock taken out of order, as a test sees it.
var ErrOrder = errors.New("row lock out of order (store/REVIEW.md, Lock Order)")

// open holds the Tx of every transaction that is under way, by the connection
// its statements run on. GORM hands each statement of a transaction the same
// one, whatever session or savepoint the statement belongs to.
var open sync.Map

// Tx is the locks one transaction has taken, and the work it has put off until
// its other locks are taken. One goroutine uses it, as it does the
// transaction.
type Tx struct {
	conn gorm.ConnPool
	state
	err error
}

type state struct {
	// held is the strength of each lock, by table and then row.
	held map[string]map[string]Strength
	// inserted is the rows the transaction made. No other transaction sees
	// one, so none waits for it.
	inserted map[string]map[string]bool
	// written is the rows the transaction updated, whose next update checks
	// their foreign keys.
	written map[string]map[string]bool
	// absent is the rows asked for by ID that a lock did not find.
	absent map[string]map[string]bool
	// top is the place of the last lock taken, lastTable and lastKey its row.
	top       int
	lastTable string
	lastKey   string
	// anyOrder is the tables whose rows are not held to ID order.
	anyOrder map[string]bool
	deferred []deferred
}

func (s state) clone() state {
	deep := func(in map[string]map[string]bool) map[string]map[string]bool {
		out := make(map[string]map[string]bool, len(in))
		for table, rows := range in {
			out[table] = maps.Clone(rows)
		}
		return out
	}
	held := make(map[string]map[string]Strength, len(s.held))
	for table, rows := range s.held {
		held[table] = maps.Clone(rows)
	}
	s.held, s.inserted, s.written, s.absent = held, deep(s.inserted), deep(s.written), deep(s.absent)
	s.anyOrder = maps.Clone(s.anyOrder)
	s.deferred = slices.Clone(s.deferred)
	return s
}

type deferred struct {
	key string
	run func(*gorm.DB) error
}

// Begin follows the transaction tx from here. The caller ends it with End.
func Begin(tx *gorm.DB) *Tx {
	t := &Tx{conn: tx.Statement.ConnPool, state: state{
		held:     map[string]map[string]Strength{},
		inserted: map[string]map[string]bool{},
		written:  map[string]map[string]bool{},
		absent:   map[string]map[string]bool{},
		anyOrder: map[string]bool{},
		top:      -1,
	}}
	open.Store(t.conn, t)
	return t
}

// Of is the transaction db's statements run in, or nil outside one that Begin
// follows: a statement of its own, or a database upgrade's.
func Of(db *gorm.DB) *Tx {
	if db == nil || db.Statement == nil || db.Statement.ConnPool == nil {
		return nil
	}
	found, _ := open.Load(db.Statement.ConnPool)
	t, _ := found.(*Tx)
	return t
}

// End stops following the transaction.
func (t *Tx) End() { open.Delete(t.conn) }

// Err is the first lock the transaction took out of order, in a test. A
// running server logged it and has none.
func (t *Tx) Err() error { return t.err }

// Savepoint is what Rollback returns the transaction to.
type Savepoint struct{ state state }

// Savepoint notes where the transaction stands, for a nested one that may roll
// back: its locks, its rows and what it put off go with it.
func (t *Tx) Savepoint() Savepoint { return Savepoint{state: t.clone()} }

// Rollback returns to where the transaction stood.
func (t *Tx) Rollback(to Savepoint) { t.state = to.state }

// Defer puts off a write that locks a row of a place far down the order until
// Flush, when every other lock is taken. Writes put off are made in the order
// of their keys, and those of one key in the order they were put off.
func (t *Tx) Defer(key string, run func(*gorm.DB) error) {
	t.deferred = append(t.deferred, deferred{key: key, run: run})
}

// Flush makes the writes put off.
func (t *Tx) Flush(tx *gorm.DB) error {
	work := t.deferred
	t.deferred = nil
	slices.SortStableFunc(work, func(a, b deferred) int { return cmp.Compare(a.key, b.key) })
	for _, write := range work {
		if err := write.run(tx); err != nil {
			return err
		}
	}
	return nil
}

// Holds reports whether the transaction holds a row at strength or stronger,
// or inserted it.
func (t *Tx) Holds(table, key string, strength Strength) bool {
	return t.inserted[table][key] || t.held[table][key] >= strength
}

// HoldsAny reports whether the transaction has locked a row of a table that it
// did not insert itself.
func (t *Tx) HoldsAny(table string) bool { return len(t.held[table]) > 0 }

// Absent reports whether the transaction asked to lock a row and found none.
func (t *Tx) Absent(table, key string) bool { return t.absent[table][key] }

// AnyOrder lets the transaction lock the rest of a table's rows in any order.
// Only a caller that holds another lock, which every other transaction that
// locks the same rows takes first, may ask for it.
func (t *Tx) AnyOrder(table string) { t.anyOrder[table] = true }

// uncontendedKey marks a statement that locks rows no other transaction locks.
const uncontendedKey = "lockorder:uncontended"

// Uncontended is db for a statement whose rows no other transaction locks, so
// that it may run at any point. Say at the call why none does.
func Uncontended(db *gorm.DB) *gorm.DB { return db.Set(uncontendedKey, true) }

// lock notes that the transaction took a row's lock, and reports one taken out
// of order. how says what took it.
func (t *Tx) lock(table, key string, strength Strength, how string) {
	if t.inserted[table][key] {
		return
	}
	had := t.held[table][key]
	if had >= strength {
		return
	}
	// A key-share lock is no obstacle to a stronger one of another
	// transaction short of a delete's, so what follows it is a first lock.
	if had > KeyShare {
		t.report(fmt.Sprintf("%s takes %s %s FOR %s, which this transaction first locked FOR %s: take the strongest lock first",
			how, table, key, strength.SQL(), had.SQL()), table+how)
	} else {
		t.place(table, key, how)
	}
	if t.held[table] == nil {
		t.held[table] = map[string]Strength{}
	}
	t.held[table][key] = strength
}

// place checks a new lock's place against the last one taken.
func (t *Tx) place(table, key, how string) {
	rank, known := ranks[table]
	if !known {
		t.report(fmt.Sprintf("%s locks a row of %s, which has no place in the lock order: give it one (lockorder.order, store/REVIEW.md)", how, table), table)
		return
	}
	switch {
	case rank < t.top:
		t.report(fmt.Sprintf("%s locks %s %s after %s %s", how, table, key, t.lastTable, t.lastKey), table+how+t.lastTable)
		return
	case rank == t.top && key < t.lastKey && !t.anyOrder[table]:
		t.report(fmt.Sprintf("%s locks %s %s after %s: lock a table's rows in ID order", how, table, key, t.lastKey), table+how)
		return
	}
	t.top, t.lastTable, t.lastKey = rank, table, key
}

func (t *Tx) insert(table, key string) { note(t.inserted, table, key) }

func note(rows map[string]map[string]bool, table, key string) {
	if rows[table] == nil {
		rows[table] = map[string]bool{}
	}
	rows[table][key] = true
}

// logged is the mistakes a running server has logged, so that one on a busy
// path is logged once.
var logged sync.Map

// Strict reports whether a mistake fails its transaction, as it does in a
// test. Failing one in a running server would turn a rare deadlock into a
// certain error.
func Strict() bool { return testing.Testing() }

// Mistake reports a mistake about locks that a caller found in its
// transaction, as the package reports its own.
func (t *Tx) Mistake(message string) { t.report(message, message) }

func (t *Tx) report(message, kind string) {
	by := callers()
	if Strict() {
		if t.err == nil {
			t.err = fmt.Errorf("%w: %s, at %s", ErrOrder, message, by)
		}
		return
	}
	if _, seen := logged.LoadOrStore(kind+by, true); !seen {
		slog.Error("a transaction took its row locks out of order and can deadlock with another", "mistake", message, "at", by) //nolint:sloglint // the statement's context is not at hand in a caller's report
	}
}

// callers names this repository's innermost frames that led to the lock.
func callers() string {
	const module, self = "github.com/discobox-ai/discobox/", "/internal/lockorder."
	pcs := make([]uintptr, 48)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	var named []string
	for len(named) < 6 {
		frame, more := frames.Next()
		if strings.HasPrefix(frame.Function, module) && !strings.Contains(frame.Function, self) && !strings.Contains(frame.Function, "Transaction") {
			named = append(named, fmt.Sprintf("%s (%s:%d)", frame.Function[strings.LastIndex(frame.Function, "/")+1:], filepath.Base(frame.File), frame.Line))
		}
		if !more {
			break
		}
	}
	return strings.Join(named, " < ")
}
