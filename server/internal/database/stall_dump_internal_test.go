package database

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// TestStallDumpWrittenWhileStatementRuns checks a statement that runs past
// the threshold has the goroutines dumped while it is still running (the
// dump shows it waiting), and that a second stall within the interval takes
// no second dump.
func TestStallDumpWrittenWhileStatementRuns(t *testing.T) {
	pools, err := gormdb.Open(gormdb.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	dir := filepath.Join(t.TempDir(), "stalls")
	logged := &logLines{}
	dumps := newStallDumps(dir)
	dumps.after, dumps.logf = 20*time.Millisecond, logged.logf
	if err := dumps.watch(pools.Read); err != nil {
		t.Fatalf("watch: %v", err)
	}
	// A statement that stalls: a callback in the middle of its chain holds
	// it, as a wait on the disk would.
	if err := pools.Read.Callback().Row().Register("test:stall", func(*gorm.DB) {
		time.Sleep(200 * time.Millisecond)
	}); err != nil {
		t.Fatalf("register stall: %v", err)
	}
	for range 2 {
		var one int
		if err := pools.Read.Raw("SELECT 1").Scan(&one).Error; err != nil {
			t.Fatalf("select: %v", err)
		}
	}
	paths, err := filepath.Glob(filepath.Join(dir, "goroutines-*.txt"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("dumps = %q (%v), want one", paths, err)
	}
	dump, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	if !strings.Contains(string(dump), "database.TestStallDumpWrittenWhileStatementRuns") {
		t.Fatal("the dump does not show the stalled statement's goroutine")
	}
	if lines := logged.all(); len(lines) != 1 || !strings.Contains(lines[0], paths[0]) {
		t.Fatalf("logged %q, want one line naming the dump", lines)
	}
}

// TestStallDumpQuickStatementTakesNone checks a statement that ends before
// the threshold leaves no dump.
func TestStallDumpQuickStatementTakesNone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stalls")
	db, err := New(Config{
		Driver:       gormdb.DriverSQLite,
		DSN:          "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"),
		StallDumpDir: dir,
	})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var one int
	if err := db.Read.Raw("SELECT 1").Scan(&one).Error; err != nil {
		t.Fatalf("select: %v", err)
	}
	if err := db.Write.Exec("CREATE TABLE t (id INTEGER)").Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	time.Sleep(stallAfter + 200*time.Millisecond)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("stall directory exists (%v), want no dump", err)
	}
}
