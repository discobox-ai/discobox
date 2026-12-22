package database

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gorm.io/gorm"
)

// slowWriteTx is how long a write transaction holds its connection before it
// is logged, with the code that began it. On SQLite every other writer waits
// that long behind it, and a statement logged as slow may only have waited.
const slowWriteTx = 500 * time.Millisecond

// slowCommit is how long a COMMIT alone runs before its transaction is
// logged, however briefly the transaction held its connection otherwise.
// SQLite runs its automatic WAL checkpoint inside the commit that crosses
// its threshold, so a quick transaction can still hold every writer up for
// as long as a slow statement would.
const slowCommit = slowSQL

// writePool is the write handle's connection pool. It is the database/sql
// pool itself, except that a transaction it begins is a writeTx, which logs
// when it held its connection for slow or longer, or its COMMIT alone took
// slowCommit or longer. Every write transaction
// passes through here, whether the store, a migration or a sweep began it.
//
// GORM begins a transaction through ConnPoolBeginner and ends it through
// TxCommitter; a nested Transaction finds the writeTx's TxCommitter and
// takes a savepoint, as it would on a *sql.Tx. gorm.DB.DB reaches the
// database/sql pool through GetDBConn, so Connection and the pool settings
// work as before.
type writePool struct {
	*sql.DB
	slow       time.Duration
	slowCommit time.Duration
	logf       func(format string, args ...any)
	metrics    *operationMetrics
}

// timeWriteTransactions makes db's transactions writeTxs. It is called once,
// as New opens the pools, before anything else holds db.
//
// It sets both the statement's pool and the Config's. GORM resets a
// statement to the Config's pool after a default transaction
// (callbacks/transaction.go), so the Config's must be the write pool too.
// gormdb opens both handles with one *gorm.Config, which GORM keeps rather
// than copies, so this also sets the read handle's Config.ConnPool to the
// write pool. Nothing on the read side reads that field today: its
// statements keep their own pool, and only a default transaction (a write)
// or a PrepareStmt session (unused) would. Before this, the same sharing
// pointed a write statement at the read pool after a default transaction.
func timeWriteTransactions(db *gorm.DB, slow, slowCommit time.Duration, logf func(string, ...any), metrics *operationMetrics) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	pool := &writePool{DB: sqlDB, slow: slow, slowCommit: slowCommit, logf: logf, metrics: metrics}
	db.ConnPool = pool
	db.Statement.ConnPool = pool
	return nil
}

// GetDBConn is the database/sql pool, for gorm.DB.DB.
func (p *writePool) GetDBConn() (*sql.DB, error) {
	return p.DB, nil
}

// BeginTx begins a transaction and notes when, and the stack that began it.
// The clock starts once the connection is taken and BEGIN has run, so it
// counts the time the transaction held the connection, not its wait for one.
// The wait is what the operation metrics record as `begin`.
func (p *writePool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	asked := time.Now()
	tx, err := p.DB.BeginTx(ctx, opts)
	p.metrics.record(ctx, "begin", asked, err)
	if err != nil {
		return nil, err
	}
	callers := make([]uintptr, 32)
	callers = callers[:runtime.Callers(2, callers)]
	return &writeTx{Tx: tx, ctx: ctx, pool: p, began: time.Now(), callers: callers}, nil
}

// writeTx is a transaction writePool began.
type writeTx struct {
	*sql.Tx
	// ctx is the one it began with, whose end rolls it back: a commit after
	// that may answer only ErrTxDone, and ctx says whether the caller went.
	ctx     context.Context
	pool    *writePool
	began   time.Time
	callers []uintptr
	ended   bool
}

// GetDBConn is the database/sql pool the transaction came from, for
// gorm.DB.DB inside the transaction.
func (t *writeTx) GetDBConn() (*sql.DB, error) {
	return t.pool.DB, nil
}

// Commit commits. A COMMIT that failed, or a transaction database/sql had
// already rolled back because its context ended (ErrTxDone), is logged with
// the error, not as committed.
//
// The line also says how long the COMMIT itself took. SQLite runs its
// automatic WAL checkpoint inside the commit that crosses its threshold, and
// syncs the WAL there, so a transaction whose time went to its commit points
// at the disk or a checkpoint rather than at its own statements.
func (t *writeTx) Commit() error {
	began := time.Now()
	err := t.Tx.Commit()
	took := time.Since(began)
	t.pool.metrics.record(t.ctx, "commit", began, err)
	if err != nil {
		t.end(fmt.Sprintf("commit failed after %s: %v", took.Round(time.Millisecond), err), took)
	} else {
		t.end(fmt.Sprintf("committed in %s", took.Round(time.Millisecond)), took)
	}
	return err
}

// Rollback rolls back. GORM also calls it after a Commit that failed, which
// database/sql answers with ErrTxDone; the transaction was logged once
// already, by the Commit.
func (t *writeTx) Rollback() error {
	err := t.Tx.Rollback()
	t.end("rolled back", 0)
	return err
}

// end logs the transaction once, if it held its connection for slow or its
// commit took slowCommit.
func (t *writeTx) end(how string, commit time.Duration) {
	if t.ended {
		return
	}
	t.ended = true
	held := time.Since(t.began)
	if held < t.pool.slow && commit < t.pool.slowCommit {
		return
	}
	t.pool.logf("database: write transaction held its connection for %s (%s), begun by %s",
		held.Round(time.Millisecond), how, describeCallers(t.callers))
}

// callerFrames is how many of the repository's own frames a long write
// transaction's log line names: the store method that began it, and what
// called that.
const callerFrames = 3

// describeCallers names the first callerFrames frames of callers that are
// this repository's code, innermost first, skipping GORM and database/sql.
func describeCallers(callers []uintptr) string {
	const module = "github.com/discobox-ai/discobox/"
	frames := runtime.CallersFrames(callers)
	var named []string
	for len(named) < callerFrames {
		frame, more := frames.Next()
		if strings.HasPrefix(frame.Function, module) {
			fn := frame.Function[strings.LastIndex(frame.Function, "/")+1:]
			named = append(named, fmt.Sprintf("%s (%s:%d)", fn, filepath.Base(frame.File), frame.Line))
		}
		if !more {
			break
		}
	}
	if len(named) == 0 {
		return "code outside this repository"
	}
	return strings.Join(named, " < ")
}
