package database

import (
	"context"
	"log"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// walCheckpointInterval is how often a running server checkpoints its SQLite
// database's write-ahead log. A checkpoint with nothing new to copy costs
// next to nothing, so it is short: each one copies only what the last few
// seconds wrote.
const walCheckpointInterval = 10 * time.Second

// walCheckpoints checkpoints a SQLite database's WAL on a timer. SQLite's own
// checkpoint runs inside whichever commit takes the WAL past 1000 pages, on
// the one write connection, and nothing records it: a request that happened
// to commit then pays for it, every writer queues behind it, and the log
// shows only statements that were slow together (#2640). A timed checkpoint
// copies what the last interval wrote before the WAL reaches that threshold,
// so under ordinary load it does the copying, as a statement of its own that
// is logged with what it copied when it is slow.
//
// SQLite's automatic checkpoint stays on: it bounds the WAL in a burst that
// writes more than 1000 pages within one interval. Turned off, a burst grew
// the WAL file to 75 MB where the automatic checkpoint kept it under 5 MB,
// and the file keeps its largest size. A commit that runs a slow automatic
// checkpoint is logged as a slow commit (writeTx, slowCommit).
//
// It runs on the write connection, the only one that may write the database
// file (the read pool is read-only). Writers wait for it, as they do for the
// automatic one, but on the timer, not in a request's commit.
type walCheckpoints struct {
	write *gorm.DB
	slow  time.Duration
	logf  func(format string, args ...any)
}

// newWALCheckpoints returns the checkpointer for pools, or nil where there is
// no WAL to checkpoint: Postgres, an in-memory SQLite database (its read pool
// is its write pool), and Turso, whose engine keeps its own log.
func newWALCheckpoints(pools *gormdb.Pools) *walCheckpoints {
	if pools.Driver != gormdb.DriverSQLite || pools.Read == pools.Write {
		return nil
	}
	return &walCheckpoints{write: pools.Write, slow: slowSQL, logf: log.Printf}
}

// keep checkpoints every interval until ctx ends.
func (c *walCheckpoints) keep(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.checkpoint(ctx); err != nil && ctx.Err() == nil {
				c.logf("database: checkpoint the WAL: %v", err)
			}
		}
	}
}

// checkpoint runs a PASSIVE checkpoint on the write connection, which copies
// what it can without waiting for readers.
// It logs one that took slow or longer, with the frames it copied and how
// long it waited for the write connection.
func (c *walCheckpoints) checkpoint(ctx context.Context) error {
	asked := time.Now()
	var waited, took time.Duration
	var busy, frames, copied int
	err := c.write.WithContext(ctx).Connection(func(conn *gorm.DB) error {
		waited = time.Since(asked)
		began := time.Now()
		err := conn.Raw("PRAGMA wal_checkpoint(PASSIVE)").Row().Scan(&busy, &frames, &copied)
		took = time.Since(began)
		return err
	})
	if err != nil {
		return err
	}
	if took >= c.slow {
		c.logf("database: WAL checkpoint took %s, copied %d of %d frames (waited %s for the write connection)",
			took.Round(time.Millisecond), copied, frames, waited.Round(time.Millisecond))
	}
	return nil
}
