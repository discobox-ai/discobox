package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/x/gormdb"
)

// Every exec's shim opens the store before it binds the socket its attach
// dials, so opening a database that has nothing left to migrate must not wait
// for the box's one write lock, which the agent or another shim may hold.
func TestOpenMigratedStoreDoesNotWaitForTheWriteLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "harness.db")
	openStore(ctx, t, path)

	holder, err := gormdb.Open(gormdb.Config{DSN: path})
	if err != nil {
		t.Fatalf("open lock holder: %v", err)
	}
	defer holder.Close()
	tx := holder.Write.Begin()
	if tx.Error != nil {
		t.Fatalf("take the write lock: %v", tx.Error)
	}
	defer tx.Rollback()

	started := time.Now()
	st, err := Open(ctx, path)
	waited := time.Since(started).Round(time.Millisecond)
	if err != nil {
		t.Fatalf("open while another connection holds the write lock: %v (after %s)", err, waited)
	}
	defer st.Close()
	if waited > time.Second {
		t.Fatalf("open waited %s for the write lock", waited)
	}
}
