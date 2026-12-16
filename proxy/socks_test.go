package proxy

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/filter"
	"github.com/discobox-ai/x/gormdb"
)

// The SOCKS rule refuses a destination named in a host not written in ASCII,
// whatever the allow list holds, and audits why (#2491). The SOCKS library
// resolves a name before the rule runs, and Go's resolver refuses this one,
// so only a direct call reaches the rule with it: the integration test cannot
// tell the rule's refusal from the failed lookup.
func TestSOCKSRuleRefusesAHostNotWrittenInASCII(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	// Room for the five connects: a client alone holds half the queue.
	recorder, err := audit.Open(context.Background(), dsn, 16, true)
	if err != nil {
		t.Fatal(err)
	}
	flt := filter.New(filter.Config{Clients: map[string][]string{"sandbox-1": {"example.com", "*"}}})
	rule := &socksRule{proxy: newSOCKSProxy(flt, recorder, nil), client: clientIdentity{ID: "sandbox-1"}}

	connect := func(host string) bool {
		t.Helper()
		_, allowed := rule.Allow(context.Background(), &socks5.Request{DestAddr: &statute.AddrSpec{FQDN: host, Port: 443}})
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
