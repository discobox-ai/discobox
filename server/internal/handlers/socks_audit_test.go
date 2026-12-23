package handlers

import (
	"context"
	"testing"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	svcapi "github.com/discobox-ai/discobox/server/internal/services"
)

// socksAuditPools answers ListSOCKSAudit and records the filter.
type socksAuditPools struct {
	svcapi.PoolService
	filter *svcapi.SOCKSAuditFilter
	result *svcapi.SOCKSAuditResult
}

func (p socksAuditPools) ListSOCKSAudit(_ context.Context, _ string, filter svcapi.SOCKSAuditFilter) (*svcapi.SOCKSAuditResult, error) {
	*p.filter = filter
	return p.result, nil
}

// Every field comes out flat through the JSON round trip.
func TestListSOCKSAuditReturnsEveryFieldAndReadsPoolCursors(t *testing.T) {
	createdAt := time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)
	var filter svcapi.SOCKSAuditFilter
	h := New(svcapi.Services{Pools: socksAuditPools{filter: &filter, result: &svcapi.SOCKSAuditResult{
		Events: []svcapi.PoolSOCKSAuditEvent{{PoolID: "pool-a", SOCKSAuditEvent: sandbox.SOCKSAuditEvent{
			ID: 7, CreatedAt: createdAt, SandboxID: "sbx_1", Operation: "ssh-exec", Host: "github.com", Port: 22,
			BlockedReason: "why", Detail: "git-upload-pack", HostKeyFingerprint: "SHA256:abc", BindingID: "bind-1", ConnectionID: "c1",
		}}},
		UnavailablePools: []svcapi.UnavailableAuditPool{},
	}}})
	res, err := h.ListSocksAudit(context.Background(), serverapi.ListSocksAuditParams{
		ProjectId: "project-1", Host: serverapi.NewOptString("github.com"), Blocked: serverapi.NewOptBool(true),
		After: []string{"pool-a:socks_4", "pool-a:socks_6"},
	})
	if err != nil {
		t.Fatalf("ListSocksAudit() error = %v", err)
	}
	if filter.Host != "github.com" || filter.Blocked == nil || !*filter.Blocked || filter.Limit != 100 || filter.After["pool-a"] != 6 {
		t.Fatalf("filter = %+v", filter)
	}
	body, ok := res.(*serverapi.ListSOCKSAuditBody)
	if !ok || len(body.Events) != 1 {
		t.Fatalf("response = %T %+v", res, res)
	}
	e := body.Events[0]
	if e.PoolId != "pool-a" || e.ID != "socks_7" || !e.CreatedAt.Equal(createdAt) || e.Operation != "ssh-exec" || e.Port != 22 || e.Allowed ||
		e.BlockedReason.Or("") != "why" || e.Detail.Or("") != "git-upload-pack" || e.HostKeyFingerprint.Or("") != "SHA256:abc" ||
		e.BindingId.Or("") != "bind-1" || e.ConnectionId.Or("") != "c1" {
		t.Fatalf("event = %+v", e)
	}

	// Another trail's cursor is refused, not read as a row number here.
	res, err = h.ListSocksAudit(context.Background(), serverapi.ListSocksAuditParams{ProjectId: "project-1", After: []string{"pool-a:http_7"}})
	if err != nil {
		t.Fatal(err)
	}
	if problem, ok := res.(*serverapi.ErrorModelStatusCode); !ok || problem.StatusCode != 400 {
		t.Fatalf("an HTTP cursor = %T %+v, want 400", res, res)
	}
}
