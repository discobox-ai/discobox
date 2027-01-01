package lockorder_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// newDB holds two projects, each with a pool and two sandboxes.
func newDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1", "2"} {
		for _, row := range []any{
			&model.Project{ID: "project-" + n, OwnerUserID: "user-1", Name: n},
			&model.SandboxProviderInstance{ID: "provider-" + n, ProjectID: "project-" + n, Name: "provider", Type: "docker"},
			&model.Pool{ID: "pool-" + n, ProjectID: "project-" + n, PoolManifest: model.PoolManifest{ProviderInstanceID: "provider-" + n, Name: "pool"}},
			&model.Sandbox{ID: "box-" + n + "a", ProjectID: "project-" + n, PoolID: "pool-" + n, Name: "a"},
			&model.Sandbox{ID: "box-" + n + "b", ProjectID: "project-" + n, PoolID: "pool-" + n, Name: "b"},
		} {
			if err := db.Write.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	return db.Write
}

func lock(tx *gorm.DB, strength string, row any, ids ...string) error {
	var found []string
	return tx.Model(row).Clauses(clause.Locking{Strength: strength}).Where("id IN ?", ids).Order("id ASC").Pluck("id", &found).Error
}

func rename(tx *gorm.DB, row any, id string) error {
	return tx.Model(row).Where("id = ?", id).Update("name", "renamed-"+id).Error
}

func TestALockOutOfOrderFailsItsTransaction(t *testing.T) {
	db := newDB(t)
	for name, test := range map[string]struct {
		run func(tx *gorm.DB) error
		// want is in the error's text, or is empty for no error.
		want string
	}{
		"down the order": {run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "NO KEY UPDATE", &model.Project{}, "project-1"), lock(tx, "SHARE", &model.Pool{}, "pool-1"),
				lock(tx, "UPDATE", &model.Sandbox{}, "box-1a", "box-1b"), rename(tx, &model.Sandbox{}, "box-1b"), rename(tx, &model.Sandbox{}, "box-1a"))
		}},
		"a row locked again": {run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "UPDATE", &model.Project{}, "project-1"), rename(tx, &model.Pool{}, "pool-1"), lock(tx, "UPDATE", &model.Project{}, "project-1"))
		}},
		"back up the order": {want: "locks pools pool-1 after sandboxes box-1a", run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"), lock(tx, "SHARE", &model.Pool{}, "pool-1"))
		}},
		"an update back up the order": {want: "UPDATE locks pools pool-1 after sandboxes box-1a", run: func(tx *gorm.DB) error {
			return errors.Join(rename(tx, &model.Sandbox{}, "box-1a"), rename(tx, &model.Pool{}, "pool-1"))
		}},
		"rows of a table out of ID order": {want: "lock a table's rows in ID order", run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "UPDATE", &model.Sandbox{}, "box-1b"), lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"))
		}},
		"a share lock and then a write": {want: "take the strongest lock first", run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "SHARE", &model.Pool{}, "pool-1"), rename(tx, &model.Pool{}, "pool-1"))
		}},
		"a key-share lock and then a write": {run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "KEY SHARE", &model.Project{}, "project-1"), rename(tx, &model.Project{}, "project-1"))
		}},
		"one update of two rows": {want: "locks 2 rows of sandboxes in no order", run: func(tx *gorm.DB) error {
			return tx.Model(&model.Sandbox{}).Where("project_id = ?", "project-1").Update("description", "x").Error
		}},
		"one delete of two rows": {want: "locks 2 rows of sandboxes in no order", run: func(tx *gorm.DB) error {
			return tx.Where("project_id = ?", "project-1").Delete(&model.Sandbox{}).Error
		}},
		"one update of two locked rows": {run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "KEY SHARE", &model.Project{}, "project-1"), lock(tx, "UPDATE", &model.Sandbox{}, "box-1a", "box-1b"),
				tx.Model(&model.Sandbox{}).Where("project_id = ?", "project-1").Update("description", "x").Error)
		}},
		"an insert after a lock below its parents": {want: "the foreign key check of an INSERT into pools locks projects project-2 after sandboxes box-1a", run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"),
				tx.Create(&model.Pool{ID: "pool-3", ProjectID: "project-2", PoolManifest: model.PoolManifest{ProviderInstanceID: "provider-2", Name: "new"}}).Error)
		}},
		"a second update with no lock on the project": {want: "a second UPDATE of sandboxes box-1a", run: func(tx *gorm.DB) error {
			return errors.Join(rename(tx, &model.Sandbox{}, "box-1a"), rename(tx, &model.Sandbox{}, "box-1a"))
		}},
		"a write of a row it inserted": {run: func(tx *gorm.DB) error {
			return errors.Join(
				tx.Create(&model.Pool{ID: "pool-0", ProjectID: "project-1", PoolManifest: model.PoolManifest{ProviderInstanceID: "provider-1", Name: "new"}}).Error,
				lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"), rename(tx, &model.Pool{}, "pool-0"))
		}},
		"raw SQL back up the order": {want: "raw SQL locks pools", run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"), tx.Exec("UPDATE pools SET name = 'x' WHERE id = 'pool-1'").Error)
		}},
		"rows no other transaction locks": {run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"), rename(lockorder.Uncontended(tx), &model.Pool{}, "pool-1"))
		}},
		"a write that matches no row": {run: func(tx *gorm.DB) error {
			return errors.Join(lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"), rename(tx, &model.Pool{}, "pool-none"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			rollback := errors.New("roll back")
			err := db.Transaction(func(tx *gorm.DB) error {
				locks := lockorder.Begin(tx)
				defer locks.End()
				err := test.run(tx)
				if (locks.Err() != nil) != (test.want != "") {
					t.Errorf("the transaction's mistake = %v, want one: %t", locks.Err(), test.want != "")
				}
				return errors.Join(err, rollback)
			})
			if test.want == "" {
				if errors.Is(err, lockorder.ErrOrder) || strings.Count(err.Error(), "\n") > 0 {
					t.Fatalf("error = %v, want none", err)
				}
				return
			}
			if !errors.Is(err, lockorder.ErrOrder) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one of the order with %q", err, test.want)
			}
		})
	}
}

// A statement outside a transaction holds its locks for itself alone.
func TestAStatementOfItsOwnIsNotFollowed(t *testing.T) {
	db := newDB(t)
	if err := errors.Join(rename(db, &model.Sandbox{}, "box-1a"), rename(db, &model.Pool{}, "pool-1")); err != nil {
		t.Fatal(err)
	}
}

// A savepoint that rolls back gives up the locks taken since, and what was put
// off since is not written. What is left is written in the order of its keys.
func TestRollbackAndFlush(t *testing.T) {
	db := newDB(t)
	var wrote []string
	put := func(locks *lockorder.Tx, key string) {
		locks.Defer(key, func(*gorm.DB) error {
			wrote = append(wrote, key)
			return nil
		})
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		locks := lockorder.Begin(tx)
		defer locks.End()
		put(locks, "b")
		savepoint := locks.Savepoint()
		put(locks, "c")
		if err := lock(tx, "UPDATE", &model.Sandbox{}, "box-1a"); err != nil {
			return err
		}
		locks.Rollback(savepoint)
		if locks.Holds("sandboxes", "box-1a", lockorder.KeyShare) {
			t.Error("the lock is still held after the rollback")
		}
		put(locks, "a")
		return errors.Join(lock(tx, "UPDATE", &model.Pool{}, "pool-1"), locks.Flush(tx), locks.Err())
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(wrote, []string{"a", "b"}) {
		t.Errorf("wrote %v, want a and then b", wrote)
	}
}
