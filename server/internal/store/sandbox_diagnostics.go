package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// sandboxDiagnosticsKept is how many of a sandbox's newest diagnostic
// snapshots are kept, beside the newest that began a run of failures
// (ADR 26-12-12-243 §2).
const sandboxDiagnosticsKept = 5

// ErrDiagnosticTaken is a diagnostic snapshot whose ID names another
// sandbox's.
var ErrDiagnosticTaken = errors.New("the diagnostic snapshot's ID is another sandbox's")

// RecordSandboxDiagnostic records a diagnostic snapshot of a sandbox the
// snapshot's pool hosts, points the sandbox at it when it is the latest, and
// prunes the ones past retention (ADR 26-12-12-243 §2). It reports whether
// the snapshot was new: recording one already held changes nothing.
//
// It answers ErrNotFound for a sandbox the pool does not host. The sandbox's
// row is locked before anything else is written. The insert's foreign key
// takes only a key share on it, which an UpdateSandbox in flight does not wait
// for: the reference's update would then wait for that UpdateSandbox while its
// event record waited for the key share.
//
// The project's row and the pool's are share-locked before the sandbox's. The
// event record updates a sandbox row this transaction already wrote, and
// PostgreSQL checks such a row's foreign keys again: without the earlier locks
// that check would wait for a DeleteSandbox, which holds the project and waits
// for the sandbox.
func (s *Store) RecordSandboxDiagnostic(ctx context.Context, diagnostic *model.SandboxDiagnostic) (bool, error) {
	row := *diagnostic
	// The database keeps microseconds, and the latest is decided by comparing
	// what it kept with what is written.
	row.At = row.At.UTC().Truncate(time.Microsecond)
	row.ReceivedAt = row.ReceivedAt.UTC().Truncate(time.Microsecond)
	if row.At.After(row.ReceivedAt) {
		row.At = row.ReceivedAt
	}
	sealed, err := s.keyring.Seal(s.keyContext(ctx), encryption.SandboxDiagnostic(row.ProjectID, row.ID), row.Document)
	if err != nil {
		return false, fmt.Errorf("encrypt sandbox diagnostic: %w", err)
	}
	row.Document = sealed
	recorded := false
	err = s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		recorded = false
		if tx.Name() == "postgres" {
			if err := lockSandboxReference(tx, &model.Project{}, row.ProjectID, "KEY SHARE", ""); err != nil {
				return err
			}
			if err := lockSandboxReference(tx, &model.Pool{}, row.PoolID, "KEY SHARE", ""); err != nil {
				return err
			}
		}
		var box model.Sandbox
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", sandboxLastDiagnosticColumn).
			Where("project_id = ? AND id = ? AND pool_id = ?", row.ProjectID, row.SandboxID, row.PoolID).
			Take(&box).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		inserted := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoNothing: true}).
			Omit(clause.Associations).Create(&row)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 {
			var mine int64
			if err := tx.Model(&model.SandboxDiagnostic{}).
				Where("id = ? AND project_id = ? AND sandbox_id = ?", row.ID, row.ProjectID, row.SandboxID).
				Count(&mine).Error; err != nil {
				return err
			}
			if mine == 0 {
				return ErrDiagnosticTaken
			}
			return nil
		}
		recorded = true
		if reference := row.Reference(); box.LastDiagnostic == nil || box.LastDiagnostic.Before(reference) {
			if err := tx.Model(&model.Sandbox{}).Where("id = ?", row.SandboxID).
				Select(sandboxLastDiagnosticColumn).
				UpdateColumns(&model.Sandbox{LastDiagnostic: &reference}).Error; err != nil {
				return err
			}
			txStore.sandboxChanged(row.SandboxID)
		}
		return pruneSandboxDiagnostics(tx, row.SandboxID)
	})
	if err != nil {
		return false, err
	}
	return recorded, nil
}

// pruneSandboxDiagnostics drops a sandbox's snapshots past the newest
// sandboxDiagnosticsKept and the newest marked first, so a run of failures
// cannot push out the snapshot of what began it.
func pruneSandboxDiagnostics(tx *gorm.DB, sandboxID string) error {
	var held []model.SandboxDiagnostic
	if err := tx.Select("id", "first").Where("sandbox_id = ?", sandboxID).
		Order("at DESC, id DESC").Find(&held).Error; err != nil {
		return err
	}
	var drop []string
	first := false
	for i, diagnostic := range held {
		if i >= sandboxDiagnosticsKept && (first || !diagnostic.First) {
			drop = append(drop, diagnostic.ID)
		}
		first = first || diagnostic.First
	}
	if len(drop) == 0 {
		return nil
	}
	return tx.Where("id IN ?", drop).Delete(&model.SandboxDiagnostic{}).Error
}

// ListSandboxDiagnostics returns a sandbox's diagnostic snapshots, newest
// first, without their documents.
func (s *Store) ListSandboxDiagnostics(ctx context.Context, projectID, sandboxID string) ([]model.SandboxDiagnostic, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var diagnostics []model.SandboxDiagnostic
	if err := read.WithContext(ctx).Omit("document").
		Where("project_id = ? AND sandbox_id = ?", projectID, sandboxID).
		Order("at DESC, id DESC").Find(&diagnostics).Error; err != nil {
		return nil, err
	}
	return diagnostics, nil
}

// GetSandboxDiagnostic returns one of a sandbox's diagnostic snapshots with
// its document opened, or ErrNotFound when the sandbox has none by that ID.
func (s *Store) GetSandboxDiagnostic(ctx context.Context, projectID, sandboxID, id string) (*model.SandboxDiagnostic, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var row model.SandboxDiagnostic
	if err := read.WithContext(ctx).Where("project_id = ? AND sandbox_id = ? AND id = ?", projectID, sandboxID, id).
		Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	document, err := s.keyring.Open(s.keyContext(ctx), encryption.SandboxDiagnostic(projectID, id), row.Document)
	if err != nil {
		return nil, fmt.Errorf("decrypt sandbox diagnostic: %w", err)
	}
	row.Document = document
	return &row, nil
}
