package service

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// startWithReportedPool starts a service over a pool whose agent reported
// ready a minute ago, as a server whose member is member. It returns the
// service, and the pool as the service left it.
func startWithReportedPool(ctx context.Context, t *testing.T, st *store.Store, db *gorm.DB, member func() *cluster.Member) (*Service, *model.Pool) {
	t.Helper()
	// A pool on a provider this server cannot build is still invalidated; the
	// type keeps the test from booting a real host.
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Name: "test", Type: "unsupported", Disabled: true}
	if err := st.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1", RegisteredAt: &now,
		PoolManifest:      model.PoolManifest{Name: "Default", ProviderInstanceID: provider.ID},
		ResourceLifecycle: model.ResourceLifecycle{State: model.PoolStateActive, DesiredState: model.DesiredStatePresent}}
	if err := st.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	// The report has to be from before this run to be one this run distrusts,
	// and startup stamps its health check with the same clock this status was
	// stamped with. On a coarse clock — Windows moves in ~15ms steps — both land
	// on the same instant and the report reads as current. Age it so the test
	// is about startup invalidating an old report rather than about how finely
	// the host's clock ticks.
	if err := db.Model(&model.Pool{}).Where("id = ?", pool.ID).
		UpdateColumn("status_reported_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	engine, err := reconcile.New(db, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, st, engine, Options{Cluster: member(), AssetDir: t.TempDir()})
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := svc.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	pool, err = st.GetPoolByID(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	return svc, pool
}

func TestStartRequiresNewPoolHealthReports(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, db := newProviderInstanceTestStore(ctx, t)
	_, pool := startWithReportedPool(ctx, t, st, db.Write, func() *cluster.Member { return joinMember(t, db.Write) })
	if pool.Health(time.Now()) != model.PoolHealthUnknown || pool.IsReady() {
		t.Fatalf("service started trusting old health: %+v", pool)
	}
	if pool.RegisteredAt == nil || pool.State != model.PoolStateActive {
		t.Fatal("startup discarded lifecycle or registration")
	}
	pool, _, err := st.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !pool.IsReady() {
		t.Fatal("fresh status did not recover health")
	}
}

// A server that joins others already running on the database is not the
// control plane coming back: the pools' reports are to the running servers,
// and stay as current as they were (ADR 26-12-08-417 §4).
func TestStartJoiningRunningServersKeepsPoolHealth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, db := newProviderInstanceTestStore(ctx, t)
	joinMember(t, db.Write) // the server already running
	svc, pool := startWithReportedPool(ctx, t, st, db.Write, func() *cluster.Member { return joinMember(t, db.Write) })
	if !pool.IsReady() {
		t.Fatalf("a server joining a running one discarded the pools' health: %s", pool.Health(time.Now()))
	}
	// Nor does it hold its own health back on a pool upgrade: which server
	// reconciles the pool is the engine's choice, not this one's.
	if n := svc.PoolsUpgrading(ctx).Upgrading; n != 0 {
		t.Fatalf("a server joining a running one waits on %d pool upgrades", n)
	}
}

func joinMember(t *testing.T, db *gorm.DB) *cluster.Member {
	t.Helper()
	member, err := cluster.Join(context.Background(), db, cluster.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(member.Leave)
	return member
}
