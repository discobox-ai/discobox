package server

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/metrictest"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func openGauges(t *testing.T) (*database.DB, *metrictest.Reader, func() error) {
	t.Helper()
	metrics := metrictest.Install(t)
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	stop, err := registerDatabaseGauges(store.New(db.Write, db.Read), time.Now)
	if err != nil {
		t.Fatalf("register gauges: %v", err)
	}
	t.Cleanup(func() { _ = stop() })
	mustCreate(t, db, &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"})
	mustCreate(t, db, &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "test", Name: "test"})
	return db, metrics, stop
}

func mustCreate(t *testing.T, db *database.DB, row any) {
	t.Helper()
	if err := db.Write.Create(row).Error; err != nil {
		t.Fatalf("create %T: %v", row, err)
	}
}

// reportedPool is a pool whose agent reported it, ready and taking sandboxes,
// at reported.
func reportedPool(id string, reported time.Time, cpu float64, memory, storage int64) *model.Pool {
	return &model.Pool{
		ID: id, ProjectID: "project-1",
		PoolManifest: model.PoolManifest{Name: id, ProviderInstanceID: "provider-1"},
		Ready:        true, Schedulable: true,
		AvailableCPUVCPUs: cpu, AvailableMemoryBytes: memory, AvailableStorageBytes: storage,
		StatusReportedAt:  &reported,
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.PoolStateActive},
	}
}

func assertGauge(t *testing.T, metrics *metrictest.Reader, name string, want map[string]float64) {
	t.Helper()
	if got := metrics.Collect(t, name); !maps.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", name, got, want)
	}
}

func TestSandboxGaugeFollowsStateChanges(t *testing.T) {
	db, metrics, stop := openGauges(t)
	assertGauge(t, metrics, "discobox.sandbox.count", map[string]float64{})

	now := time.Now().UTC()
	mustCreate(t, db, reportedPool("pool-1", now, 1, 1, 1))
	for _, id := range []string{"sandbox-1", "sandbox-2"} {
		mustCreate(t, db, &model.Sandbox{
			ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id,
			ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1},
		})
	}
	assertGauge(t, metrics, "discobox.sandbox.count", map[string]float64{"runtime_state=unobserved,state=pending": 2})

	setState := func(id, state, runtimeState string) {
		t.Helper()
		if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", id).
			Updates(map[string]any{"state": state, "runtime_state": runtimeState}).Error; err != nil {
			t.Fatal(err)
		}
	}
	setState("sandbox-1", model.SandboxStateReady, model.SandboxRuntimeStateRunning)
	assertGauge(t, metrics, "discobox.sandbox.count", map[string]float64{
		"runtime_state=unobserved,state=pending": 1,
		"runtime_state=running,state=ready":      1,
	})
	// A series left empty reads zero rather than its last value.
	setState("sandbox-1", model.SandboxStateReady, model.SandboxRuntimeStateStopped)
	setState("sandbox-2", model.SandboxStateReady, model.SandboxRuntimeStateStopped)
	assertGauge(t, metrics, "discobox.sandbox.count", map[string]float64{
		"runtime_state=unobserved,state=pending": 0,
		"runtime_state=running,state=ready":      0,
		"runtime_state=stopped,state=ready":      2,
	})

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertGauge(t, metrics, "discobox.sandbox.count", map[string]float64{})
}

// exported collects what a periodic reader exports.
type exported struct{ names chan []string }

func (e exported) Temporality(kind sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(kind)
}

func (e exported) Aggregation(kind sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(kind)
}

func (e exported) Export(_ context.Context, metrics *metricdata.ResourceMetrics) error {
	var names []string
	for _, scope := range metrics.ScopeMetrics {
		for _, m := range scope.Metrics {
			names = append(names, m.Name)
		}
	}
	e.names <- names
	return nil
}

func (e exported) ForceFlush(context.Context) error { return nil }
func (e exported) Shutdown(context.Context) error   { return nil }

// A database that cannot be read costs an export the gauges and nothing else.
// It takes the periodic reader the server exports with to show it: that one
// drops the whole export when a callback answers an error.
func TestAFailedGaugeReadLeavesTheOtherMetrics(t *testing.T) {
	exporter := exported{names: make(chan []string, 4)}
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter, sdkmetric.WithInterval(time.Hour))))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = provider.Shutdown(context.Background())
	})
	// Never migrated, so every read of the gauges fails, and is itself timed.
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	stop, err := registerDatabaseGauges(store.New(db.Write, db.Read), time.Now)
	if err != nil {
		t.Fatalf("register gauges: %v", err)
	}
	t.Cleanup(func() { _ = stop() })
	if err := db.Write.Exec("SELECT 1").Error; err != nil {
		t.Fatal(err)
	}

	if err := provider.ForceFlush(context.Background()); err != nil {
		t.Fatalf("export: %v", err)
	}
	select {
	case names := <-exporter.names:
		if !slices.Equal(names, []string{"discobox.db.operation.duration"}) {
			t.Fatalf("exported %v, want the database latency alone", names)
		}
	default:
		t.Fatal("nothing was exported")
	}
}

func TestPoolCapacityGauges(t *testing.T) {
	db, metrics, _ := openGauges(t)
	const cpu, memory, storage = "discobox.pool.available.cpu", "discobox.pool.available.memory", "discobox.pool.available.storage"
	now := time.Now().UTC()

	// A pool that never reported has no capacity to say anything of.
	silent := reportedPool("silent", now, 0, 0, 0)
	silent.StatusReportedAt = nil
	mustCreate(t, db, silent)
	assertGauge(t, metrics, storage, map[string]float64{})

	// One whose agent has not measured its disk says so, and is no full disk.
	unmeasured := reportedPool("unmeasured", now, 0, 0, 0)
	unmeasured.HealthConditions = []poolhealth.Condition{{Type: poolhealth.TypeDisk, Status: poolhealth.StatusUnknown}}
	mustCreate(t, db, unmeasured)
	assertGauge(t, metrics, storage, map[string]float64{})

	// One whose sandboxes are machines of their own reports storage alone.
	mustCreate(t, db, reportedPool("machines", now, 0, 0, 100))
	assertGauge(t, metrics, cpu, map[string]float64{})
	assertGauge(t, metrics, memory, map[string]float64{})
	assertGauge(t, metrics, storage, map[string]float64{"status=schedulable": 100, "status=unavailable": 0, "status=stale": 0})

	mustCreate(t, db, reportedPool("up", now, 4, 40, 400))
	held := reportedPool("held", now, 8, 80, 800)
	held.Schedulable = false
	mustCreate(t, db, held)
	mustCreate(t, db, reportedPool("gone-quiet", now.Add(-2*model.PoolHeartbeatTimeout), 16, 160, 1600))
	revoked := reportedPool("revoked", now, 32, 320, 3200)
	revoked.RevokedAt = &now
	mustCreate(t, db, revoked)
	assertGauge(t, metrics, cpu, map[string]float64{"status=schedulable": 4, "status=unavailable": 8, "status=stale": 16})
	assertGauge(t, metrics, memory, map[string]float64{"status=schedulable": 40, "status=unavailable": 80, "status=stale": 160})
	assertGauge(t, metrics, storage, map[string]float64{"status=schedulable": 500, "status=unavailable": 800, "status=stale": 1600})

	// Capacity that runs out reads zero, not absent.
	if err := db.Write.Model(&model.Pool{}).Where("id = ?", "up").
		Updates(map[string]any{"schedulable": false, "available_memory_bytes": 5}).Error; err != nil {
		t.Fatal(err)
	}
	assertGauge(t, metrics, cpu, map[string]float64{"status=schedulable": 0, "status=unavailable": 12, "status=stale": 16})
	assertGauge(t, metrics, memory, map[string]float64{"status=schedulable": 0, "status=unavailable": 85, "status=stale": 160})

	// With only the unmeasured disk left schedulable, there is no figure for
	// that status, though there was one before.
	if err := db.Write.Model(&model.Pool{}).Where("id = ?", "machines").Update("schedulable", false).Error; err != nil {
		t.Fatal(err)
	}
	assertGauge(t, metrics, storage, map[string]float64{"status=unavailable": 1300, "status=stale": 1600})
}
