package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/store"
)

type countedRead struct{}

// countReads counts the queries run on handle's connection pool for a context
// marked with countedRead, so the app's background work is left out. It tells
// the pools apart by their sql.DB: a database's write and read handles share
// one GORM callback registry. Call it before the app starts, since a callback
// cannot be registered while a query runs.
func countReads(t *testing.T, name string, handle *gorm.DB) *int {
	t.Helper()
	pool, err := handle.DB()
	if err != nil {
		t.Fatalf("%s pool: %v", name, err)
	}
	n := new(int)
	if err := handle.Callback().Query().Before("gorm:query").Register("test:count_reads_"+name, func(tx *gorm.DB) {
		if tx.Statement.Context.Value(countedRead{}) == nil {
			return
		}
		if on, err := tx.DB(); err == nil && on == pool {
			*n++
		}
	}); err != nil {
		t.Fatalf("register query counter: %v", err)
	}
	return n
}

// polledReads are the reads that repeat on a timer for as long as a client
// stays connected: a child request's recheck and an event stream's page and
// position.
var polledReads = map[string]func(context.Context, *store.Store) error{
	"child authority": func(ctx context.Context, s *store.Store) error {
		_, err := s.ChildAuthorityVersion(ctx, "project", "lead", "child", true)
		return err
	},
	"event page": func(ctx context.Context, s *store.Store) error {
		_, err := s.ListSandboxEventsAfter(ctx, "project", 0, 10)
		return err
	},
	"event position": func(ctx context.Context, s *store.Store) error {
		_, err := s.GetSandboxEventPosition(ctx)
		return err
	},
}

func newPollTestApp(t *testing.T, write, read, currentRead *gorm.DB) *store.Store {
	t.Helper()
	opts := DefaultAppOptions()
	opts.AssetDir = t.TempDir()
	opts.DataDir = t.TempDir()
	_, _, appStore, stop, err := NewApp(context.Background(), write, read, currentRead, opts)
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(ctx); err != nil {
			t.Errorf("stop services: %v", err)
		}
	})
	return appStore
}

// On SQLite the write handle is one connection, which every write waits for.
// The polled reads stay off it.
func TestPolledReadsStayOffTheSQLiteWriteConnection(t *testing.T) {
	skipWithoutDocker(t)
	db := newAppTestDB(context.Background(), t)
	onWrite, onRead := countReads(t, "write", db.Write), countReads(t, "read", db.Read)
	appStore := newPollTestApp(t, db.Write, db.Read, db.CurrentRead())
	ctx := context.WithValue(context.Background(), countedRead{}, true)
	for name, read := range polledReads {
		t.Run(name, func(t *testing.T) {
			*onWrite, *onRead = 0, 0
			if err := read(ctx, appStore); err != nil {
				t.Fatal(err)
			}
			if *onWrite != 0 || *onRead == 0 {
				t.Errorf("%d queries on the write connection and %d on the read pool, want all on the read pool", *onWrite, *onRead)
			}
		})
	}
}

// With a read replica, which may lag, the polled reads stay on the primary.
// A second database stands in for the replica: NewApp is given the handles
// database.DB has for Postgres with a read DSN, where CurrentRead is Write.
func TestPolledReadsNeverUseALaggingReplica(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	primary := newAppTestDB(ctx, t)
	replica, err := database.New(database.Config{DSN: "sqlite3://" + filepath.Join(t.TempDir(), "replica.db")})
	if err != nil {
		t.Fatalf("open replica: %v", err)
	}
	t.Cleanup(func() { _ = replica.Close() })
	if err := replica.Migrate(ctx); err != nil {
		t.Fatalf("migrate replica: %v", err)
	}
	onPrimary, onReplica := countReads(t, "primary", primary.Write), countReads(t, "replica", replica.Write)
	appStore := newPollTestApp(t, primary.Write, replica.Write, primary.Write)
	ctx = context.WithValue(ctx, countedRead{}, true)
	for name, read := range polledReads {
		t.Run(name, func(t *testing.T) {
			*onPrimary, *onReplica = 0, 0
			if err := read(ctx, appStore); err != nil {
				t.Fatal(err)
			}
			if *onReplica != 0 || *onPrimary == 0 {
				t.Errorf("%d queries on the replica and %d on the primary, want all on the primary", *onReplica, *onPrimary)
			}
		})
	}
}
