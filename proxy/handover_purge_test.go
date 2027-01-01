package proxy

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

// A proxy taking over from one still draining purges a sandbox the draining
// one still records; once its SweepGate opens, the draining one has exited,
// and what it wrote of the sandbox after the purge goes too (ADR 26-11-26-536
// §3).
func TestPurgeDuringAHandoverIsRunAgainOnceTheGateOpens(t *testing.T) {
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sbx_gone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dsn := filepath.Join(dir, "audit.db")
	draining, err := audit.Open(context.Background(), dsn, 8, true, audit.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = draining.Close() })
	exited := make(chan struct{})
	server, err := NewServer(context.Background(), Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   dsn,
		Recording:     RecordingConfig{Enabled: true},
		SweepGate: func(ctx context.Context) error {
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

	if _, err := server.audit.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	// An exchange the draining proxy carried ends after the purge.
	draining.RecordHTTP(audit.HTTPEvent{Time: time.Now(), ClientID: "sbx_gone", Method: http.MethodGet, Host: "example.com"})
	if err := draining.Close(); err != nil {
		t.Fatalf("Close() the draining recorder: %v", err)
	}
	rows := func() int {
		listed, err := server.audit.ListHTTP(context.Background(), audit.QueryOptions{ClientID: "sbx_gone"})
		if err != nil {
			t.Fatalf("ListHTTP() error = %v", err)
		}
		return len(listed)
	}
	if got := rows(); got != 1 {
		t.Fatalf("the draining proxy's row is %d before it exits, want 1 (nothing purges it early)", got)
	}
	close(exited)
	deadline := time.Now().Add(5 * time.Second)
	for rows() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the purged sandbox's row the draining proxy wrote is still there after the gate opened")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
