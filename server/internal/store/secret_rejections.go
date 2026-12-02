package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// Recorded rejections: credentials an upstream refused that nothing on this
// side can renew (ADR 0132 §4).
//
// Every write here is keyed by the same pair the table is keyed by — project,
// secret, host — because that pair *is* the fact. A credential refused at one
// host says nothing about another, and the same credential refused twice at the
// same host is one thing that keeps happening rather than two things.

// RecordSecretRejection stores a rejection, or updates the one already
// standing for that secret and host.
//
// The first sighting is kept as well as the last: how long a credential has
// been dead is what tells an hour of confusion from a minute of it, and only
// the first report knows when it started.
//
// A new refusal notes the sandboxes it shows on, as does one that moves to
// another sandbox; a refusal seen again where it was notes nothing (ADR
// 26-12-02-358 §2).
func (s *Store) RecordSecretRejection(ctx context.Context, rejection *model.SecretRejection) error {
	now := time.Now().UTC()
	if rejection.FirstSeenAt.IsZero() {
		rejection.FirstSeenAt = now
	}
	rejection.LastSeenAt = now
	if rejection.Count <= 0 {
		rejection.Count = 1
	}
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		var standing []model.SecretRejection
		if err := tx.Where("project_id = ? AND secret_id = ? AND host = ?", rejection.ProjectID, rejection.SecretID, rejection.Host).
			Limit(1).Find(&standing).Error; err != nil {
			return err
		}
		if err := upsertSecretRejection(tx, rejection); err != nil {
			return err
		}
		if len(standing) == 1 && standing[0].SandboxID == rejection.SandboxID {
			return nil
		}
		return txStore.noteRejectionsTx(tx, append(standing, *rejection))
	})
}

func upsertSecretRejection(tx *gorm.DB, rejection *model.SecretRejection) error {
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "project_id"}, {Name: "secret_id"}, {Name: "host"}},
		DoUpdates: clause.Assignments(map[string]any{
			// first_seen_at is deliberately absent: it belongs to the standing
			// row, and an update that carried it would keep resetting the
			// answer to "how long has this been broken".
			"reason":       rejection.Reason,
			"sandbox_id":   rejection.SandboxID,
			"last_seen_at": rejection.LastSeenAt,
			"count":        gorm.Expr("secret_rejections.count + 1"),
		}),
	}).Create(rejection).Error
}

// GetSecretRejection returns the rejection standing for one secret and host, or
// nil when the credential is not known to be refused there.
func (s *Store) GetSecretRejection(ctx context.Context, projectID, secretID, host string) (*model.SecretRejection, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out model.SecretRejection
	err = read.Where("project_id = ? AND secret_id = ? AND host = ?", projectID, secretID, host).Take(&out).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// ListSecretRejections returns a project's standing rejections, worst first:
// the one that has been failing longest is the one somebody has been living
// with.
func (s *Store) ListSecretRejections(ctx context.Context, projectID string) ([]model.SecretRejection, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var out []model.SecretRejection
	err = read.Where("project_id = ?", projectID).Order("first_seen_at ASC").Find(&out).Error
	return out, err
}

// ClearSecretRejection drops the rejection standing for one secret and host.
func (s *Store) ClearSecretRejection(ctx context.Context, projectID, secretID, host string) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		return txStore.deleteSecretRejectionsTx(tx, tx.Where("project_id = ? AND secret_id = ? AND host = ?", projectID, secretID, host))
	})
}

// ClearSecretRejections drops every rejection standing against a secret,
// whatever host it was refused at.
//
// It is what a replaced credential calls: the value that was refused is gone,
// so nothing recorded about it is still true. A credential that is still wrong
// is refused again within the minute, and says so again.
func (s *Store) ClearSecretRejections(ctx context.Context, projectID, secretID string) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		return txStore.clearSecretRejections(tx, projectID, secretID)
	})
}

func (s *Store) clearSecretRejections(tx *gorm.DB, projectID, secretID string) error {
	return s.deleteSecretRejectionsTx(tx, tx.Where("project_id = ? AND secret_id = ?", projectID, secretID))
}

// deleteSecretRejectionsTx deletes the refusals matched, noting the sandboxes
// they were shown on.
func (s *Store) deleteSecretRejectionsTx(tx *gorm.DB, matched *gorm.DB) error {
	var gone []model.SecretRejection
	if err := matched.Session(&gorm.Session{}).Find(&gone).Error; err != nil {
		return err
	}
	if len(gone) == 0 {
		return nil
	}
	if err := matched.Delete(&model.SecretRejection{}).Error; err != nil {
		return err
	}
	return s.noteRejectionsTx(tx, gone)
}

// ClearSecretRejectionsSeenBefore drops every refusal last seen before
// before, noting the sandboxes each was shown on. It is the refusals'
// expiry: guarded on the sighting in the delete itself, so one seen again
// since a caller read it stays.
func (s *Store) ClearSecretRejectionsSeenBefore(ctx context.Context, before time.Time) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		return txStore.deleteSecretRejectionsTx(tx, tx.Where("last_seen_at < ?", before.UTC()))
	})
}

// OldestSecretRejectionSighting is the earliest last sighting of any standing
// refusal, or nil when none stands: when the next one ages out is that plus
// the refusals' lifetime.
func (s *Store) OldestSecretRejectionSighting(ctx context.Context) (*time.Time, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rejections []model.SecretRejection
	if err := read.Select("last_seen_at").Order("last_seen_at ASC").Limit(1).Find(&rejections).Error; err != nil || len(rejections) == 0 {
		return nil, err
	}
	return &rejections[0].LastSeenAt, nil
}
