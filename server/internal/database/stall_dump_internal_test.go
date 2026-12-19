package database

import (
	"os"
	"path/filepath"
	"runtime"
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
	dumps := &stallDumps{dir: dir, after: 20 * time.Millisecond, every: time.Hour, keep: 5, logf: logged.logf}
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
	// Windows keeps no POSIX permission bits: a file there reads back as
	// 0666 whatever it was created with.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(paths[0])
		if err != nil {
			t.Fatalf("stat dump: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("dump mode = %v, want 0600", info.Mode().Perm())
		}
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

// TestStallDumpsKeepsTheNewest checks the directory keeps only the newest
// dumps.
func TestStallDumpsKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	dumps := &stallDumps{dir: dir, after: time.Second, every: 0, keep: 2, logf: (&logLines{}).logf}
	base := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)
	for i := range 4 {
		if _, err := dumps.write(base.Add(time.Duration(i) * time.Second)); err != nil {
			t.Fatalf("write dump: %v", err)
		}
	}
	dumps.prune()
	paths, _ := filepath.Glob(filepath.Join(dir, "goroutines-*.txt"))
	want := []string{
		filepath.Join(dir, "goroutines-20261219T040002.000Z.txt"),
		filepath.Join(dir, "goroutines-20261219T040003.000Z.txt"),
	}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("kept %q, want %q", paths, want)
	}
}
