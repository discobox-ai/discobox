package database

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/metrictest"
	"github.com/discobox-ai/x/gormdb"
)

const operationDuration = "discobox.db.operation.duration"

type meteredRow struct {
	ID   int `gorm:"primaryKey"`
	Name string
}

func openMetered(t *testing.T) (*DB, *metrictest.Reader) {
	t.Helper()
	metrics := metrictest.Install(t)
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Write.Exec("CREATE TABLE metered_rows (id INTEGER PRIMARY KEY, name TEXT)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	return db, metrics
}

// recorded is how many operations of each series run recorded.
func recorded(t *testing.T, metrics *metrictest.Reader, run func()) map[string]float64 {
	t.Helper()
	before := metrics.Collect(t, operationDuration)
	run()
	added := map[string]float64{}
	for series, count := range metrics.Collect(t, operationDuration) {
		if n := count - before[series]; n > 0 {
			added[series] = n
		}
	}
	return added
}

func TestOperationMetrics(t *testing.T) {
	db, metrics := openMetered(t)
	if err := db.Write.Create(&meteredRow{ID: 1, Name: "one"}).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		run  func() error
		fail bool
		want map[string]float64
	}{
		// A write GORM wraps in a transaction of its own is timed whole, and
		// so are that transaction's begin and commit.
		{name: "create", run: func() error { return db.Write.Create(&meteredRow{ID: 2}).Error },
			want: map[string]float64{"operation=create,outcome=ok": 1, "operation=begin,outcome=ok": 1, "operation=commit,outcome=ok": 1}},
		{name: "update", run: func() error {
			return db.Write.Model(&meteredRow{}).Where("id = ?", 1).Update("name", "uno").Error
		}, want: map[string]float64{"operation=update,outcome=ok": 1, "operation=begin,outcome=ok": 1, "operation=commit,outcome=ok": 1}},
		{name: "delete", run: func() error { return db.Write.Delete(&meteredRow{}, 2).Error },
			want: map[string]float64{"operation=delete,outcome=ok": 1, "operation=begin,outcome=ok": 1, "operation=commit,outcome=ok": 1}},
		{name: "query on the read pool", run: func() error { return db.Read.Find(&[]meteredRow{}).Error },
			want: map[string]float64{"operation=query,outcome=ok": 1}},
		{name: "raw", run: func() error { return db.Write.Exec("UPDATE metered_rows SET name = 'x'").Error },
			want: map[string]float64{"operation=raw,outcome=ok": 1}},
		{name: "row", run: func() error { var n int; return db.Read.Raw("SELECT 1").Scan(&n).Error },
			want: map[string]float64{"operation=row,outcome=ok": 1}},
		{name: "no row found is an answer", fail: true, run: func() error { return db.Read.First(&meteredRow{}, 99).Error },
			want: map[string]float64{"operation=query,outcome=ok": 1}},
		{name: "failed create rolls back", fail: true, run: func() error { return db.Write.Create(&meteredRow{ID: 1}).Error },
			want: map[string]float64{"operation=create,outcome=error": 1, "operation=begin,outcome=ok": 1}},
		{name: "failed query", fail: true, run: func() error { return db.Read.Table("missing").Find(&[]meteredRow{}).Error },
			want: map[string]float64{"operation=query,outcome=error": 1}},
		{name: "failed single row", fail: true, run: func() error {
			var n int
			return db.Read.Raw("SELECT nothing FROM missing").Row().Scan(&n)
		}, want: map[string]float64{"operation=row,outcome=error": 1}},
		{name: "caller gone", fail: true, run: func() error { return db.Read.WithContext(canceled).Find(&[]meteredRow{}).Error },
			want: map[string]float64{"operation=query,outcome=canceled": 1}},
		// GORM runs its callbacks to render the subquery, which never runs.
		{name: "subquery is not an operation", run: func() error {
			ids := db.Read.Model(&meteredRow{}).Select("id")
			return db.Read.Where("id IN (?)", ids).Find(&[]meteredRow{}).Error
		}, want: map[string]float64{"operation=query,outcome=ok": 1}},
		// A handle that already failed runs nothing.
		{name: "failed handle", fail: true, run: func() error {
			tx := db.Read.Session(&gorm.Session{})
			_ = tx.AddError(errors.New("already failed"))
			return tx.Find(&[]meteredRow{}).Error
		}, want: map[string]float64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := recorded(t, metrics, func() {
				if err := tc.run(); (err != nil) != tc.fail {
					t.Fatalf("error = %v, want one: %t", err, tc.fail)
				}
			})
			if !maps.Equal(got, tc.want) {
				t.Fatalf("recorded %v, want %v", got, tc.want)
			}
		})
	}
}

// A caller that goes away before its commit is canceled, not a failed commit,
// whether database/sql had already rolled the transaction back or not.
func TestACommitWhoseCallerWentAwayIsCanceled(t *testing.T) {
	db, metrics := openMetered(t)
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		tx := db.Write.WithContext(ctx).Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		got := recorded(t, metrics, func() {
			cancel()
			if err := tx.Commit().Error; err == nil {
				t.Fatal("commit succeeded after its caller went away")
			}
		})
		if want := map[string]float64{"operation=commit,outcome=canceled": 1}; !maps.Equal(got, want) {
			t.Fatalf("recorded %v, want %v", got, want)
		}
	}
}

// Both watches of a statement run: the stall dumps' and the metrics'.
func TestOperationMetricsBesideStallDumps(t *testing.T) {
	metrics := metrictest.Install(t)
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"), StallDumpDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	got := recorded(t, metrics, func() {
		if err := db.Write.Exec("CREATE TABLE t (id INTEGER)").Error; err != nil {
			t.Fatal(err)
		}
	})
	if series := slices.Collect(maps.Keys(got)); len(series) != 1 || got["operation=raw,outcome=ok"] != 1 {
		t.Fatalf("recorded %v, want one raw statement", got)
	}
}
