package store

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// The row locks a transaction takes, in the store's one order (REVIEW.md,
// "Lock Order"). SQLite has one writer and ignores the locking clauses, but
// lockorder checks their order there too.

// lockProject locks a project's row, which puts the transactions that change
// what belongs to the project one after the other. A foreign key check does
// not wait for it, so what must not appear meanwhile takes this lock too.
func lockProject(tx *gorm.DB, projectID string) error {
	var project model.Project
	return tx.Clauses(locking(lockorder.NoKeyUpdate)).First(&project, "id = ?", projectID).Error
}

// holdProject keeps a project from being deleted, as the foreign key check of
// a row inserted into it would. A transaction that locks any other row and
// then inserts one of the project's, or writes one twice, calls it first. It
// does nothing when the transaction already holds the project.
func holdProject(tx *gorm.DB, projectID string) error {
	if held(tx, "projects", projectID, lockorder.KeyShare) {
		return nil
	}
	return lockIDs(tx, &model.Project{}, lockorder.KeyShare, projectID)
}

// lockSandboxes locks sandboxes of one project in ID order. A transaction
// calls it once, before it writes any of them, with every sandbox it will
// write or note for an event.
func lockSandboxes(tx *gorm.DB, projectID string, strength lockorder.Strength, sandboxIDs ...string) error {
	if err := holdProject(tx, projectID); err != nil {
		return err
	}
	return lockIDs(tx, &model.Sandbox{}, strength, sandboxIDs...)
}

// LockSandbox locks a sandbox in the caller's transaction, which writes it,
// after the harness configs that it names or is about to (joining), for share.
// A transaction that may unarchive the sandbox, or give it another harness
// config, calls it before any other lock: a refusal of one of the configs'
// secrets shows on the sandbox then, and recording or clearing one locks the
// config (ADR 27-01-01-848 §3). RestartingTransaction opens the transaction.
// sandboxID may be a unique prefix of the ID, as for GetSandbox. A sandbox that
// does not exist is no error here, and its next read says so.
func (s *Store) LockSandbox(ctx context.Context, projectID, sandboxID string, joining ...string) error {
	tx, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	if sandboxID, err = fullSandboxID(tx, projectID, sandboxID); err != nil {
		return err
	}
	named := func() ([]string, error) {
		var rows []model.Sandbox
		if err := tx.Select("harness_config_id", "pending_harness_config_id").
			Where("id = ? AND project_id = ?", sandboxID, projectID).Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
			return nil, err
		}
		return sandboxHarnessConfigIDs(&rows[0]), nil
	}
	configs, err := named()
	if err != nil {
		return err
	}
	if err := holdProject(tx, projectID); err != nil {
		return err
	}
	if err := lockIDs(tx, &model.HarnessConfig{}, lockorder.Share, append(configs, joining...)...); err != nil {
		return err
	}
	if err := lockIDs(tx, &model.Sandbox{}, lockorder.NoKeyUpdate, sandboxID); err != nil {
		return err
	}
	if configs, err = named(); err != nil {
		return err
	}
	for _, id := range configs {
		if !settled(tx, "harness_configs", id, lockorder.Share) {
			return errLocksMoved
		}
	}
	return nil
}

// fullSandboxID is the ID of the sandbox that sandboxID names, which may be a
// unique prefix of it. A lock is taken by the full ID. An ID never changes, so
// it is read before the locks. What names no sandbox is answered as it came.
func fullSandboxID(tx *gorm.DB, projectID, sandboxID string) (string, error) {
	sandbox, err := firstByID[model.Sandbox](tx.Select("id").Where("project_id = ?", projectID), "id", sandboxID)
	if errors.Is(err, ErrNotFound) {
		return sandboxID, nil
	}
	if err != nil {
		return "", err
	}
	return sandbox.ID, nil
}

// lockIDs locks rows by ID, in ID order. Empty IDs, rows that do not exist and
// rows the transaction already holds are skipped.
func lockIDs(tx *gorm.DB, table any, strength lockorder.Strength, ids ...string) error {
	ids = sortedIDs(ids)
	if name, err := tableName(tx, table); err != nil {
		return err
	} else if !slices.ContainsFunc(ids, func(id string) bool { return !held(tx, name, id, strength) }) {
		return nil
	}
	for page := range slices.Chunk(ids, attentionPage) {
		var found []string
		if err := tx.Model(table).Clauses(locking(strength)).Where("id IN ?", page).
			Order("id ASC").Pluck("id", &found).Error; err != nil {
			return err
		}
	}
	return nil
}

// lockMatching locks the rows of a table that match a condition, in the order
// of their primary key. An UPDATE or a DELETE of several rows locks them in no
// order of its own, so one that may match several follows this.
func lockMatching(tx *gorm.DB, table any, strength lockorder.Strength, condition string, args ...any) error {
	stmt := &gorm.Statement{DB: tx}
	if err := stmt.Parse(table); err != nil {
		return err
	}
	keys := stmt.Schema.PrimaryFieldDBNames
	query := tx.Model(table).Select(keys).Clauses(locking(strength)).Where(condition, args...)
	for _, key := range keys {
		query = query.Order(clause.OrderByColumn{Column: clause.Column{Name: key}})
	}
	return query.Find(reflect.New(reflect.SliceOf(stmt.Schema.ModelType)).Interface()).Error
}

// deleteMatching deletes the rows of a table that match a condition, locking
// them in ID order first.
func deleteMatching(tx *gorm.DB, table any, condition string, args ...any) error {
	if err := lockMatching(tx, table, lockorder.Update, condition, args...); err != nil {
		return err
	}
	return tx.Where(condition, args...).Delete(table).Error
}

func tableName(tx *gorm.DB, table any) (string, error) {
	stmt := &gorm.Statement{DB: tx}
	err := stmt.Parse(table)
	return stmt.Table, err
}

// sortedIDs is the IDs given, in order, each once and none empty.
func sortedIDs(ids []string) []string {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return slices.DeleteFunc(slices.Compact(ids), func(id string) bool { return id == "" })
}

func locking(strength lockorder.Strength) clause.Locking {
	return clause.Locking{Strength: strength.SQL()}
}

// held reports whether tx holds a row at strength or stronger, or made it.
func held(tx *gorm.DB, table, id string, strength lockorder.Strength) bool {
	locks := lockorder.Of(tx)
	return locks != nil && locks.Holds(table, id, strength)
}

// settled reports whether tx holds a row, or looked for it and found none.
// Either way no other transaction can change what tx knows of it.
func settled(tx *gorm.DB, table, id string, strength lockorder.Strength) bool {
	return held(tx, table, id, strength) || lockorder.Of(tx) != nil && lockorder.Of(tx).Absent(table, id)
}

// parentStrength is how a project, a pool or a harness config is locked by a
// transaction that changes it or what belongs to it. A foreign key check does
// not wait for it, and a writer that adds a child takes a lock that does. An
// older server's create has only the foreign key check, so while one is live
// the lock is the one that makes that wait (ADR 27-01-01-848 §6).
func (s *Store) parentStrength() lockorder.Strength {
	if s.older.Load() {
		return lockorder.Update
	}
	return lockorder.NoKeyUpdate
}

// lockAttempts is how often an operation reads which rows it affects, locks
// them, and finds that they are others by then, before it gives up.
const lockAttempts = 5

// errLocksMoved says that the rows a transaction locked are no longer the ones
// it affects. The operation that opened the transaction starts it again.
var errLocksMoved = apperrors.NewStatusError(http.StatusServiceUnavailable, "what this change affects kept changing while it was being saved; nothing was changed, try again")

// RestartingTransaction is Transaction for an operation that learns which
// sandboxes and harness configs it affects from rows that come after them in
// the lock order. Such an operation reads those rows without a lock, locks
// what they name from the top of the order, and reads them again. When the
// second read names a row it has not locked, it returns LocksMoved and is
// started again from the beginning. After a few attempts the caller gets a
// 503, and nothing has been written.
//
// fn runs more than once, so it must set what it captures from scratch each
// time. Inside another transaction it runs once: only the operation that
// opened the transaction can start it again.
func (s *Store) RestartingTransaction(ctx context.Context, fn func(txStore *Store, tx *gorm.DB) error) error {
	if s.sandboxEvents != nil {
		return s.Transaction(ctx, fn)
	}
	var err error
	for range lockAttempts {
		err = s.Transaction(ctx, fn)
		if !LocksMoved(err) {
			return err
		}
	}
	return err
}

// LocksMoved reports whether a transaction failed because what it affects
// moved while it took its locks (RestartingTransaction).
func LocksMoved(err error) bool { return errors.Is(err, errLocksMoved) }
