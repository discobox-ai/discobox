package database

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/x/gormdb"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// MoveConfig is what MoveToPostgres moves, and where.
type MoveConfig struct {
	// Source is the SQLite file. It is only read: a snapshot of it is what
	// is migrated and copied.
	Source string
	// Scratch is a directory the snapshot is made in, removed after; the
	// server's data directory, which is on the disk that already holds the
	// file.
	Scratch string
	// Target is the PostgreSQL DSN.
	Target string
	// Replace drops every table in the target's schema first. Without it a
	// target holding any table is refused.
	Replace bool
	// Check runs in the target's transaction once every row is copied, and
	// fails the move by returning an error. The server opens every sealed
	// value with its configured provider here.
	Check func(ctx context.Context, tx *gorm.DB) error
}

// TableCount is a table's row count in the source and in the target after
// the copy.
type TableCount struct {
	Table  string
	Source int64
	Target int64
}

// MoveToPostgres copies a stopped server's SQLite database into a
// PostgreSQL database (ADR 26-12-09-704). The caller holds the data
// directory's lock.
//
//  1. A snapshot of the file (VACUUM INTO) is migrated with Migrate, so a
//     file from any release reaches this release's schema and the file
//     itself is never written. A table that Migrate leaves for the running
//     server to drop is dropped from the snapshot.
//  2. In one transaction on the target: an existing table is refused, or
//     with Replace dropped; Migrate makes the schema; whatever its steps
//     wrote is truncated; every table is copied, in foreign-key order, as
//     stored; counts are compared; Check runs. Anything failing rolls the
//     transaction back, leaving the target as it was.
func MoveToPostgres(ctx context.Context, cfg MoveConfig) ([]TableCount, error) {
	if gormdb.DetectDriver(cfg.Target) != gormdb.DriverPostgres {
		return nil, errors.New("the target must be a postgres:// or postgresql:// DSN")
	}
	scratch, err := os.MkdirTemp(cfg.Scratch, "migrate-database-")
	if err != nil {
		return nil, fmt.Errorf("make the snapshot directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()

	snapshot := filepath.Join(scratch, "discobox.db")
	if err := snapshotSQLite(ctx, cfg.Source, snapshot); err != nil {
		return nil, err
	}
	source, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + snapshot})
	if err != nil {
		return nil, fmt.Errorf("open the snapshot: %w", err)
	}
	defer source.Close()
	if err := source.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("migrate the snapshot to this release's schema: %w", err)
	}
	// Migrate leaves it for an older server that may be live beside this one
	// (ADR 26-12-31-025 §5). No server uses a snapshot.
	if err := source.Write.WithContext(ctx).Migrator().DropTable("sandbox_inventories"); err != nil {
		return nil, fmt.Errorf("drop sandbox_inventories from the snapshot: %w", err)
	}

	target, err := New(Config{Driver: gormdb.DriverPostgres, DSN: cfg.Target})
	if err != nil {
		return nil, fmt.Errorf("open the target: %w", err)
	}
	defer target.Close()

	var counts []TableCount
	err = target.Write.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := prepareTarget(tx, cfg.Replace); err != nil {
			return err
		}
		// The target's pools, for the steps that ask them rather than
		// the transaction: RewriteTimesUTC, which has nothing to do on
		// Postgres.
		if err := (&DB{Write: tx, Read: tx, pools: target.pools}).Migrate(ctx); err != nil {
			return fmt.Errorf("make the schema on the target: %w", err)
		}
		var err error
		if counts, err = copyTables(ctx, source.Write.WithContext(ctx), tx); err != nil {
			return err
		}
		if cfg.Check != nil {
			return cfg.Check(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return counts, err
	}
	return counts, nil
}

// snapshotSQLite writes a consistent copy of the file at path to dest,
// through a read-only connection: VACUUM INTO reads one transaction's view,
// whatever the WAL holds, and writes nothing to the source.
func snapshotSQLite(ctx context.Context, path, dest string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("the SQLite database: %w", err)
	}
	name := url.URL{Path: filepath.ToSlash(path)}
	db, err := gorm.Open(sqlite.Open("file:"+name.EscapedPath()+"?mode=ro&_pragma=busy_timeout(5000)"), &gorm.Config{
		Logger: newSQLLogger(os.Stderr, slowSQL),
	})
	if err != nil {
		return fmt.Errorf("open the SQLite database read-only: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	if err := db.WithContext(ctx).Exec("VACUUM INTO ?", dest).Error; err != nil {
		return fmt.Errorf("snapshot the SQLite database: %w", err)
	}
	return nil
}

// prepareTarget refuses a target schema holding any table, or with replace
// drops them all.
func prepareTarget(tx *gorm.DB, replace bool) error {
	tables, err := postgresTables(tx)
	if err != nil {
		return err
	}
	if len(tables) == 0 {
		return nil
	}
	if !replace {
		return fmt.Errorf("the target is not empty: its schema has %d tables (%s); migrate into an empty database, or replace what it holds", len(tables), strings.Join(firstN(tables, 5), ", "))
	}
	for _, table := range tables {
		if err := tx.Exec("DROP TABLE IF EXISTS " + quoteIdent(table) + " CASCADE").Error; err != nil {
			return fmt.Errorf("drop %s on the target: %w", table, err)
		}
	}
	return nil
}

func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return append(slices.Clone(s[:n]), "…")
}

// postgresTables lists the base tables of the connection's current schema.
func postgresTables(tx *gorm.DB) ([]string, error) {
	var tables []string
	err := tx.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' ORDER BY table_name`).Scan(&tables).Error
	if err != nil {
		return nil, fmt.Errorf("list the target's tables: %w", err)
	}
	return tables, nil
}

type column struct {
	name string
	// kind is the target's information_schema data_type, or for a source
	// column the declared SQLite type.
	kind string
}

// copyTables copies every table of src into dst, which has the same schema
// (both migrated by this release). A table on one side only fails the copy,
// and so does a column only the target has. A column only the source has is
// one no model declares that an upgrade left in place, retired before its
// release dropped what it retired or kept for its history
// (sandboxes.applied_commits): it is added to the target and moves with its
// rows, since nothing here can tell which of them anybody still wants.
func copyTables(ctx context.Context, src, dst *gorm.DB) ([]TableCount, error) {
	srcTables, err := sqliteTables(src)
	if err != nil {
		return nil, err
	}
	dstTables, err := postgresTables(dst)
	if err != nil {
		return nil, err
	}
	for _, t := range srcTables {
		if !slices.Contains(dstTables, t) {
			return nil, fmt.Errorf("table %s of the SQLite database has no table on the target", t)
		}
	}
	for _, t := range dstTables {
		if !slices.Contains(srcTables, t) {
			return nil, fmt.Errorf("table %s on the target has no table in the SQLite database", t)
		}
	}
	order, err := foreignKeyOrder(dst, dstTables)
	if err != nil {
		return nil, err
	}
	// Whatever Migrate's own steps wrote on the empty target is replaced by
	// what the source holds. TRUNCATE fires no row trigger, so the child
	// authority versions are not advanced by clearing it.
	quoted := make([]string, len(order))
	for i, t := range order {
		quoted[i] = quoteIdent(t)
	}
	if err := dst.Exec("TRUNCATE " + strings.Join(quoted, ", ")).Error; err != nil {
		return nil, fmt.Errorf("clear the target: %w", err)
	}

	counts := make([]TableCount, 0, len(order))
	for _, table := range order {
		count, err := copyTable(ctx, src, dst, table)
		if err != nil {
			return counts, fmt.Errorf("copy %s: %w", table, err)
		}
		counts = append(counts, count)
	}
	for _, c := range counts {
		if c.Source != c.Target {
			return counts, fmt.Errorf("table %s has %d rows in the SQLite database and %d on the target", c.Table, c.Source, c.Target)
		}
	}
	return counts, nil
}

func sqliteTables(db *gorm.DB) ([]string, error) {
	var tables []string
	if err := db.Raw(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`).
		Scan(&tables).Error; err != nil {
		return nil, fmt.Errorf("list the SQLite database's tables: %w", err)
	}
	return tables, nil
}

func sqliteColumns(db *gorm.DB, table string) ([]column, error) {
	rows, err := db.Raw("SELECT name, type FROM pragma_table_info(?) ORDER BY cid", table).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []column
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.name, &c.kind); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

func postgresColumns(db *gorm.DB, table string) ([]column, error) {
	rows, err := db.Raw(`SELECT column_name, data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = ? ORDER BY ordinal_position`, table).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []column
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.name, &c.kind); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

// foreignKeyOrder orders tables so each comes after every table its foreign
// keys reference, by name where nothing orders them. A foreign key of a table
// to itself, or a cycle, is refused: no model declares one, and copying one
// would need its rows ordered too.
func foreignKeyOrder(db *gorm.DB, tables []string) ([]string, error) {
	var edges []struct{ Child, Parent string }
	if err := db.Raw(`SELECT t.relname AS child, r.relname AS parent
		FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.conrelid
		JOIN pg_class r ON r.oid = c.confrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE c.contype = 'f' AND n.nspname = current_schema()`).Scan(&edges).Error; err != nil {
		return nil, fmt.Errorf("read the target's foreign keys: %w", err)
	}
	parents := map[string][]string{}
	for _, e := range edges {
		if e.Child == e.Parent {
			return nil, fmt.Errorf("table %s has a foreign key to itself", e.Child)
		}
		parents[e.Child] = append(parents[e.Child], e.Parent)
	}
	done := map[string]bool{}
	var order []string
	for len(order) < len(tables) {
		progressed := false
		for _, t := range tables {
			if done[t] {
				continue
			}
			ready := true
			for _, p := range parents[t] {
				if !done[p] {
					ready = false
					break
				}
			}
			if ready {
				done[t] = true
				order = append(order, t)
				progressed = true
			}
		}
		if !progressed {
			return nil, errors.New("the target's foreign keys form a cycle")
		}
	}
	return order, nil
}

// maxParams is PostgreSQL's limit on one statement's bind parameters.
const maxParams = 65535

func copyTable(ctx context.Context, src, dst *gorm.DB, table string) (TableCount, error) {
	count := TableCount{Table: table}
	srcCols, err := sqliteColumns(src, table)
	if err != nil {
		return count, err
	}
	dstCols, err := postgresColumns(dst, table)
	if err != nil {
		return count, err
	}
	kinds := map[string]string{}
	for _, c := range dstCols {
		kinds[c.name] = c.kind
	}
	for _, c := range srcCols {
		if _, ok := kinds[c.name]; ok {
			continue
		}
		kind := postgresTypeFor(c.kind)
		if err := dst.Exec("ALTER TABLE " + quoteIdent(table) + " ADD COLUMN " + quoteIdent(c.name) + " " + kind).Error; err != nil {
			return count, fmt.Errorf("add column %s, which only the SQLite database has: %w", c.name, err)
		}
		kinds[c.name] = kind
	}
	for _, c := range dstCols {
		if !slices.ContainsFunc(srcCols, func(s column) bool { return s.name == c.name }) {
			return count, fmt.Errorf("column %s on the target has no column in the SQLite database", c.name)
		}
	}

	names := make([]string, len(srcCols))
	for i, c := range srcCols {
		names[i] = quoteIdent(c.name)
	}
	list := strings.Join(names, ", ")
	if err := src.Raw("SELECT count(*) FROM " + quoteIdent(table)).Scan(&count.Source).Error; err != nil {
		return count, err
	}
	rows, err := src.Raw("SELECT " + list + " FROM " + quoteIdent(table)).Rows()
	if err != nil {
		return count, err
	}
	defer rows.Close()

	pool := dst.Statement.ConnPool
	batch := max(1, min(500, maxParams/len(srcCols)))
	var args []any
	pending := 0
	flush := func() error {
		if pending == 0 {
			return nil
		}
		var b strings.Builder
		b.WriteString("INSERT INTO " + quoteIdent(table) + " (" + list + ") VALUES ")
		n := 1
		for r := range pending {
			if r > 0 {
				b.WriteString(", ")
			}
			b.WriteByte('(')
			for c := range srcCols {
				if c > 0 {
					b.WriteString(", ")
				}
				b.WriteString("$" + strconv.Itoa(n))
				n++
			}
			b.WriteByte(')')
		}
		if _, err := pool.ExecContext(ctx, b.String(), args...); err != nil {
			return err
		}
		args, pending = args[:0], 0
		return nil
	}
	values := make([]any, len(srcCols))
	dest := make([]any, len(srcCols))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return count, err
		}
		for i, c := range srcCols {
			v, err := toPostgres(values[i], kinds[c.name])
			if err != nil {
				return count, fmt.Errorf("column %s: %w", c.name, err)
			}
			args = append(args, v)
		}
		pending++
		if pending == batch {
			if err := flush(); err != nil {
				return count, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return count, err
	}
	if err := flush(); err != nil {
		return count, err
	}
	if err := advanceSequences(dst, table); err != nil {
		return count, err
	}
	if err := dst.Raw("SELECT count(*) FROM " + quoteIdent(table)).Scan(&count.Target).Error; err != nil {
		return count, err
	}
	return count, nil
}

// advanceSequences moves each sequence a table's column draws from past the
// copied values, so the next row the server inserts does not collide with
// one copied. No model declares such a column today.
func advanceSequences(db *gorm.DB, table string) error {
	var cols []string
	if err := db.Raw(`SELECT column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = ? AND (column_default LIKE 'nextval(%' OR is_identity = 'YES')`, table).
		Scan(&cols).Error; err != nil {
		return err
	}
	for _, c := range cols {
		if err := db.Exec("SELECT setval(pg_get_serial_sequence(?, ?), COALESCE((SELECT max("+quoteIdent(c)+") FROM "+quoteIdent(table)+"), 0) + 1, false)",
			quoteIdent(table), c).Error; err != nil {
			return fmt.Errorf("advance the sequence of %s.%s: %w", table, c, err)
		}
	}
	return nil
}

// postgresTypeFor is the target type for a column only the source has, by
// SQLite's type affinity rules.
func postgresTypeFor(declared string) string {
	d := strings.ToUpper(declared)
	switch {
	case strings.Contains(d, "INT"):
		return "bigint"
	case strings.Contains(d, "CHAR"), strings.Contains(d, "CLOB"), strings.Contains(d, "TEXT"):
		return "text"
	case d == "" || strings.Contains(d, "BLOB"), d == "BYTEA":
		return "bytea"
	case strings.Contains(d, "REAL"), strings.Contains(d, "FLOA"), strings.Contains(d, "DOUBLE"):
		return "double precision"
	case strings.Contains(d, "DATE"), strings.Contains(d, "TIME"):
		return "timestamp with time zone"
	default:
		// NUMERIC affinity, which a retired boolean has: SQLite keeps
		// whatever was written, so its text is what is sure to carry.
		return "text"
	}
}

// sqliteTimeLayouts are the forms a time is stored in by the SQLite driver
// (its write format first) and by SQLite's own date functions.
var sqliteTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02",
}

// toPostgres converts a value as the SQLite driver reads it to what the
// target column of kind (an information_schema data_type) takes. Nothing is
// reformatted beyond the type: text stays the same text, bytes the same
// bytes, and a time the same instant, cut to the microsecond, which is all
// PostgreSQL keeps.
func toPostgres(v any, kind string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch kind {
	case "boolean":
		switch x := v.(type) {
		case bool:
			return x, nil
		case int64:
			return x != 0, nil
		case float64:
			return x != 0, nil
		case string:
			return strconv.ParseBool(x)
		}
	case "smallint", "integer", "bigint":
		switch x := v.(type) {
		case int64:
			return x, nil
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		case float64:
			if x == float64(int64(x)) {
				return int64(x), nil
			}
		case string:
			return strconv.ParseInt(x, 10, 64)
		}
	case "numeric", "real", "double precision":
		switch x := v.(type) {
		case int64, float64:
			return x, nil
		case string:
			return strconv.ParseFloat(x, 64)
		}
	case "text", "character varying", "character", "json", "jsonb":
		switch x := v.(type) {
		case string:
			return x, nil
		case []byte:
			return string(x), nil
		case int64:
			return strconv.FormatInt(x, 10), nil
		case float64:
			return strconv.FormatFloat(x, 'g', -1, 64), nil
		case bool:
			return strconv.FormatBool(x), nil
		}
	case "bytea":
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		}
	case "timestamp with time zone", "timestamp without time zone", "date":
		switch x := v.(type) {
		case time.Time:
			return x, nil
		case string:
			for _, layout := range sqliteTimeLayouts {
				if t, err := time.Parse(layout, x); err == nil {
					return t, nil
				}
			}
			return nil, fmt.Errorf("%q is not a time", x)
		}
	default:
		return v, nil
	}
	return nil, fmt.Errorf("a %T value does not convert to %s", v, kind)
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
