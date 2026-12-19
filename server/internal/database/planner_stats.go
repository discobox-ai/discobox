package database

import (
	"context"
	"database/sql/driver"
	"log"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// plannerStatsInterval is how often a running server analyzes its SQLite
// database again, so statistics taken while a table was small do not
// outlive its growth.
const plannerStatsInterval = time.Hour

// plannerAnalysisLimit bounds the rows ANALYZE reads per index, so analyzing
// the whole database stays cheap however large a table grows. Its estimates
// are what the planner needs to tell a selective index from one that
// narrows nothing.
const plannerAnalysisLimit = "PRAGMA analysis_limit = 1000"

// plannerStats keeps a SQLite database's planner statistics (sqlite_stat1).
// Without them SQLite treats every equality index as equally selective, and
// picks a project's index, which on a single-project server matches every
// row, over a sandbox's.
//
// It runs a whole, bounded ANALYZE rather than PRAGMA optimize. The bundled
// SQLite (3.41) predates optimize's on-open flag, and its optimize analyzes
// only tables the connection running it has planned queries against: on the
// write connection, that misses every table whose hot queries plan on the
// read pool.
//
// Statistics are written on the write connection, the only one that may
// write. A connection reads them when it loads the schema, and ANALYZE does
// not change the schema, so a read connection open before an analysis keeps
// planning without it: each analysis closes the read pool's idle
// connections, and the next read opens one that loads the new statistics.
type plannerStats struct {
	write *gorm.DB
	// read is nil when the read pool is the write pool (an in-memory
	// database), whose one connection is the database and reads statistics
	// as it writes them.
	read *gorm.DB
}

// newPlannerStats returns the statistics keeper for pools, or nil where this
// package keeps none. Postgres analyzes itself (autovacuum). Turso is left
// alone: its local read pool is made query-only on its one connection after
// it opens, so a replacement connection would not be.
func newPlannerStats(pools *gormdb.Pools) *plannerStats {
	if pools.Driver != gormdb.DriverSQLite {
		return nil
	}
	stats := &plannerStats{write: pools.Write}
	if pools.Read != pools.Write {
		stats.read = pools.Read
	}
	return stats
}

// keep analyzes the database every interval until ctx ends. It logs how
// long each analysis took, so a stall in the log can be told apart from one.
func (s *plannerStats) keep(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			began := time.Now()
			err := s.analyze(ctx)
			switch {
			case err != nil && ctx.Err() == nil:
				log.Printf("database: refresh planner statistics: %v", err)
			case err == nil:
				log.Printf("database: refreshed planner statistics in %s", time.Since(began).Round(time.Millisecond))
			}
		}
	}
}

// analyze runs ANALYZE on the write connection under plannerAnalysisLimit,
// then renews the read pool's idle connections. The limit is set each time
// because it belongs to the connection, and the pool may have replaced the
// one it was set on.
func (s *plannerStats) analyze(ctx context.Context) error {
	if err := s.write.WithContext(ctx).Connection(func(conn *gorm.DB) error {
		if err := conn.Exec(plannerAnalysisLimit).Error; err != nil {
			return err
		}
		return conn.Exec("ANALYZE").Error
	}); err != nil {
		return err
	}
	return s.renewReads(ctx)
}

// renewReads closes the read pool's idle connections, so the next read
// opens one that loads the statistics just written. A connection in use
// keeps the statistics it has until a later analysis finds it idle.
// database/sql discards a connection whose Raw returns driver.ErrBadConn,
// and taking a connection takes an idle one first. The read pool's
// connections open read-only from their DSN (gormdb), so a replacement is
// as read-only as the one it replaces.
func (s *plannerStats) renewReads(ctx context.Context) error {
	if s.read == nil {
		return nil
	}
	pool, err := s.read.DB()
	if err != nil {
		return err
	}
	for idle := pool.Stats().Idle; idle > 0; idle-- {
		conn, err := pool.Conn(ctx)
		if err != nil {
			return err
		}
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}
	return nil
}
