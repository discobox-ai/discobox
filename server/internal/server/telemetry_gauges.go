package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// gaugeReadTimeout bounds one export's read of the database for the gauges.
// Every other metric waits for it, so a stalled database delays the export
// that carries the latency histogram, and costs it only these gauges.
const gaugeReadTimeout = 5 * time.Second

// What the pool capacity gauges say of the capacity they carry.
const (
	poolCapacitySchedulable = "schedulable"
	poolCapacityUnavailable = "unavailable"
	poolCapacityStale       = "stale"
)

var poolCapacityStatuses = []string{poolCapacitySchedulable, poolCapacityUnavailable, poolCapacityStale}

// databaseGauges are the gauges read from the database at each export. They
// describe the whole database, not this server, so every server sharing one
// exports the same values.
type databaseGauges struct {
	store *store.Store
	now   func() time.Time

	sandboxes metric.Int64ObservableGauge
	cpu       metric.Float64ObservableGauge
	memory    metric.Int64ObservableGauge
	storage   metric.Int64ObservableGauge

	// What has been exported so far, and so is exported as zero once there is
	// none: a series that only stopped would keep its last value in a backend
	// for a while, beside the series its sandboxes moved to. The SDK runs one
	// reader's callbacks one at a time, and the server has one reader.
	sandboxStates                    map[sandboxStates]struct{}
	cpuSeen, memorySeen, storageSeen bool
}

// sandboxStates is one series of the sandbox gauge.
type sandboxStates struct{ state, runtimeState string }

// registerDatabaseGauges registers the gauges on the global meter provider,
// which with metrics off never reads them. stop unregisters them, and is
// called before the database closes.
func registerDatabaseGauges(appStore *store.Store, now func() time.Time) (stop func() error, err error) {
	g := &databaseGauges{store: appStore, now: now, sandboxStates: map[sandboxStates]struct{}{}}
	meter := otel.Meter("github.com/discobox-ai/discobox/server/internal/server")
	var errs [6]error
	g.sandboxes, errs[0] = meter.Int64ObservableGauge("discobox.sandbox.count",
		metric.WithUnit("{sandbox}"),
		metric.WithDescription("Sandboxes in the database, by lifecycle and runtime state."))
	g.cpu, errs[1] = meter.Float64ObservableGauge("discobox.pool.available.cpu",
		metric.WithUnit("{vcpu}"),
		metric.WithDescription("The vCPUs pool agents last reported their hosts have. Use does not lower it."))
	g.memory, errs[2] = meter.Int64ObservableGauge("discobox.pool.available.memory",
		metric.WithUnit("By"),
		metric.WithDescription("The memory pool agents last reported available."))
	g.storage, errs[3] = meter.Int64ObservableGauge("discobox.pool.available.storage",
		metric.WithUnit("By"),
		metric.WithDescription("The storage pool agents last reported available."))
	// Two callbacks, so a failed read of one leaves the other's gauges.
	var sandboxes, pools metric.Registration
	sandboxes, errs[4] = meter.RegisterCallback(leaveOutOnError(g.observeSandboxes), g.sandboxes)
	pools, errs[5] = meter.RegisterCallback(leaveOutOnError(g.observePools), g.cpu, g.memory, g.storage)
	stop = func() error {
		var errs []error
		for _, registration := range []metric.Registration{sandboxes, pools} {
			if registration != nil {
				errs = append(errs, registration.Unregister())
			}
		}
		return errors.Join(errs...)
	}
	if err := errors.Join(errs[:]...); err != nil {
		return nil, errors.Join(fmt.Errorf("register the database gauges: %w", err), stop())
	}
	return stop, nil
}

// leaveOutOnError reports a callback's failed read and answers the SDK nil.
// The SDK's periodic reader exports nothing at all, of any metric, when a
// callback answers an error, so a database that is down would take the HTTP
// metrics and the database latency with it.
func leaveOutOnError(observe metric.Callback) metric.Callback {
	return func(ctx context.Context, observer metric.Observer) error {
		if err := observe(ctx, observer); err != nil {
			otel.Handle(err)
		}
		return nil
	}
}

// observeSandboxes reports the two state axes as they are stored. How a
// client combines them into one word is model.Sandbox.DisplayState's, and is
// not repeated here.
func (g *databaseGauges) observeSandboxes(ctx context.Context, observer metric.Observer) error {
	ctx, cancel := context.WithTimeout(ctx, gaugeReadTimeout)
	defer cancel()
	counts, err := g.store.CountSandboxesByState(ctx)
	if err != nil {
		return fmt.Errorf("count sandboxes for metrics: %w", err)
	}
	current := make(map[sandboxStates]int64, len(counts))
	for _, count := range counts {
		states := sandboxStates{state: count.State, runtimeState: count.RuntimeState}
		current[states] = count.Count
		g.sandboxStates[states] = struct{}{}
	}
	for states := range g.sandboxStates {
		runtimeState := states.runtimeState
		if runtimeState == "" {
			runtimeState = "unobserved"
		}
		observer.ObserveInt64(g.sandboxes, current[states], metric.WithAttributes(
			attribute.String("state", states.state),
			attribute.String("runtime_state", runtimeState),
		))
	}
	return nil
}

// observePools sums the capacity pools last reported, by whether it can be
// used. A pool whose agent never reported is in none of them.
//
// A pool whose sandboxes are machines of their own reports no CPU or memory,
// which is stored as zero. Where no pool has reported any, the gauge is left
// out rather than exported as none available.
//
// A disk the agent has not measured, as on a pool that never held a sandbox,
// is stored as zero too, but its `disk` condition says unknown. It is left out
// of the storage sum, and a status with only such pools has no storage series:
// its zero would read as a full disk.
func (g *databaseGauges) observePools(ctx context.Context, observer metric.Observer) error {
	ctx, cancel := context.WithTimeout(ctx, gaugeReadTimeout)
	defer cancel()
	pools, err := g.store.ListPoolCapacityReports(ctx)
	if err != nil {
		return fmt.Errorf("read pool capacity for metrics: %w", err)
	}
	now := g.now()
	cpu, memory, storage := map[string]float64{}, map[string]int64{}, map[string]int64{}
	measured, unmeasured := map[string]bool{}, map[string]bool{}
	for i := range pools {
		pool := &pools[i]
		status := poolCapacityStatus(pool, now)
		cpu[status] += pool.AvailableCPUVCPUs
		memory[status] += pool.AvailableMemoryBytes
		g.cpuSeen = g.cpuSeen || pool.AvailableCPUVCPUs > 0
		g.memorySeen = g.memorySeen || pool.AvailableMemoryBytes > 0
		if disk, ok := poolhealth.Find(pool.HealthConditions, poolhealth.TypeDisk); ok && disk.Status == poolhealth.StatusUnknown {
			unmeasured[status] = true
			continue
		}
		storage[status] += pool.AvailableStorageBytes
		measured[status] = true
		g.storageSeen = true
	}
	for _, status := range poolCapacityStatuses {
		attributes := metric.WithAttributes(attribute.String("status", status))
		if g.cpuSeen {
			observer.ObserveFloat64(g.cpu, cpu[status], attributes)
		}
		if g.memorySeen {
			observer.ObserveInt64(g.memory, memory[status], attributes)
		}
		if g.storageSeen && (measured[status] || !unmeasured[status]) {
			observer.ObserveInt64(g.storage, storage[status], attributes)
		}
	}
	return nil
}

// poolCapacityStatus is whether a pool's last reported capacity can be used:
// stale once the report is too old to believe, or is from before the pool
// health checks last began again (Store.BeginPoolHealthChecks), schedulable
// where placement would put a sandbox on the pool, and unavailable otherwise.
func poolCapacityStatus(pool *model.Pool, now time.Time) string {
	switch health := pool.Health(now); {
	case health == model.PoolHealthOffline || health == model.PoolHealthUnknown:
		return poolCapacityStale
	case pool.TakesSandboxes(now):
		return poolCapacitySchedulable
	default:
		return poolCapacityUnavailable
	}
}
