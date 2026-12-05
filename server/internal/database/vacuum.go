package database

import (
	"fmt"
	"log"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/store"
)

// sqliteIncrementalVacuum is PRAGMA auto_vacuum's value for INCREMENTAL.
const sqliteIncrementalVacuum = 2

// sqliteHasTables reports whether a SQLite database holds any table yet: one
// that does not is new, and has nothing to report when it is switched to
// incremental auto-vacuum.
func sqliteHasTables(db *gorm.DB) (bool, error) {
	var tables int64
	err := db.Raw("SELECT COUNT(*) FROM sqlite_master").Scan(&tables).Error
	return tables > 0, err
}

// reclaimSQLiteFreePages gives the file back the pages its database has freed
// (ADR 26-12-02-624 §3). SQLite keeps a page it frees on a free list, in the
// file, for good unless auto_vacuum says otherwise. A database in INCREMENTAL
// mode returns its free pages here; the event prune returns what it frees as
// it frees it (store.PruneSandboxEvents).
//
// A database in any other mode is switched, which takes one VACUUM, even on a
// new file: the journal mode set when it is opened has already written its
// first page, and the mode can only be changed before that. The VACUUM
// rewrites the live data into a fresh file and copies it back through the
// WAL, so on a database from before this start takes longer and needs free
// disk of up to twice the database's size, part of it in the temporary
// directory; it is logged. A new one has a schema and nothing else to copy.
// The WAL is truncated after, so the copy does not stay on disk beside the
// file.
//
// A VACUUM that fails is logged and the start goes on: the database works as
// it did, only without its pages given back, and the next start tries again.
// Failing the start would fail every start the same way, on a disk that may
// only be too full to copy the file, with nothing served to fix it from
// (database REVIEW.md).
func reclaimSQLiteFreePages(db *gorm.DB, existed bool) error {
	return db.Connection(func(conn *gorm.DB) error {
		var mode int
		if err := conn.Raw("PRAGMA auto_vacuum").Scan(&mode).Error; err != nil {
			return err
		}
		if mode == sqliteIncrementalVacuum {
			return store.IncrementalVacuum(conn)
		}
		if existed {
			before, err := sqliteFileSize(conn)
			if err != nil {
				return err
			}
			log.Printf("switching the SQLite database to incremental auto-vacuum: running VACUUM once over %s", before)
		}
		if err := conn.Exec("PRAGMA auto_vacuum = INCREMENTAL").Error; err != nil {
			return err
		}
		if err := conn.Exec("VACUUM").Error; err != nil {
			log.Printf("the SQLite database stays without incremental auto-vacuum until a start whose VACUUM succeeds; it needs free disk of up to twice the database's size: %v", err)
			return nil
		}
		if err := conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
			return err
		}
		if existed {
			after, err := sqliteFileSize(conn)
			if err != nil {
				return err
			}
			log.Printf("switched the SQLite database to incremental auto-vacuum: %s now", after)
		}
		return nil
	})
}

// sqliteSize is a SQLite database's pages, of which free are on its free list.
type sqliteSize struct {
	pages, free, pageSize int64
}

func (s sqliteSize) String() string {
	return fmt.Sprintf("%d MiB, %d MiB of it free", s.pages*s.pageSize>>20, s.free*s.pageSize>>20)
}

func sqliteFileSize(db *gorm.DB) (sqliteSize, error) {
	var size sqliteSize
	for _, pragma := range []struct {
		name string
		into *int64
	}{{"page_count", &size.pages}, {"freelist_count", &size.free}, {"page_size", &size.pageSize}} {
		if err := db.Raw("PRAGMA " + pragma.name).Scan(pragma.into).Error; err != nil {
			return size, fmt.Errorf("read PRAGMA %s: %w", pragma.name, err)
		}
	}
	return size, nil
}
