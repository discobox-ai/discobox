package database

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// A statement its caller canceled did not fail. One canceled while it runs
// ends in SQLite's "interrupted (9)"; one canceled before it starts ends in
// context.Canceled. A statement that fails on its own is still logged.
func TestSQLLogLeavesOutCanceledStatements(t *testing.T) {
	db := openTestDB(t)
	var out bytes.Buffer
	// An hour's threshold keeps slow-statement lines out of the log.
	tx := db.Read.Session(&gorm.Session{Logger: newSQLLogger(&out, time.Hour)})
	// Long enough to be canceled while it runs, and bounded so that a cancel
	// that does not reach it fails the test instead of hanging it. It runs
	// through Exec: the driver interrupts a running Exec, but a query only
	// while it is being prepared.
	const long = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 20000000) SELECT count(*) FROM n"
	var count int64

	ctx, cancel := context.WithCancel(t.Context())
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	defer timer.Stop()
	running := tx.WithContext(ctx).Exec(long).Error
	if running == nil || !strings.Contains(running.Error(), "interrupted") {
		t.Fatalf("the statement canceled while running returned %v, want SQLite's interrupted error", running)
	}
	if logged := out.String(); logged != "" {
		t.Errorf("canceled while running (%v), logged:\n%s", running, logged)
	}
	out.Reset()

	before := tx.WithContext(ctx).Raw("SELECT 1").Scan(&count).Error
	if before == nil {
		t.Fatal("the statement canceled before it started succeeded")
	}
	if logged := out.String(); logged != "" {
		t.Errorf("canceled before it started (%v), logged:\n%s", before, logged)
	}
	out.Reset()

	if err := tx.WithContext(t.Context()).Raw("SELECT nope").Scan(&count).Error; err == nil {
		t.Fatal("the statement naming a missing column succeeded")
	}
	if !strings.Contains(out.String(), "SELECT nope") {
		t.Errorf("a failed statement is not in the log: %q", out.String())
	}
	// GORM names the first caller outside its own source, so a logger that
	// wraps GORM's must not become the line every statement is logged from.
	if !strings.Contains(out.String(), "sqllog_cancel_internal_test.go:") {
		t.Errorf("a failed statement is not logged from the line that ran it: %q", out.String())
	}
}

// A statement that ran past the slow threshold before its caller canceled it
// is still logged as slow, without the error the cancel ended it with.
func TestSQLLogKeepsASlowCanceledStatement(t *testing.T) {
	db := openTestDB(t)
	var out bytes.Buffer
	tx := db.Read.Session(&gorm.Session{Logger: newSQLLogger(&out, 50*time.Millisecond)})
	const long = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 20000000) SELECT count(*) FROM n"

	ctx, cancel := context.WithCancel(t.Context())
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	defer timer.Stop()
	if err := tx.WithContext(ctx).Exec(long).Error; err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("the statement canceled while running returned %v, want SQLite's interrupted error", err)
	}
	logged := out.String()
	if !strings.Contains(logged, "SLOW SQL") || !strings.Contains(logged, "WITH RECURSIVE") {
		t.Errorf("a slow canceled statement is not logged as slow:\n%s", logged)
	}
	if strings.Contains(logged, "interrupted") {
		t.Errorf("a slow canceled statement is logged with its error:\n%s", logged)
	}
	if !strings.Contains(logged, "sqllog_cancel_internal_test.go:") {
		t.Errorf("a slow statement is not logged from the line that ran it:\n%s", logged)
	}
}
