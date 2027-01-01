package proxy

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// dnsAuditFixture runs a proxy with recording and a control API, records DNS
// queries through the exported RecordDNS — the way the pool's DNS server,
// running beside the proxy, does — and returns a client for the control API.
func dnsAuditFixture(t *testing.T) (*ControlClient, string, ed25519.PrivateKey) {
	t.Helper()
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
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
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
	server.RecordDNS(DNSAuditEvent{Time: base, ClientID: "sandbox-1", Name: "api.github.com", Type: "A", RCode: "NOERROR", Answers: []string{"192.0.2.1"}})
	server.RecordDNS(DNSAuditEvent{Time: base.Add(time.Second), ClientID: "sandbox-2", Name: "example.com", Type: "AAAA", RCode: "NXDOMAIN"})
	server.RecordDNS(DNSAuditEvent{Time: base.Add(2 * time.Second), ClientID: "sandbox-2", Name: "api.github.com", Type: "A", Error: "upstream timed out"})

	served := httptest.NewServer(server.ControlHandler())
	t.Cleanup(served.Close)
	client := NewControlClient(served.URL, privateKey, "project-1", "pool-1", nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, err := client.ListDNS(ctx, "", AuditDNSQueryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 3 {
			return client, served.URL, privateKey
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy recorded %d dns rows, want 3", len(rows))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestControlClientReadsTheDNSAudit(t *testing.T) {
	client, _, _ := dnsAuditFixture(t)
	ctx := context.Background()

	scoped, err := client.ListDNS(ctx, "sandbox-2", AuditDNSQueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 2 || scoped[0].ClientID != "sandbox-2" || scoped[1].ClientID != "sandbox-2" {
		t.Fatalf("scoped read = %+v, want only sandbox-2's queries", scoped)
	}
	if scoped[0].Error != "upstream timed out" || scoped[1].RCode != "NXDOMAIN" {
		t.Fatalf("newest first with outcomes: %+v", scoped)
	}

	named, err := client.ListDNS(ctx, "", AuditDNSQueryOptions{Name: "api.github.com", Ascending: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(named) != 2 || named[0].ClientID != "sandbox-1" || named[0].Answers != "192.0.2.1" {
		t.Fatalf("by name, oldest first = %+v", named)
	}

	one, err := client.ListDNS(ctx, "", AuditDNSQueryOptions{ID: named[1].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 1 || one[0].ID != named[1].ID {
		t.Fatalf("by id %s = %+v, want that row alone", named[1].ID, one)
	}

	after, err := client.ListDNS(ctx, "", AuditDNSQueryOptions{AfterID: named[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 2 || after[0].ID != named[0].ID+1 {
		t.Fatalf("after %s = %+v, want the two written after it in write order", named[0].ID, after)
	}
}

// A DNS read refuses what only means something for an exchange, and a cursor
// spelled for the HTTP trail: answering 200 would read as "these matched".
func TestControlDNSRefusesHTTPFiltersAndCursors(t *testing.T) {
	client, url, key := dnsAuditFixture(t)
	token, err := CreateControlToken(key, ControlTokenClaims{ProjectID: "project-1", PoolID: "pool-1", Scopes: []string{ScopeAuditRead}})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"host=example.com", "min_status=400", "blocked=true", "after_id=http_1", "id=http_1"} {
		resp, err := client.get(context.Background(), url+"/audit/dns?"+query, token)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET /audit/dns?%s = %d, want 400", query, resp.StatusCode)
		}
	}
}

// A sandbox-scoped token reads its own sandbox's drop counts, never another
// sandbox's: the narrowing the row routes get applies to /audit/dropped too.
func TestControlDroppedIsNarrowedToTheTokensSandbox(t *testing.T) {
	ctx := t.Context()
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
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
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
	// sandbox-1 makes one lookup; then sandbox-2 spends its whole DNS audit
	// budget and then some. sandbox-1's goes first: after the flood the shared
	// DNS queue can still be full, and its lookup would be dropped, and
	// rightly counted as its own.
	now := time.Now().UTC()
	server.RecordDNS(DNSAuditEvent{Time: now, ClientID: "sandbox-1", Name: "api.github.com", Type: "A", RCode: "NOERROR"})
	for i := range 1000 {
		server.RecordDNS(DNSAuditEvent{Time: now, ClientID: "sandbox-2", Name: fmt.Sprintf("n%d.example.com", i), Type: "A", RCode: "NOERROR"})
	}

	served := httptest.NewServer(server.ControlHandler())
	t.Cleanup(served.Close)
	client := NewControlClient(served.URL, privateKey, "project-1", "pool-1", nil)
	read := func(sandboxID string) AuditStanding {
		t.Helper()
		token, err := CreateControlToken(privateKey, ControlTokenClaims{ProjectID: "project-1", PoolID: "pool-1", SandboxID: sandboxID, Scopes: []string{ScopeAuditRead}})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.get(ctx, served.URL+"/audit/dropped", token)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /audit/dropped as %q = %d, want 200", sandboxID, resp.StatusCode)
		}
		var standing AuditStanding
		if err := json.NewDecoder(resp.Body).Decode(&standing); err != nil {
			t.Fatal(err)
		}
		return standing
	}
	if pool := read(""); pool.DNSDropped == 0 {
		t.Fatalf("pool-wide read = %+v, want sandbox-2's drops counted", pool)
	}
	if own := read("sandbox-1"); own.DNSDropped != 0 || own.Dropped != 0 {
		t.Fatalf("sandbox-1's token read %+v, want its own counts (none), not the pool's", own)
	}
	// The bytes its rows hold are its own as well, through the client the pool
	// agent uses.
	waitForTrail(t, server)
	pool, err := client.Standing(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	own, err := client.Standing(ctx, "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	if own.Bytes.DNS == 0 || own.Bytes.DNS >= pool.Bytes.DNS {
		t.Fatalf("sandbox-1's rows hold %d bytes of the pool's %d, want its one lookup's", own.Bytes.DNS, pool.Bytes.DNS)
	}
}
