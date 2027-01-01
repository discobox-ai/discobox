package database

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/x/gormdb"
	"gorm.io/gorm"
)

// postgresTarget is a DSN for a schema of its own in the PostgreSQL
// DISCOBOX_TEST_POSTGRES_DSN names, dropped when the test ends. CI runs this
// package's PostgreSQL tests against a real server (task test:postgres).
func postgresTarget(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DISCOBOX_TEST_POSTGRES_DSN to move a SQLite database into a real PostgreSQL")
	}
	admin, err := New(Config{Driver: gormdb.DriverPostgres, DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("move_%d", time.Now().UnixNano())
	if err := admin.Write.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Write.Exec("DROP SCHEMA " + schema + " CASCADE") })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "search_path=" + schema
}

func openPostgres(t *testing.T, dsn string) *DB {
	t.Helper()
	db, err := New(Config{Driver: gormdb.DriverPostgres, DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// fill writes a row into every table of db, in foreign-key order, with a
// value in every column: a table or column the move does not carry is then a
// row or a value missing on the target. Text is "null", which every JSON
// column decodes and every text key matches, so each foreign key finds its
// parent; numbers are 1.
func fill(t *testing.T, db *gorm.DB) {
	t.Helper()
	tables, err := sqliteTables(db)
	if err != nil {
		t.Fatal(err)
	}
	parents := map[string][]string{}
	for _, table := range tables {
		var refs []string
		if err := db.Raw(`SELECT "table" FROM pragma_foreign_key_list(?)`, table).Scan(&refs).Error; err != nil {
			t.Fatal(err)
		}
		parents[table] = refs
	}
	done := map[string]bool{}
	for len(done) < len(tables) {
		progressed := false
		for _, table := range tables {
			if done[table] || slices.ContainsFunc(parents[table], func(p string) bool { return !done[p] && p != table }) {
				continue
			}
			cols, err := sqliteColumns(db, table)
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, len(cols))
			marks := make([]string, len(cols))
			args := make([]any, len(cols))
			for i, c := range cols {
				names[i], marks[i] = quoteIdent(c.name), "?"
				args[i] = fillValue(t, table, c)
			}
			if err := db.Exec("INSERT INTO "+quoteIdent(table)+" ("+strings.Join(names, ", ")+") VALUES ("+strings.Join(marks, ", ")+")", args...).Error; err != nil {
				t.Fatalf("fill %s: %v", table, err)
			}
			done[table], progressed = true, true
		}
		if !progressed {
			t.Fatal("the SQLite database's foreign keys form a cycle")
		}
	}
}

// fillTime has microseconds, PostgreSQL's precision, and an offset, which
// the move keeps as the same instant.
var fillTime = time.Date(2026, 12, 9, 10, 11, 12, 123456000, time.FixedZone("", 2*3600))

func fillValue(t *testing.T, table string, c column) any {
	d := strings.ToUpper(c.kind)
	switch {
	case strings.Contains(d, "INT"):
		return int64(1)
	case strings.Contains(d, "CHAR"), strings.Contains(d, "CLOB"), strings.Contains(d, "TEXT"):
		return "null"
	case strings.Contains(d, "BLOB"), d == "BYTEA":
		return []byte{0, 1, 0xfe}
	case strings.Contains(d, "REAL"), strings.Contains(d, "FLOA"), strings.Contains(d, "DOUBLE"):
		return 1.5
	case strings.Contains(d, "DATE"), strings.Contains(d, "TIME"):
		return fillTime
	case strings.Contains(d, "NUMERIC"), strings.Contains(d, "BOOL"):
		return int64(1)
	default:
		t.Fatalf("%s.%s: no value for SQLite type %q", table, c.name, c.kind)
		return nil
	}
}

// rowsOf reads every row of table, each value rendered on its own, without
// the move's conversion, so that a value the move rewrites reads differently:
// a time as its UTC instant cut to the microsecond, PostgreSQL's precision,
// bytes in hex, a boolean as SQLite stores it (1 or 0), a number as its
// digits, text as it is.
func rowsOf(t *testing.T, db *gorm.DB, table string, cols []string) []string {
	t.Helper()
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = quoteIdent(c)
	}
	rows, err := db.Raw("SELECT " + strings.Join(quoted, ", ") + " FROM " + quoteIdent(table)).Rows()
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	values := make([]any, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i, c := range cols {
			switch x := values[i].(type) {
			case nil:
				parts[i] = "NULL"
			case time.Time:
				parts[i] = x.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
			case []byte:
				parts[i] = hex.EncodeToString(x)
			case bool:
				parts[i] = "0"
				if x {
					parts[i] = "1"
				}
			default:
				parts[i] = fmt.Sprint(x)
			}
			parts[i] = c + "=" + parts[i]
		}
		out = append(out, strings.Join(parts, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// requireSameRows fails unless the target holds every table of the SQLite
// database with the same rows, value for value.
func requireSameRows(t *testing.T, sqliteDB, pg *gorm.DB) {
	t.Helper()
	tables, err := sqliteTables(sqliteDB)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		srcCols, err := sqliteColumns(sqliteDB, table)
		if err != nil {
			t.Fatal(err)
		}
		dstCols, err := postgresColumns(pg, table)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]string{}
		for _, c := range dstCols {
			kinds[c.name] = c.kind
		}
		var names []string
		for _, c := range srcCols {
			if _, ok := kinds[c.name]; !ok {
				t.Fatalf("%s.%s is not on the target", table, c.name)
			}
			names = append(names, c.name)
		}
		want := rowsOf(t, sqliteDB, table, names)
		got := rowsOf(t, pg, table, names)
		if !slices.Equal(want, got) {
			t.Errorf("%s:\n SQLite   %q\n Postgres %q", table, want, got)
		}
	}
}

// TestMoveCarriesEveryTableAndColumn is what keeps the move maintained: every
// table this release's schema has gets a row with every column set, and the
// move must carry each value to PostgreSQL unchanged. A new table or column
// the move cannot carry fails it, and so does a value it rewrites.
func TestMoveCarriesEveryTableAndColumn(t *testing.T) {
	target := postgresTarget(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "discobox.db")
	source, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + path})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err := source.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fill(t, source.Write)
	// What the server's next start would make of the rows, which is what the
	// move's own Migrate of its snapshot makes of them too.
	if err := source.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	tables, err := sqliteTables(source.Write)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var n int64
		source.Write.Raw("SELECT count(*) FROM " + quoteIdent(table)).Scan(&n)
		if n == 0 {
			t.Fatalf("%s has no row to carry", table)
		}
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	checked := false
	counts, err := MoveToPostgres(ctx, MoveConfig{Source: path, Scratch: dir, Target: target,
		Check: func(context.Context, *gorm.DB) error { checked = true; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("the check did not run")
	}
	if len(counts) != len(tables) {
		t.Fatalf("counted %d tables, want %d", len(counts), len(tables))
	}
	for _, c := range counts {
		if c.Source == 0 || c.Source != c.Target {
			t.Errorf("%s: %d rows in SQLite, %d on the target", c.Table, c.Source, c.Target)
		}
	}
	pg := openPostgres(t, target)
	requireSameRows(t, source.Write, pg.Write)

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before, after) {
		t.Error("the move changed the SQLite file")
	}
	if entries, _ := os.ReadDir(dir); slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), "migrate-database-") }) {
		t.Error("the snapshot was left behind")
	}
	// The server's start on the target migrates it again.
	if err := pg.Migrate(ctx); err != nil {
		t.Fatalf("migrate the target as the server's start does: %v", err)
	}
}

// A database a release from before wrote moves too: the snapshot is migrated
// to this release's schema first, and a column kept only for its history
// (sandboxes.applied_commits) moves with it.
func TestMoveFromAReleaseSchema(t *testing.T) {
	target := postgresTarget(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "discobox.db")
	old, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + path})
	if err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile(filepath.Join("testdata", "releases", "v0.1.0.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Write.Exec(string(schema)).Error; err != nil {
		t.Fatal(err)
	}
	fill(t, old.Write)
	old.Close()

	if _, err := MoveToPostgres(ctx, MoveConfig{Source: path, Scratch: dir, Target: target}); err != nil {
		t.Fatal(err)
	}
	pg := openPostgres(t, target)
	var history string
	if err := pg.Write.Raw("SELECT applied_commits FROM sandboxes").Scan(&history).Error; err != nil {
		t.Fatal(err)
	}
	if history != "null" {
		t.Fatalf("applied_commits = %q, want the history the release kept", history)
	}
	if err := pg.Migrate(ctx); err != nil {
		t.Fatalf("migrate the target as the server's start does: %v", err)
	}
}

// A file from a release that stored inventories still has their table, which
// this release's schema does not. Migrate leaves it for the running server to
// drop, and the move does not need that server to have run.
func TestMoveLeavesOutTheInventories(t *testing.T) {
	target := postgresTarget(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "discobox.db")
	old, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + path})
	if err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile(filepath.Join("testdata", "releases", "v0.18.1.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Write.Exec(string(schema)).Error; err != nil {
		t.Fatal(err)
	}
	fill(t, old.Write)
	old.Close()

	counts, err := MoveToPostgres(ctx, MoveConfig{Source: path, Scratch: dir, Target: target})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(counts, func(c TableCount) bool { return c.Table == "sandboxes" && c.Target == 1 }) {
		t.Fatalf("counts = %v, want the sandbox carried", counts)
	}
	if openPostgres(t, target).Write.Migrator().HasTable("sandbox_inventories") {
		t.Fatal("the target has sandbox_inventories")
	}
}

// A target with a table in it is refused and left as it was, unless told to
// replace it; and a move that fails leaves the target as it found it.
func TestMoveLeavesTheTargetAsItWasUnlessItCommits(t *testing.T) {
	target := postgresTarget(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "discobox.db")
	source, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + path})
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	source.Close()

	pg := openPostgres(t, target)
	tables := func() []string {
		t.Helper()
		names, err := postgresTables(pg.Write)
		if err != nil {
			t.Fatal(err)
		}
		return names
	}

	refused := errors.New("refused by the check")
	if _, err := MoveToPostgres(ctx, MoveConfig{Source: path, Scratch: dir, Target: target,
		Check: func(context.Context, *gorm.DB) error { return refused }}); !errors.Is(err, refused) {
		t.Fatalf("move with a failing check: %v", err)
	}
	if got := tables(); len(got) != 0 {
		t.Fatalf("a failed move left tables on the target: %v", got)
	}

	if err := pg.Write.Exec("CREATE TABLE keep (x int)").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := MoveToPostgres(ctx, MoveConfig{Source: path, Scratch: dir, Target: target}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("move into a target with a table: %v", err)
	}
	if got := tables(); !slices.Equal(got, []string{"keep"}) {
		t.Fatalf("a refused move changed the target: %v", got)
	}
	if _, err := MoveToPostgres(ctx, MoveConfig{Source: path, Scratch: dir, Target: target, Replace: true}); err != nil {
		t.Fatalf("move replacing the target: %v", err)
	}
	if got := tables(); slices.Contains(got, "keep") || !slices.Contains(got, "sandboxes") {
		t.Fatalf("replace left %v", got)
	}
}
