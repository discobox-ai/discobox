package database

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// logLines collects what a logf was given.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// openTimedWrites opens a SQLite file whose write transactions log at slow.
func openTimedWrites(t *testing.T, slow time.Duration) (*gormdb.Pools, *logLines) {
	t.Helper()
	pools, err := gormdb.Open(gormdb.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	logged := &logLines{}
	metrics, err := newOperationMetrics()
	if err != nil {
		t.Fatalf("operation metrics: %v", err)
	}
	if err := timeWriteTransactions(pools.Write, slow, time.Hour, logged.logf, metrics); err != nil {
		t.Fatalf("time write transactions: %v", err)
	}
	if err := pools.Write.Exec("CREATE TABLE held (id INTEGER PRIMARY KEY)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	return pools, logged
}

// TestWriteTransactionHeldLongIsLogged checks a write transaction that holds
// its connection past the threshold is logged once, with how it ended and
// the code that began it, and that its nested transaction and its
// gorm.DB.DB work as they would on a *sql.Tx.
func TestWriteTransactionHeldLongIsLogged(t *testing.T) {
	pools, logged := openTimedWrites(t, 50*time.Millisecond)
	err := pools.Write.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO held (id) VALUES (1)").Error; err != nil {
			return err
		}
		if _, err := tx.DB(); err != nil {
			return fmt.Errorf("DB inside a transaction: %w", err)
		}
		if err := tx.Transaction(func(nested *gorm.DB) error {
			return nested.Exec("INSERT INTO held (id) VALUES (2)").Error
		}); err != nil {
			return err
		}
		time.Sleep(80 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatalf("transaction: %v", err)
	}
	var rows int64
	if err := pools.Read.Raw("SELECT COUNT(*) FROM held").Scan(&rows).Error; err != nil || rows != 2 {
		t.Fatalf("rows after commit = %d (%v), want 2", rows, err)
	}
	lines := logged.all()
	if len(lines) != 1 {
		t.Fatalf("logged %q, want one line", lines)
	}
	if !strings.Contains(lines[0], "(committed in ") || !strings.Contains(lines[0], "database.TestWriteTransactionHeldLongIsLogged") {
		t.Fatalf("logged %q, want the commit and this test as the caller", lines[0])
	}
	if strings.Contains(lines[0], "gorm.io") {
		t.Fatalf("logged %q, which names GORM's frames", lines[0])
	}
}

// TestWriteTransactionRolledBackIsLoggedOnce checks a failed transaction is
// logged as rolled back, once, and a quick one not at all.
func TestWriteTransactionRolledBackIsLoggedOnce(t *testing.T) {
	pools, logged := openTimedWrites(t, 50*time.Millisecond)
	if err := pools.Write.Transaction(func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO held (id) VALUES (1)").Error
	}); err != nil {
		t.Fatalf("quick transaction: %v", err)
	}
	failed := errors.New("failed")
	err := pools.Write.Transaction(func(*gorm.DB) error {
		time.Sleep(80 * time.Millisecond)
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("transaction = %v, want %v", err, failed)
	}
	lines := logged.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "(rolled back)") {
		t.Fatalf("logged %q, want one rollback", lines)
	}
}

// TestWriteTransactionContextEndedIsLoggedAsFailed checks a transaction
// whose context ended while it held the connection, which database/sql rolls
// back by itself, is logged with the commit's error and not as committed.
func TestWriteTransactionContextEndedIsLoggedAsFailed(t *testing.T) {
	pools, logged := openTimedWrites(t, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := pools.Write.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO held (id) VALUES (1)").Error; err != nil {
			return err
		}
		time.Sleep(80 * time.Millisecond)
		cancel()
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	if err == nil {
		t.Fatal("transaction committed after its context ended")
	}
	lines := logged.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "(commit failed after ") {
		t.Fatalf("logged %q, want one failed commit", lines)
	}
}

// TestWriteTransactionSlowCommitIsLogged checks a transaction that held its
// connection briefly is still logged when its commit alone took slowCommit,
// as one that ran SQLite's automatic checkpoint does, and one whose commit
// was quick is not.
func TestWriteTransactionSlowCommitIsLogged(t *testing.T) {
	logged := &logLines{}
	pool := &writePool{slow: time.Hour, slowCommit: 200 * time.Millisecond, logf: logged.logf}
	quick := &writeTx{pool: pool, began: time.Now()}
	quick.end("committed in 1ms", time.Millisecond)
	slowCommit := &writeTx{pool: pool, began: time.Now()}
	slowCommit.end("committed in 300ms", 300*time.Millisecond)
	lines := logged.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "(committed in 300ms)") {
		t.Fatalf("logged %q, want only the slow commit", lines)
	}
}

// TestWriteTransactionConnectionStillWorks checks gorm.DB.Connection, which
// the upkeep runs on, still reaches the write pool through it.
func TestWriteTransactionConnectionStillWorks(t *testing.T) {
	pools, _ := openTimedWrites(t, time.Hour)
	if err := pools.Write.Connection(func(conn *gorm.DB) error {
		return conn.Exec("INSERT INTO held (id) VALUES (1)").Error
	}); err != nil {
		t.Fatalf("connection: %v", err)
	}
	sqlDB, err := pools.Write.DB()
	if err != nil || sqlDB.Stats().MaxOpenConnections != 1 {
		t.Fatalf("write pool = %v (%v), want the one-connection pool", sqlDB, err)
	}
}
