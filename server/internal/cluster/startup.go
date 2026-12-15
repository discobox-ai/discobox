package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log/slog"
	"time"

	"gorm.io/gorm"
)

// startupLockKey is the PostgreSQL advisory lock a starting server holds from
// the database upgrade until its services have started. The value is
// arbitrary; it is fixed so every server of every release asks for the same
// lock.
const startupLockKey int64 = 0x646973636f626f78 // "discobox"

// startupLockLogEvery is how often a server waiting for another's startup
// says so.
const startupLockLogEvery = 10 * time.Second

// LockStartup waits until no other server sharing the database is starting,
// and returns the function that lets the next one start. A server holds it
// across what every start writes on the assumption that nothing else does:
// the schema upgrade and its backfills, the default data, and the sweeps
// that bring stored rows up to this release. On SQLite it does nothing: no
// other server can share that database (ADR 0019's lock covers it).
//
// The lock is a session-level advisory lock on a connection held for the
// purpose, so a server that dies while starting releases it with its
// connection.
func LockStartup(ctx context.Context, db *gorm.DB) (func(), error) {
	if db.Name() != "postgres" {
		return func() {}, nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("hold a connection for the startup lock: %w", err)
	}
	started := time.Now()
	for {
		var held bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", startupLockKey).Scan(&held); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("take the startup lock: %w", err)
		}
		if held {
			break
		}
		if time.Since(started) >= startupLockLogEvery {
			slog.InfoContext(ctx, "waiting for another server sharing the database to finish starting", "waited", time.Since(started).Round(time.Second))
			started = time.Now()
		}
		select {
		case <-ctx.Done():
			_ = conn.Close()
			return nil, ctx.Err()
		case <-time.After(acquirePoll):
		}
	}
	return func() { unlockStartup(conn) }, nil
}

func unlockStartup(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", startupLockKey); err != nil {
		// Closing a sql.Conn hands it back to the pool, lock and all. Telling
		// the pool it is bad closes the session, which releases the lock.
		slog.Warn("release the startup lock; dropping its connection instead", "error", err)
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = conn.Close()
}
