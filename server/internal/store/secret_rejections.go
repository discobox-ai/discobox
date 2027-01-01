package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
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
	return s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		here := tx.Model(&model.SecretRejection{}).
			Where("project_id = ? AND secret_id = ? AND host = ?", rejection.ProjectID, rejection.SecretID, rejection.Host)
		var standing []model.SecretRejection
		if err := here.Session(&gorm.Session{}).Limit(1).Find(&standing).Error; err != nil {
			return err
		}
		if len(standing) == 1 && standing[0].SandboxID == rejection.SandboxID {
			// Seen again where it was: only its count moves, and what shows it
			// stays, so nothing but its own row is locked.
			again := here.Session(&gorm.Session{}).Where("sandbox_id = ?", rejection.SandboxID).Updates(rejectionSeenAgain(rejection))
			if again.Error != nil || again.RowsAffected > 0 {
				return again.Error
			}
			// It moved or was cleared since the read. The UPDATE may have
			// locked it all the same, and the locks below come before it.
			return errLocksMoved
		}
		if err := lockSecrets(tx, rejection.ProjectID, secretScope{
			SecretLocks: SecretLocks{SecretIDs: []string{rejection.SecretID}},
			strength:    lockorder.Share, refusals: true, adding: rejection,
		}); err != nil {
			return err
		}
		added := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(rejection)
		if added.Error != nil {
			return added.Error
		}
		if added.RowsAffected > 0 {
			return txStore.noteRejectionsTx(tx, []model.SecretRejection{*rejection})
		}
		// One stands already. Another sandbox may have recorded it since the
		// locks were taken, because both hold the secret for share. It is read
		// once its row is locked, and the sandbox that it moves from must be
		// one of those locked above.
		standing = nil
		if err := here.Session(&gorm.Session{}).Clauses(locking(lockorder.NoKeyUpdate)).Limit(1).Find(&standing).Error; err != nil {
			return err
		}
		if len(standing) == 0 {
			return errLocksMoved
		}
		_, shown, err := rejectionsShownOn(tx, standing)
		if err != nil {
			return err
		}
		for _, id := range shown {
			if !settled(tx, "sandboxes", id, lockorder.NoKeyUpdate) {
				return errLocksMoved
			}
		}
		if err := here.Session(&gorm.Session{}).Updates(rejectionSeenAgain(rejection)).Error; err != nil {
			return err
		}
		if standing[0].SandboxID == rejection.SandboxID {
			return nil
		}
		return txStore.noteRejectionsTx(tx, append(standing, *rejection))
	})
}

// rejectionSeenAgain is what a refusal that already stands takes from one seen
// now. first_seen_at is deliberately absent: it belongs to the standing row,
// and an update that carried it would keep resetting the answer to "how long
// has this been broken".
func rejectionSeenAgain(rejection *model.SecretRejection) map[string]any {
	return map[string]any{
		"reason":       rejection.Reason,
		"sandbox_id":   rejection.SandboxID,
		"last_seen_at": rejection.LastSeenAt,
		"count":        gorm.Expr("secret_rejections.count + 1"),
	}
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
	return s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		return txStore.deleteSecretRejectionsTx(tx, projectID, secretID, tx.Where("host = ?", host))
	})
}

// ClearSecretRejections drops every rejection standing against a secret,
// whatever host it was refused at.
//
// It is what a replaced credential calls: the value that was refused is gone,
// so nothing recorded about it is still true. A credential that is still wrong
// is refused again within the minute, and says so again.
func (s *Store) ClearSecretRejections(ctx context.Context, projectID, secretID string) error {
	return s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		return txStore.clearSecretRejections(tx, projectID, secretID)
	})
}

func (s *Store) clearSecretRejections(tx *gorm.DB, projectID, secretID string) error {
	return s.deleteSecretRejectionsTx(tx, projectID, secretID, nil)
}

// deleteSecretRejectionsTx deletes the refusals of a secret that matching
// selects, noting the sandboxes they were shown on.
func (s *Store) deleteSecretRejectionsTx(tx *gorm.DB, projectID, secretID string, matching *gorm.DB) error {
	matched := tx.Where("project_id = ? AND secret_id = ?", projectID, secretID)
	if matching != nil {
		matched = matched.Where(matching)
	}
	var gone []model.SecretRejection
	if err := matched.Session(&gorm.Session{}).Find(&gone).Error; err != nil || len(gone) == 0 {
		return err
	}
	if err := lockSecrets(tx, projectID, secretScope{
		SecretLocks: SecretLocks{SecretIDs: []string{secretID}},
		strength:    lockorder.NoKeyUpdate, refusals: true,
	}); err != nil {
		return err
	}
	// Every writer that locks more than one refusal of a secret holds the
	// secret, and so do the two that add one.
	lockorder.Of(tx).AnyOrder("secret_rejections")
	gone = nil
	if err := matched.Session(&gorm.Session{}).Find(&gone).Error; err != nil || len(gone) == 0 {
		return err
	}
	if err := matched.Session(&gorm.Session{}).Delete(&model.SecretRejection{}).Error; err != nil {
		return err
	}
	return s.noteRejectionsTx(tx, gone)
}

// ClearSecretRejectionsSeenBefore drops every refusal last seen before
// before, noting the sandboxes each was shown on. It is the refusals'
// expiry: guarded on the sighting in the delete itself, so one seen again
// since a caller read it stays. Each secret has a transaction of its own, so
// that the sweep never holds the harness configs of many projects at once.
func (s *Store) ClearSecretRejectionsSeenBefore(ctx context.Context, before time.Time) error {
	read, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	var stale []model.SecretRejection
	if err := read.Model(&model.SecretRejection{}).Distinct("project_id", "secret_id").
		Where("last_seen_at < ?", before.UTC()).Order("project_id, secret_id").Find(&stale).Error; err != nil {
		return err
	}
	for _, secret := range stale {
		if err := s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
			return txStore.deleteSecretRejectionsTx(tx, secret.ProjectID, secret.SecretID, tx.Where("last_seen_at < ?", before.UTC()))
		}); err != nil {
			return err
		}
	}
	return nil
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
