package proxy

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

func TestControlClientReadsTheSOCKSAudit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{Dir: filepath.Join(dir, "certs"), ServerHosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   filepath.Join(dir, "audit.db"),
		Recording:     RecordingConfig{Enabled: true, QueueSize: 16},
		Control: ControlConfig{
			TrustPublicKey: base64.StdEncoding.EncodeToString(publicKey),
			ProjectID:      "project-1",
			PoolID:         "pool-1",
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	base := time.Now().UTC().Add(-time.Minute)
	server.audit.RecordSOCKS(audit.SOCKSEvent{Time: base, ClientID: "sandbox-1", Operation: "connect", Destination: "github.com", Port: 22, Allowed: true, ConnectionID: "c1"})
	server.audit.RecordSOCKS(audit.SOCKSEvent{Time: base.Add(time.Second), ClientID: "sandbox-1", Operation: "ssh-exec", Destination: "github.com", Port: 22, Allowed: true, Detail: "git-upload-pack 'o/r.git'", HostKeyFingerprint: "SHA256:abc", BindingID: "bind-1", ConnectionID: "c1"})
	server.audit.RecordSOCKS(audit.SOCKSEvent{Time: base.Add(2 * time.Second), ClientID: "sandbox-2", Operation: "ssh-auth", Destination: "example.com", Port: 22, BlockedReason: "no binding", ConnectionID: "c2"})

	served := httptest.NewServer(server.ControlHandler())
	t.Cleanup(served.Close)
	client := NewControlClient(served.URL, privateKey, "project-1", "pool-1", nil)
	list := func(sandboxID string, query AuditSOCKSQueryOptions) []AuditSOCKSEvent {
		t.Helper()
		rows, err := client.ListSOCKS(ctx, sandboxID, query)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(list("", AuditSOCKSQueryOptions{})) != 3 {
		if time.Now().After(deadline) {
			t.Fatal("the proxy did not record 3 SOCKS rows")
		}
		time.Sleep(10 * time.Millisecond)
	}

	scoped := list("sandbox-1", AuditSOCKSQueryOptions{})
	if len(scoped) != 2 || scoped[0].Operation != "ssh-exec" || scoped[0].Detail != "git-upload-pack 'o/r.git'" || scoped[0].ConnectionID != "c1" || scoped[0].BindingID != "bind-1" || scoped[0].HostKeyFingerprint != "SHA256:abc" {
		t.Fatalf("sandbox-1 rows = %+v", scoped)
	}
	blocked := true
	if rows := list("", AuditSOCKSQueryOptions{Blocked: &blocked}); len(rows) != 1 || rows[0].BlockedReason != "no binding" {
		t.Fatalf("blocked = %+v, want the refused key", rows)
	}
	if rows := list("", AuditSOCKSQueryOptions{Host: "example.com"}); len(rows) != 1 || rows[0].ClientID != "sandbox-2" {
		t.Fatalf("host = %+v", rows)
	}
	if rows := list("", AuditSOCKSQueryOptions{Host: "example.com:22"}); len(rows) != 1 {
		t.Fatalf("host:port = %+v", rows)
	}
	if rows := list("", AuditSOCKSQueryOptions{Host: "example.com:2222"}); len(rows) != 0 {
		t.Fatalf("another port = %+v", rows)
	}
	all := list("", AuditSOCKSQueryOptions{Ascending: true})
	if rows := list("", AuditSOCKSQueryOptions{AfterID: all[0].ID}); len(rows) != 2 || rows[0].ID != all[1].ID {
		t.Fatalf("after %s = %+v", all[0].ID, rows)
	}
	if rows := list("", AuditSOCKSQueryOptions{ID: all[1].ID}); len(rows) != 1 || rows[0].ID != all[1].ID {
		t.Fatalf("id %s = %+v", all[1].ID, rows)
	}
	if rows := list("sandbox-2", AuditSOCKSQueryOptions{ID: all[1].ID}); len(rows) != 0 {
		t.Fatalf("another sandbox's row was read: %+v", rows)
	}
}
