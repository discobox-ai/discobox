package store

import (
	"context"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
)

// Transaction runs fn in one write transaction. Just before it commits, the
// outermost transaction writes the reconcile marks fn made, and then records
// the sandbox events of what fn changed (sandboxEventBatch). One begun inside
// it is a savepoint, and its marks and changes are written with the
// outermost's.
//
// The transaction's row locks are held to the store's one order (lockorder,
// REVIEW.md "Lock Order"). One taken out of it fails a test and is logged by a
// running server. fn is never run again: callers change what they captured.
func (s *Store) Transaction(ctx context.Context, fn func(txStore *Store, txDB *gorm.DB) error) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Transaction(func(tx *gorm.DB) error {
		txStore := s.withTx(tx, tx)
		if s.sandboxEvents != nil {
			txStore.sandboxEvents, txStore.locks = s.sandboxEvents, s.locks
			locks, events := s.locks.Savepoint(), s.sandboxEvents.clone()
			if err := fn(txStore, tx); err != nil {
				s.locks.Rollback(locks)
				*s.sandboxEvents = events
				return err
			}
			return nil
		}
		txStore.locks = lockorder.Begin(tx)
		defer txStore.locks.End()
		txStore.sandboxEvents = &sandboxEventBatch{}
		if err := fn(txStore, tx); err != nil {
			return err
		}
		if err := txStore.locks.Flush(tx); err != nil {
			return err
		}
		if err := txStore.recordSandboxEvents(tx); err != nil {
			return err
		}
		return txStore.locks.Err()
	})
}
