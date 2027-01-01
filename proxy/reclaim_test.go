package proxy

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/x/gormdb"
)

// An audit database from before is converted, and its free pages given back,
// once the gate opens and never while another proxy may write it (ADR
// 26-12-21-349 §4). The age sweep's own freed pages go too, and so do they
// with no age sweep configured.
func TestTheSweeperShrinksTheAuditDatabaseBehindItsGate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention time.Duration
	}{{"with an age sweep", DefaultRetention}, {"with none", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dsn := filepath.Join(dir, "audit.db")
			pools := expiredAudit(t, dsn, tc.retention == 0)
			if err := pools.Write.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
				t.Fatal(err)
			}
			size := func() int64 {
				info, err := os.Stat(dsn)
				if err != nil {
					t.Fatal(err)
				}
				return info.Size()
			}
			before := size()

			prepared, err := PrepareCertificates(PrepareOptions{
				Dir:         filepath.Join(dir, "certs"),
				ServerHosts: []string{"127.0.0.1"},
				ClientIDs:   []string{"sandbox-1"},
			})
			if err != nil {
				t.Fatal(err)
			}
			exited, waiting := make(chan struct{}), make(chan struct{})
			server, err := NewServer(context.Background(), Config{
				ListenAddress: "127.0.0.1:0",
				CertDir:       prepared.Bundle.Dir,
				DatabaseDSN:   dsn,
				Recording:     RecordingConfig{Enabled: true, Retention: tc.retention},
				SweepGate: func(ctx context.Context) error {
					close(waiting)
					select {
					case <-exited:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			}, prepared.Bundle, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })
			server.connMu.Lock()
			server.startRetentionSweeper()
			server.connMu.Unlock()

			<-waiting
			time.Sleep(100 * time.Millisecond)
			if mode := auditPragma(t, pools, "auto_vacuum"); mode != 0 {
				t.Fatalf("auto_vacuum = %d while another proxy writes, want 0", mode)
			}
			close(exited)
			deadline := time.Now().Add(10 * time.Second)
			for auditPragma(t, pools, "auto_vacuum") != 2 || auditPragma(t, pools, "freelist_count") != 0 || size() >= before/2 {
				if time.Now().After(deadline) {
					t.Fatalf("auto_vacuum = %d with %d pages free in a file of %d bytes that had %d, want 2 (INCREMENTAL), none, and under half",
						auditPragma(t, pools, "auto_vacuum"), auditPragma(t, pools, "freelist_count"), size(), before)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// expiredAudit is an audit database from before gormdb created files in
// INCREMENTAL mode, with rows past the retention, or with the pages of
// deleted ones still in the file.
func expiredAudit(t *testing.T, dsn string, deleted bool) *gormdb.Pools {
	t.Helper()
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(t.Context(), "PRAGMA journal_mode = WAL"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	seeded, err := audit.Open(context.Background(), dsn, 8, true, audit.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	if err := seeded.Close(); err != nil {
		t.Fatal(err)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	old := time.Now().UTC().Add(-72 * time.Hour)
	rows := make([]audit.HTTPExchange, 1000)
	for i := range rows {
		rows[i] = audit.HTTPExchange{CreatedAt: old, WrittenAt: old, ClientID: "sbx-old", Host: "example.com"}
	}
	if err := pools.Write.CreateInBatches(rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	if deleted {
		if err := pools.Write.Where("1 = 1").Delete(&audit.HTTPExchange{}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return pools
}

// auditPragma reads the database first, as a connection from before a
// conversion reports the old mode until it does.
func auditPragma(t *testing.T, pools *gormdb.Pools, name string) int64 {
	t.Helper()
	remaining(t, pools)
	var value int64
	if err := pools.Write.Raw("SELECT COUNT(*) FROM sqlite_master").Scan(&value).Error; err != nil {
		t.Fatal(err)
	}
	if err := pools.Write.Raw("PRAGMA " + name).Scan(&value).Error; err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}
