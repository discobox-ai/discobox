package poolagent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

type recordingStatusClient struct {
	mu      sync.Mutex
	calls   []StatusRequest
	err     error
	changed chan struct{}
}

func newRecordingStatusClient() *recordingStatusClient {
	return &recordingStatusClient{changed: make(chan struct{}, 64)}
}

func (c *recordingStatusClient) UpdatePoolStatus(_ context.Context, req StatusRequest) error {
	c.mu.Lock()
	c.calls = append(c.calls, req)
	err := c.err
	c.mu.Unlock()
	select {
	case c.changed <- struct{}{}:
	default:
	}
	return err
}

func (c *recordingStatusClient) setErr(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
}

func (c *recordingStatusClient) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// waitForCalls blocks until the client has recorded at least want reports.
func (c *recordingStatusClient) waitForCalls(t *testing.T, want int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for c.count() < want {
		select {
		case <-c.changed:
		case <-deadline:
			t.Fatalf("recorded %d status reports, want at least %d", c.count(), want)
		}
	}
}

func testReporterArgs() (Bootstrap, *Identity, *slog.Logger) {
	bootstrap := Bootstrap{
		ProjectID:       "project-1",
		PoolID:          "pool-1",
		ControlPlaneURL: "http://control-plane.invalid",
	}
	return bootstrap, &Identity{}, slog.New(slog.DiscardHandler)
}

// The control plane clears the agent-reported ready flag on its own whenever a
// reconcile fails, and never sets it back. A boot-only report therefore left
// the pool unschedulable until the agent restarted, so the report has to
// repeat for as long as the agent runs.
func TestStatusReporterKeepsReporting(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), time.Millisecond); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}

	client.waitForCalls(t, 3)

	client.mu.Lock()
	defer client.mu.Unlock()
	for i, call := range client.calls {
		if !call.Ready || !call.Schedulable || call.Degraded {
			t.Fatalf("report %d = ready %t schedulable %t degraded %t, want a ready and schedulable pool",
				i, call.Ready, call.Schedulable, call.Degraded)
		}
		if call.ProjectID != "project-1" || call.PoolID != "pool-1" {
			t.Fatalf("report %d addressed project %q pool %q", i, call.ProjectID, call.PoolID)
		}
	}
}

// Only the report sent at start is marked first: a server upgrading the pool
// counts it as a restarted agent's, while a heartbeat could be the old
// agent's, sent as it stops (ADR 26-11-15-602 §2).
func TestStatusReporterMarksOnlyItsFirstReport(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), time.Millisecond); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}

	client.waitForCalls(t, 3)

	client.mu.Lock()
	defer client.mu.Unlock()
	for i, call := range client.calls {
		if call.FirstReport != (i == 0) {
			t.Fatalf("report %d marked first %t, want only report 0 marked", i, call.FirstReport)
		}
	}
}

// The first report gates the agent's boot: a pool that cannot mark itself ready
// must fail loudly rather than serve while the control plane believes it is
// unschedulable.
func TestStatusReporterFailsBootOnFirstReportError(t *testing.T) {
	client := newRecordingStatusClient()
	client.setErr(errors.New("control plane rejected status"))
	bootstrap, identity, logger := testReporterArgs()

	err := startStatusReporter(t.Context(), logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), time.Millisecond)
	if err == nil {
		t.Fatal("start status reporter succeeded, want the boot report's error")
	}
	if client.count() != 1 {
		t.Fatalf("recorded %d reports, want exactly the failed boot report", client.count())
	}
}

// A failed beat is transient: the next tick re-reports. That retry is what
// recovers a pool whose readiness was cleared while the control plane was down.
func TestStatusReporterRetriesAfterFailedReport(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), time.Millisecond); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}

	client.setErr(errors.New("control plane is down"))
	client.waitForCalls(t, 3)
	client.setErr(nil)

	recovered := client.count()
	client.waitForCalls(t, recovered+2)
}

// Canceling the agent's context stops the heartbeat rather than leaking a
// goroutine that reports for a pool that is shutting down.
func TestStatusReporterStopsOnContextCancel(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()

	ctx, cancel := context.WithCancel(t.Context())
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), time.Millisecond); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 2)
	cancel()

	// Let any in-flight tick land, then confirm the count has settled.
	time.Sleep(50 * time.Millisecond)
	settled := client.count()
	time.Sleep(50 * time.Millisecond)
	if got := client.count(); got != settled {
		t.Fatalf("recorded %d reports after cancel, want the count to stop at %d", got, settled)
	}
}

// A machine pool runs its driver's images, and its capacity is its driver's:
// none of the pool machine's own CPU and memory is reported, and the runtime
// condition names the driver, its limits — the machine limit the server read
// at the driver's Check among them (ADR 26-11-15-831 §3) — and how its
// sandboxes reach it (ADR 26-10-23-551 §3). It schedules: a driver that
// cannot fence a sandbox's machine to its pool never gets this far (ADR
// 26-10-29-481 §4).
func TestStatusReporterReportsAMachinePoolsDriver(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()
	bootstrap.Runtime, bootstrap.Driver = RuntimeMachine, "boxd"
	status := machinePoolStatus("boxd", machine.Capabilities{Bare: machine.BareStrip, Networks: true, Egress: []machine.EgressFence{machine.EgressAllow}, Commit: true, MaxRunning: map[machine.OS]int{machine.Linux: 4}}, sandboxruntime.FencedOnNetwork, hopDirect, 7)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, status, time.Millisecond); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 1)

	client.mu.Lock()
	defer client.mu.Unlock()
	call := client.calls[0]
	if !call.Ready || !call.Schedulable {
		t.Fatalf("report = ready %t schedulable %t, want a ready pool that schedules", call.Ready, call.Schedulable)
	}
	if call.ImageKind != platform.VM("boxd") {
		t.Fatalf("image kind = %v, want %v", call.ImageKind, platform.VM("boxd"))
	}
	if call.AvailableCPUVCPUs != 0 || call.AvailableMemoryBytes != 0 {
		t.Fatalf("capacity = %v vCPUs, %d bytes, want none of the pool machine's own", call.AvailableCPUVCPUs, call.AvailableMemoryBytes)
	}
	conditions, ok := call.Conditions.(map[string]any)
	if !ok {
		t.Fatalf("conditions = %#v, want a map", call.Conditions)
	}
	runtime, ok := conditions["runtime"].(map[string]any)
	if !ok || runtime["kind"] != "machine" || runtime["driver"] != "boxd" || runtime["status"] != "ready" || runtime["fencing"] != "network" || runtime["egress"] != true || runtime["commit"] != true || runtime["hop"] != hopDirect {
		t.Fatalf("runtime condition = %#v, want the machine runtime on boxd, ready, fencing on networks and to a list, committing, reached directly", conditions["runtime"])
	}
	if runtime["maxMachines"] != 7 {
		t.Fatalf("runtime condition's maxMachines = %#v, want the driver's limit, 7", runtime["maxMachines"])
	}
}

// A driver that reports no machine limit, or a server that could not read
// one, leaves maxMachines out of the runtime condition, not zero.
func TestMachinePoolStatusOmitsAnUnreportedMachineLimit(t *testing.T) {
	status := machinePoolStatus("boxd", machine.Capabilities{}, sandboxruntime.FencedOnNetwork, hopDirect, 0)
	if value, ok := status.runtime["maxMachines"]; ok {
		t.Fatalf("runtime condition's maxMachines = %#v, want none", value)
	}
}

// The limit the runtime condition reports is the one for the OS the pool
// hosts.
func TestBootstrapHostedMaxMachinesIsTheSandboxOSs(t *testing.T) {
	limits := map[machine.OS]int{machine.Linux: 5, machine.Darwin: 2}
	for _, tc := range []struct {
		sandboxOS string
		limits    map[machine.OS]int
		want      int
	}{
		{platform.Linux, limits, 5},
		{platform.Darwin, limits, 2},
		{platform.Darwin, map[machine.OS]int{machine.Linux: 5}, 0},
		{"", nil, 0},
	} {
		b := Bootstrap{SandboxOS: tc.sandboxOS, MaxMachines: tc.limits}
		if got := b.HostedMaxMachines(); got != tc.want {
			t.Errorf("HostedMaxMachines() with sandbox OS %q and limits %v = %d, want %d", tc.sandboxOS, tc.limits, got, tc.want)
		}
	}
}

// A pool whose sandboxes are handed an edge credential reports what its last
// probe made of it, as the sandboxEdge condition, and no condition before
// there is a verdict (ADR 26-12-01-339 §4).
func TestStatusReporterCarriesTheSandboxEdgeVerdict(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()
	status := machinePoolStatus("archil", machine.Capabilities{}, sandboxruntime.FencedAtEdge, hopEdge, 0)
	status.sandboxEdge = newPoolEdge("7302-pool.edge.example", "https://7302-pool.edge.example/healthz", t.TempDir()+"/none.json")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, status, time.Millisecond); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 1)
	client.mu.Lock()
	first := client.calls[0].Conditions.(map[string]any)
	client.mu.Unlock()
	if edge, ok := first["sandboxEdge"]; ok {
		t.Fatalf("sandboxEdge condition before a verdict = %v, want none", edge)
	}

	expires := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	since := expires.Add(-time.Hour)
	status.sandboxEdge.mu.Lock()
	status.sandboxEdge.verdict = &edgeVerdict{refused: true, expires: expires, since: since, status: "401 Unauthorized"}
	status.sandboxEdge.mu.Unlock()
	reports := client.count()
	client.waitForCalls(t, reports+2)
	client.mu.Lock()
	last := client.calls[len(client.calls)-1].Conditions.(map[string]any)
	client.mu.Unlock()
	edge, _ := last["sandboxEdge"].(map[string]any)
	if edge["status"] != "refused" || edge["expires"] != expires.Format(time.RFC3339Nano) || edge["since"] != since.Format(time.RFC3339Nano) {
		t.Fatalf("sandboxEdge condition = %v, want the refusal of the credential expiring %s", last["sandboxEdge"], expires)
	}
}
