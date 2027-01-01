package proxy

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	"github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/filter"
	"github.com/discobox-ai/x/gormdb"
)

// The SOCKS rule refuses a destination named in a host not written in ASCII,
// whatever the allow list holds, and audits why (#2491).
func TestSOCKSRuleRefusesAHostNotWrittenInASCII(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	// Room for the five connects: a client alone holds half the queue.
	recorder, err := audit.Open(context.Background(), dsn, 16, true, audit.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	flt := filter.New(filter.Config{Clients: map[string][]string{"sandbox-1": {"example.com", "*"}}})
	rule := &socksRule{proxy: newSOCKSProxy(flt, recorder, nil, nil, nil, testInstruments(t)), client: clientIdentity{ID: "sandbox-1"}}

	connect := func(host string) bool {
		t.Helper()
		_, allowed := rule.Allow(context.Background(), &socks5.Request{
			Request:  statute.Request{Command: statute.CommandConnect},
			DestAddr: &statute.AddrSpec{FQDN: host, Port: 443},
		})
		return allowed
	}
	if !connect("example.com") {
		t.Fatal("example.com refused, want it allowed by its entry")
	}
	for _, host := range []string{"ｅxample.com", "ＥＸＡＭＰＬＥ.com", "example。com", "１６９.２５４.１６９.２５４"} {
		if connect(host) {
			t.Errorf("%s allowed, want it refused", host)
		}
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}

	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var refused int64
	if err := pools.Read.Model(&audit.SOCKSConnect{}).Where("client_id = ? AND NOT allowed AND blocked_reason = ?", "sandbox-1", nonASCIIHostReason).Count(&refused).Error; err != nil {
		t.Fatalf("read socks audit: %v", err)
	}
	if refused != 4 {
		t.Fatalf("%d SOCKS connects audited as refused with %q, want 4", refused, nonASCIIHostReason)
	}
}

// The SOCKS rule refuses BIND and UDP ASSOCIATE, for every client, and
// audits why (#2568): the rule and the audit judge one request, and a UDP
// ASSOCIATE would relay datagrams neither sees. The library refuses any other
// command code before the rule runs.
func TestSOCKSRuleRefusesBindAndUDPAssociate(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	recorder, err := audit.Open(context.Background(), dsn, 8, true, audit.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	flt := filter.New(filter.Config{Clients: map[string][]string{"restricted": {"*"}}})
	proxy := newSOCKSProxy(flt, recorder, nil, nil, nil, testInstruments(t))
	clients := []string{"unrestricted", "restricted"}
	commands := map[string]byte{"bind": statute.CommandBind, "associate": statute.CommandAssociate}
	for _, client := range clients {
		rule := &socksRule{proxy: proxy, client: clientIdentity{ID: client}}
		for name, command := range commands {
			_, allowed := rule.Allow(context.Background(), &socks5.Request{
				Request:  statute.Request{Command: command},
				DestAddr: &statute.AddrSpec{IP: net.IPv4zero, Port: 0},
			})
			if allowed {
				t.Errorf("%s: %s allowed, want it refused", client, name)
			}
		}
		_, allowed := rule.Allow(context.Background(), &socks5.Request{
			Request:  statute.Request{Command: statute.CommandConnect},
			DestAddr: &statute.AddrSpec{FQDN: "example.com", Port: 443},
		})
		if !allowed {
			t.Errorf("%s: CONNECT refused, want it allowed", client)
		}
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}

	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var refused int64
	if err := pools.Read.Model(&audit.SOCKSConnect{}).Where("NOT allowed AND blocked_reason = ?", socksCommandReason).Count(&refused).Error; err != nil {
		t.Fatalf("read socks audit: %v", err)
	}
	if want := int64(len(clients) * len(commands)); refused != want {
		t.Fatalf("%d SOCKS requests audited as refused with %q, want %d", refused, socksCommandReason, want)
	}
}
