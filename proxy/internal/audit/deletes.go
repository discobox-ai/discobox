package audit

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"
)

// deleteBatchPause is how long a delete of many rows (a purge, a retention
// sweep) leaves the database's write lock free between its batches. Another
// proxy of the pool, during a handover, waits for that lock in SQLite's busy
// handler, which polls it at intervals of up to 100ms: a delete that took it
// again at once could hold it out for as long as the delete runs (#2314).
const deleteBatchPause = 100 * time.Millisecond

// deleteBatchTarget is how long one batch of a delete should hold the write
// lock. The other proxy of a handover gives up a write after its busy timeout
// (5s), and on the slow storage of #2314 a deleted row cost 69-150ms, so a
// batch of writeBatchMax rows held the lock for 18-38s: batches are sized to
// this, not to a row count alone.
const deleteBatchTarget = time.Second

// deleteBatchFirst is a delete's first batch, before it has timed one: small
// enough to stay near deleteBatchTarget on that storage, and grown from there
// (nextDeleteBatch) where rows are cheap.
const deleteBatchFirst = 8

// deleteBatches deletes the rows of table that where selects, each batch its
// own transaction, which takes the rows' charges off their clients' accounts, pausing deleteBatchPause
// between them, until none is left. The first batch is deleteBatchFirst rows;
// each next one is sized by how long the one before held the lock, timed from
// when its transaction had the lock, so a wait for the other proxy does not
// count (nextDeleteBatch), and is never more than writeBatchMax. So no delete
// holds the write lock for much longer than deleteBatchTarget at a time,
// whatever it removes in all, and the other proxy of a handover writes in
// between. The age sweep, on the sweeper's goroutine, also lets this proxy's
// writer in between; a purge runs on that writer, which writes nothing else
// until the purge is done: its deletes, at what a row costs on that storage
// (69-150ms on #2314's), and its pauses, about 0.4s for each thousand rows
// where batches are full. Events past the queue meanwhile are dropped and
// counted, as under any burst. The pause is not
// skipped outside a handover, since the proxy being replaced does not know of
// one. where must select rows through an index or the primary key: the
// read that picks each batch runs inside the batch's transaction.
//
// It stops when ctx ends, between batches or by interrupting one, and
// reports what the batches before it removed, which stay removed.
func (r *Recorder) deleteBatches(ctx context.Context, table countedTable, where string, args ...any) (int64, error) {
	var total int64
	limit := deleteBatchFirst
	for {
		var deleted int64
		var held time.Duration
		// The write pool begins IMMEDIATE, so the callback runs once the
		// transaction holds the write lock.
		err := r.settle(ctx, func(tx *gorm.DB, s *settlement) error {
			began := time.Now()
			var err error
			deleted, err = s.delete(tx, table, limit, where, args...)
			held = time.Since(began)
			return err
		})
		if err != nil {
			return total, err
		}
		total += deleted
		if deleted < int64(limit) {
			return total, nil
		}
		limit = nextDeleteBatch(limit, held)
		timer := time.NewTimer(deleteBatchPause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return total, ctx.Err()
		case <-timer.C:
		}
	}
}

// delete deletes at most limit of the rows of table that where selects, all of
// them when limit is zero, and takes their charges off their clients' accounts.
func (s *settlement) delete(tx *gorm.DB, table countedTable, limit int, where string, args ...any) (int64, error) {
	name := countedModels[table].name
	var rows []struct {
		ID       int64
		ClientID string
		Admitted bool
		Charge   int64
	}
	query := tx.Table(name).Select("id, client_id, "+table.admittedColumn()+" AS admitted, charge").Where(where, args...)
	if limit > 0 {
		query = query.Limit(limit)
	}
	if err := query.Scan(&rows).Error; err != nil || len(rows) == 0 {
		return 0, err
	}
	var deleted int64
	for batch := range slices.Chunk(rows, writeBatchMax) {
		ids := make([]int64, len(batch))
		for i, row := range batch {
			ids[i] = row.ID
			if s.tables[table].counted(row.ID) {
				s.add(row.ClientID, table.kindOf(row.Admitted), -row.Charge)
			}
		}
		res := tx.Where("id IN ?", ids).Delete(countedModels[table].model)
		if res.Error != nil {
			return deleted, res.Error
		}
		deleted += res.RowsAffected
	}
	return deleted, nil
}

// nextDeleteBatch sizes the batch after one of limit rows that took took: in
// proportion to deleteBatchTarget when it ran over, at least one row, and
// back up toward writeBatchMax, doubling, when it ran well under.
func nextDeleteBatch(limit int, took time.Duration) int {
	switch {
	case took > deleteBatchTarget:
		return max(1, int(int64(limit)*int64(deleteBatchTarget)/int64(took)))
	case took < deleteBatchTarget/2:
		return min(writeBatchMax, limit*2)
	default:
		return limit
	}
}

// createdBefore returns the first row ID of table, in write order, at which
// rows stop having been created before cutoff: every row below it was. It
// searches the primary key, so it reads a few rows however large the table
// is, where a filter on created_at alone, which no index on the HTTP and
// SOCKS tables leads with (HTTP's is by client first), scans all of it,
// holding the write lock when it is a delete's (#2314).
//
// It relies on created_at following the primary key, which one writer keeps:
// a row's created_at is when its event was recorded, at the exchange's end
// (HTTP, SOCKS) or at the lookup's start, before its upstream attempts,
// about 15s at most with a fallback to TCP (DNS), and one writer writes each queue in the order
// recorded. Two writers do not keep it: during a handover the draining proxy
// writes rows stamped as long ago as its queue lags (85 minutes in #2314)
// among the new proxy's current ones. The delete's own filter on created_at
// still keeps every row past the cutoff, wherever the boundary lands; what
// the disorder costs is expired rows kept. A row written that late can sit
// above the boundary until a later pass's cutoff passes the rows around it,
// outliving the window by up to its writer's lag, and its spool file, swept
// by its own modification time, can go before it.
func createdBefore(ctx context.Context, db *gorm.DB, table string, cutoff time.Time) (int64, error) {
	db = db.WithContext(ctx)
	// Read apart: SQLite reads MIN or MAX of the primary key from one end of
	// the table only for a query with that single aggregate, and scans an
	// index for both at once.
	var first, last sql.NullInt64
	if err := db.Table(table).Select("MIN(id)").Scan(&first).Error; err != nil {
		return 0, fmt.Errorf("read %s's first row: %w", table, err)
	}
	if !first.Valid {
		return 0, nil
	}
	if err := db.Table(table).Select("MAX(id)").Scan(&last).Error; err != nil {
		return 0, fmt.Errorf("read %s's last row: %w", table, err)
	}
	// Every row below low was created before cutoff, and the answer is at
	// most high.
	low, high := first.Int64, last.Int64+1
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
