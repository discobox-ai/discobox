package sandboxes

import (
	"errors"
	"maps"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/metrictest"
)

// A repair runs its sandbox's reconcile in the request. One that settles
// failed there leaves the engine no failed run to count, so the request
// counts it.
func TestAFailedRepairIsCountedByItsRequest(t *testing.T) {
	metrics := metrictest.Install(t)
	service, provider, _ := useFixture(t)
	ctx := useContext(t)
	// Stopped, so that no run but the request's is made.
	if err := service.engine.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("sb-1 was refused")
	provider.createErr.Store(&refused)

	if _, err := service.RepairSandbox(ctx, "project-1", "sb-1"); err == nil {
		t.Fatal("repair whose create was refused succeeded")
	}
	want := map[string]float64{"error.type=other,kind=sandbox": 1}
	if got := metrics.Collect(t, "discobox.reconcile.failures"); !maps.Equal(got, want) {
		t.Fatalf("failures = %v, want %v", got, want)
	}
}
