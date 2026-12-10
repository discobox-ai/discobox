package audit

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// deleteBatchPause is how long a delete of many rows (a purge, a retention
// sweep) leaves the database's write lock free between its batches. Another
// proxy of the pool, during a handover, waits for that lock in SQLite's busy
// handler, which polls it at intervals of up to 100ms: a delete that took it
// again at once could hold it out for as long as the delete runs (#2314).
const deleteBatchPause = 100 * time.Millisecond

// deleteBatches deletes the rows of model's table that where selects, at most
// writeBatchMax in each statement, each its own transaction, pausing
// deleteBatchPause between them, until none is left. So no delete holds the
// write lock for longer than one batch takes, whatever it removes in all,
// and the other proxy of a handover writes in between. The age sweep, on the
// sweeper's goroutine, also lets this proxy's writer in between; a purge runs
// on that writer, which writes nothing else until the purge is done, its
// pauses included: about 0.4s for each thousand rows, during which events past
// the queue are dropped and counted, as under any burst. The pause is not
// skipped outside a handover, since the proxy being replaced does not know of
// one. where must select rows through an index or the primary key: the
// subquery that picks each batch runs inside the batch's transaction.
//
// It stops when ctx ends, between batches or by interrupting one, and
// reports what the batches before it removed, which stay removed.
func deleteBatches(ctx context.Context, db *gorm.DB, model any, where string, args ...any) (int64, error) {
	db = db.WithContext(ctx)
	var total int64
	for {
		batch := db.Model(model).Select("id").Where(where, args...).Limit(writeBatchMax)
		res := db.Where("id IN (?)", batch).Delete(model)
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
		if res.RowsAffected < writeBatchMax {
			return total, nil
		}
		timer := time.NewTimer(deleteBatchPause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return total, ctx.Err()
		case <-timer.C:
		}
	}
}

// createdBefore returns the first row ID of table, in write order, at which
// rows stop having been created before cutoff: every row below it was. It
// searches the primary key, so it reads a few rows however large the table
// is, where a filter on created_at, which has no index on the HTTP and SOCKS
// tables, scans all of it, holding the write lock when it is a delete's
// (#2314).
//
// It relies on created_at following the primary key. A row's created_at is
// when its event was queued (HTTP, SOCKS) or written (DNS), not when its
// exchange began, and one writer writes each queue in order. Two writers
// (a handover's) interleave rows queued up to a busy timeout apart, so the
// boundary can be a few seconds off: the delete's own filter on created_at
// keeps a row past the cutoff below it, and a row before the cutoff above it
// goes with the next pass.
func createdBefore(ctx context.Context, db *gorm.DB, table string, cutoff time.Time) (int64, error) {
	db = db.WithContext(ctx)
	var bounds struct{ Low, High sql.NullInt64 }
	if err := db.Table(table).Select("MIN(id) AS low, MAX(id) AS high").Scan(&bounds).Error; err != nil {
		return 0, fmt.Errorf("read %s's row range: %w", table, err)
	}
	if !bounds.Low.Valid {
		return 0, nil
	}
	// Every row below low was created before cutoff, and the answer is at
	// most high.
	low, high := bounds.Low.Int64, bounds.High.Int64+1
	for low < high {
		mid := low + (high-low)/2
		var row struct {
			ID      int64
			Expired bool
		}
		res := db.Table(table).
			Select("id, created_at < ? AS expired", cutoff).
			Where("id >= ?", mid).Order("id").Limit(1).Scan(&row)
		if res.Error != nil {
			return 0, fmt.Errorf("search %s for rows created before %s: %w", table, cutoff, res.Error)
		}
		switch {
		case res.RowsAffected == 0:
			// Deleted since the range was read (a purge).
			high = mid
		case row.Expired:
			low = row.ID + 1
		default:
			// No row lies between mid and this one.
			high = mid
		}
	}
	return low, nil
}
