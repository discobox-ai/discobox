package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/x/gormdb"
)

// A sandbox agent that ran in a zone other than UTC stored its times with its
// own offset, and SQLite compares stored times as text. Opening the store
// rewrites them to UTC.
func TestOpenRewritesStoredTimesToUTC(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "agent.db")
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	// What an agent at UTC-7 wrote, as text, the way its driver formatted it,
	// in a store from before the rewrite, which has no stamp.
	if err := pools.Write.Where("key = ?", timesRewrittenUTCKey).Delete(&AgentState{}).Error; err != nil {
		t.Fatal(err)
	}
	err = pools.Write.Exec(`INSERT INTO harness_hook_logs (id, terminal_id, provider, event, payload, created_at) VALUES ('hook-1', 'term-1', 'claude', 'Stop', '{}', ?)`,
		"2026-12-12 10:00:00-07:00").Error
	_ = pools.Close()
	if err != nil {
		t.Fatal(err)
	}

	st, err = Open(ctx, dsn)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var stored string
	if err := st.write.Raw(`SELECT CAST(created_at AS TEXT) FROM harness_hook_logs WHERE id = 'hook-1'`).Row().Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "2026-12-12 17:00:00+00:00" {
		t.Errorf("created_at = %q, want 2026-12-12 17:00:00+00:00", stored)
	}
	// Stamped, so a later start reads one row instead of every time column.
	if err := st.write.Where("key = ?", timesRewrittenUTCKey).Take(&AgentState{}).Error; err != nil {
		t.Errorf("the rewrite was not stamped: %v", err)
	}
}
