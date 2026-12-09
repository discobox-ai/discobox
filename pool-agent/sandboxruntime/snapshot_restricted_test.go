package sandboxruntime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
)

// restrictedCreate is a create whose own egress alone restricts it: its
// effective egress denies by default and its provisionEgress does not.
func restrictedCreate(req *workerapimodel.PoolSandboxCreateRequest) *workerapimodel.PoolSandboxCreateRequest {
	req.Egress = workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{DenyByDefault: workerclient.NewOptBool(true)})
	return req
}

func TestOwnRestricted(t *testing.T) {
	deny := workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{DenyByDefault: workerclient.NewOptBool(true)})
	open := workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{})
	for name, tc := range map[string]struct {
		egress, provision workerclient.OptEgressPolicy
		want              bool
	}{
		"only its own level restricts": {deny, open, true},
		"a level above restricts too":  {deny, deny, false},
		"nothing restricts":            {open, open, false},
		"an older server sends none":   {deny, workerclient.OptEgressPolicy{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			req := snapshotCreate("sbx_1", "a")
			req.Egress, req.ProvisionEgress = tc.egress, tc.provision
			if got := ownRestricted(req); got != tc.want {
				t.Fatalf("ownRestricted = %v, want %v", got, tc.want)
			}
		})
	}
	if ownRestricted(nil) {
		t.Fatal("ownRestricted(nil) = true")
	}
}

// A create its own egress restricts, with no snapshot of its plan, waits for
// the build instead of starting from the base; once the build has failed it
// starts from the base and says why. A create nothing restricts but its own
// level is unchanged.
func TestARestrictedCreateWaitsForItsPlansSnapshot(t *testing.T) {
	req := restrictedCreate(snapshotCreate("sbx_1", "a"))
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	plan, err := r.newSnapshotPlan("sha256:base", req)
	if err != nil {
		t.Fatal(err)
	}
	r.client = snapshotDaemon(t, plan.reference(), "sha256:old")

	// A box nothing restricts but its own level is not asked to wait.
	if _, _, reason, err := r.deliveredImage(context.Background(), "sha256:base", snapshotCreate("sbx_2", "a")); err != nil || reason != "" {
		t.Fatalf("an unrestricted create = %q, %v; want it started from the base", reason, err)
	}
	waitForSnapshotBuilds(t, r)
	if err := r.forgetSnapshotFailure(plan.Key()); err != nil {
		t.Fatal(err)
	}

	image, snapshot, _, err := r.deliveredImage(context.Background(), "sha256:base", req)
	var pending *SnapshotPendingError
	if !errors.As(err, &pending) || !errors.Is(err, ErrSnapshotPending) || image != "sha256:base" || snapshot != "" {
		t.Fatalf("a restricted create with no snapshot = %q, %q, %v; want a pending answer", image, snapshot, err)
	}
	waitForSnapshotBuilds(t, r)

	// The daemon cannot build, so the plan failed: the create starts from the
	// base and says why.
	image, snapshot, reason, err := r.deliveredImage(context.Background(), "sha256:base", req)
	if err != nil || image != "sha256:base" || snapshot != "" {
		t.Fatalf("after the build failed = %q, %q, %v; want the base", image, snapshot, err)
	}
	if !strings.Contains(reason, "its own egress restricts it") || !strings.Contains(reason, "build failed") {
		t.Fatalf("reason = %q, want it to say the box is restricted and the build failed", reason)
	}
	if got := startedFromLabels(r.labels("sbx_1", "", "", snapshot, reason)); got == nil || got.Reason != reason {
		t.Fatalf("startedFrom of the container = %+v, want the reason", got)
	}
}

// A restricted create stops waiting a build's own timeout after the build
// started, or after it first waited when no build has started.
func TestARestrictedCreatesWaitHasACeiling(t *testing.T) {
	req := restrictedCreate(snapshotCreate("sbx_1", "a"))
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	plan, err := r.newSnapshotPlan("sha256:base", req)
	if err != nil {
		t.Fatal(err)
	}
	key := plan.Key()
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	build := func(ctx context.Context, _ snapshotPlan) error {
		select {
		case <-hold:
		case <-ctx.Done():
		}
		return ctx.Err()
	}
	// Held, so the build stays queued rather than starting under the test.
	r.snapshots.one.Lock()
	t.Cleanup(r.snapshots.one.Unlock)
	if _, err := r.awaitSnapshot(plan, build, true); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("first answer = %v, want pending", err)
	}
	// The build is queued, not started: the wait counts from the first answer.
	r.snapshots.mu.Lock()
	r.snapshots.waiting[key] = snapshotWait{since: time.Now().Add(-snapshotBuildTimeout - time.Second), last: time.Now()}
	r.snapshots.mu.Unlock()
	reason, err := r.awaitSnapshot(plan, build, true)
	if err != nil || !strings.Contains(reason, "not ready within") {
		t.Fatalf("past the ceiling = %q, %v; want a start from the base", reason, err)
	}
	// Asked again, as a machine pool does where it makes the machine, it
	// reaches the same ceiling rather than starting a wait afresh.
	if reason, err := r.awaitSnapshot(plan, build, true); err != nil || !strings.Contains(reason, "not ready within") {
		t.Fatalf("a second look past the ceiling = %q, %v; want the same fall-back", reason, err)
	}
	// A wait nobody has asked about for a while is over: the next create's
	// ceiling starts afresh, whatever the old one was.
	r.snapshots.mu.Lock()
	r.snapshots.waiting[key] = snapshotWait{since: time.Now().Add(-3 * snapshotBuildTimeout), last: time.Now().Add(-2 * snapshotWaitStale)}
	r.snapshots.mu.Unlock()
	if _, err := r.awaitSnapshot(plan, build, true); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("after a wait that nobody asked about = %v, want a fresh wait", err)
	}
	// A started build counts from its start, whatever the first answer was.
	r.snapshots.mu.Lock()
	r.snapshots.waiting[key] = snapshotWait{since: time.Now().Add(-snapshotBuildTimeout - time.Second), last: time.Now()}
	r.snapshots.active[key].started = time.Now()
	r.snapshots.mu.Unlock()
	if _, err := r.awaitSnapshot(plan, build, true); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("a build that just started = %v, want pending", err)
	}
}

// A build's timeout runs from when it starts, so one queued behind another is
// not cut short by the queue.
func TestABuildsTimeoutRunsFromItsStart(t *testing.T) {
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	plan, err := r.newSnapshotPlan("sha256:base", snapshotCreate("sbx_1", "a"))
	if err != nil {
		t.Fatal(err)
	}
	r.snapshots.one.Lock()
	deadline := make(chan time.Time, 1)
	r.requestSnapshot(plan, func(ctx context.Context, _ snapshotPlan) error {
		at, _ := ctx.Deadline()
		deadline <- at
		return nil
	})
	time.Sleep(1500 * time.Millisecond)
	r.snapshots.one.Unlock()
	if left := time.Until(<-deadline); left < snapshotBuildTimeout-time.Second {
		t.Fatalf("a build queued for 1.5s has %s left, want its whole timeout from its start", left)
	}
	waitForSnapshotBuilds(t, r)
}

// A machine pool's restricted create is not made until its plan's snapshot is
// built, and is then made from it, never fresh.
func TestAMachinePoolMakesARestrictedBoxFromItsPlansSnapshot(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	req := restrictedCreate(machineSnapshotCreate("sbx_1"))
	key := machineSnapshotKey(t, f, req)

	_, err := r.CreateSandbox(ctx, req)
	if !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("a restricted create with no snapshot = %v, want a pending answer", err)
	}
	if _, found, _ := r.readMachineRecord("sbx_1"); found {
		if _, err := r.instance(ctx, "sbx_1"); err == nil {
			t.Fatal("a machine was made for a create that waits")
		}
	}
	waitForSnapshotBuilds(t, r)

	if _, err := r.CreateSandbox(ctx, req); err != nil {
		t.Fatalf("the create once the snapshot is built = %v", err)
	}
	record, _, err := r.readMachineRecord("sbx_1")
	if err != nil || record.Snapshot != key || record.StartedReason != "" {
		t.Fatalf("record = %+v, %v; want it made from the snapshot %s", record, err, key)
	}
}

// A machine pool whose driver does not commit makes a restricted box fresh at
// once, and the box says why.
func TestAMachinePoolThatCannotCommitSaysWhyARestrictedBoxIsFresh(t *testing.T) {
	f := newMachineFixture(t, json.RawMessage(`{"noCommit":true}`))
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, restrictedCreate(machineSnapshotCreate("sbx_1"))); err != nil {
		t.Fatal(err)
	}
	sb, err := r.GetSandbox(ctx, "sbx_1")
	if err != nil {
		t.Fatal(err)
	}
	if sb.StartedFrom == nil || sb.StartedFrom.Snapshot != "" || !strings.Contains(sb.StartedFrom.Reason, "cannot be snapshotted") {
		t.Fatalf("startedFrom = %+v, want the base with the reason", sb.StartedFrom)
	}
}
