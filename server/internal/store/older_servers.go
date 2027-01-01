package store

import (
	"context"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// SetOlderServers says whether a server from before model.ServerLevelLockOrder
// shares the database. Such a server finds a sandbox's latest event in
// sandboxes.event_seq alone, and its creates wait for a parent only through
// their foreign key checks. So while one is live, every event's number is
// written to the column as well, and a transaction that must keep new rows out
// of a project, a pool or a harness config locks it against those checks (ADR
// 27-01-01-848 §6).
//
// It is called every time the servers sharing the database are looked at, and
// brings the column up to date each time an older one is among them: one may
// have come back after the column was no longer written, and another server
// may not have seen it yet.
func (s *Store) SetOlderServers(ctx context.Context, live bool) error {
	s.older.Store(live)
	if !live {
		return nil
	}
	after := ""
	for {
		var behind []string
		err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
			if err := behindLatestEvent(tx).Where("sandboxes.id > ?", after).
				Order("sandboxes.id ASC").Limit(attentionPage).Pluck("sandboxes.id", &behind).Error; err != nil || len(behind) == 0 {
				return err
			}
			if err := lockIDs(tx, &model.Sandbox{}, lockorder.NoKeyUpdate, behind...); err != nil {
				return err
			}
			// The older server may have recorded a newer event before the lock.
			// Only the column names that event, so the column never goes down.
			latest := tx.Model(&model.SandboxLatestEvent{}).Select("seq").Where("sandbox_latest_events.sandbox_id = sandboxes.id")
			return tx.Model(&model.Sandbox{}).Where("id IN ? AND event_seq < (?)", behind, latest).
				UpdateColumn("event_seq", gorm.Expr("(?)", latest)).Error
		})
		if err != nil || len(behind) == 0 {
			return err
		}
		after = behind[len(behind)-1]
	}
}

// behindLatestEvent is the sandboxes whose event_seq column names an older
// event than sandbox_latest_events does.
func behindLatestEvent(db *gorm.DB) *gorm.DB {
	return db.Model(&model.Sandbox{}).
		Joins("JOIN sandbox_latest_events latest ON latest.sandbox_id = sandboxes.id AND latest.seq > sandboxes.event_seq")
}
