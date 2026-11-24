package sandboxruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"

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
	build := func(ctx context.Context, _ snapshotPlan, _ *snapshotBuild) error {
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
	setWait := func(wait snapshotWait) {
		t.Helper()
		data, err := json.Marshal(wait)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.snapshotWaitPath(key), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	setWait(snapshotWait{Since: now.Add(-snapshotBuildTimeout - time.Second), Last: now})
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
	setWait(snapshotWait{Since: now.Add(-3 * snapshotBuildTimeout), Last: now.Add(-2 * snapshotWaitStale)})
	if _, err := r.awaitSnapshot(plan, build, true); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("after a wait that nobody asked about = %v, want a fresh wait", err)
	}
	// A started build counts from its start, whatever the first answer was.
	setWait(snapshotWait{Since: now.Add(-snapshotBuildTimeout - time.Second), Last: now})
	r.snapshots.mu.Lock()
	r.snapshots.active[key].started = time.Now()
	r.snapshots.mu.Unlock()
	if _, err := r.awaitSnapshot(plan, build, true); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("a build that just started = %v, want pending", err)
	}
	// A pool agent that restarts loses its builds and asks for another, which
	// does not extend a ceiling the first build's start set: the wait is read
	// back from the pool's disk, and a later start is no earlier one.
	setWait(snapshotWait{Since: now.Add(-2 * snapshotBuildTimeout), Started: now.Add(-snapshotBuildTimeout - time.Second), Last: now})
	restarted := testDockerRuntime(&DockerSandboxRuntime{root: r.root, projectID: "proj_1", poolID: "pool_1"})
	restarted.snapshots.active = map[string]*snapshotBuild{key: {started: time.Now()}}
	if reason, err := restarted.awaitSnapshot(plan, build, false); err != nil || !strings.Contains(reason, "not ready within") {
		t.Fatalf("a new build after an agent restart = %q, %v; want the first build's ceiling to stand", reason, err)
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
	r.requestSnapshot(plan, func(ctx context.Context, _ snapshotPlan, _ *snapshotBuild) error {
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

// Unarchiving a restricted box whose plan has no snapshot makes its machine
// from nothing: it is rebuilt in place, never answered as waiting, which would
// leave its policy and bootstrap unstaged.
func TestUnarchivingARestrictedBoxDoesNotWaitForItsSnapshot(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	key := snapshotMachineWithFiles(t, f, "sbx_1")
	req := restrictedCreate(machineSnapshotCreate("sbx_1"))
	if err := r.ArchiveSandbox(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	if err := r.dropSnapshot(ctx, key); err != nil {
		t.Fatal(err)
	}
	sb, err := r.CreateSandbox(ctx, req)
	if err != nil {
		t.Fatalf("unarchive with no snapshot of its plan = %v, want the machine rebuilt", err)
	}
	if sb.Status != StatusRunning {
		t.Fatalf("unarchived sandbox is %s, want running", sb.Status)
	}
}

// A restricted box whose machine is lost (its provider removed it) is made a
// new one from its plan's snapshot, so its create waits for that snapshot
// before anything is staged: the create changes nothing on the pool.
func TestAWaitingCreateOfALostMachineWritesNothing(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	key := snapshotMachineWithFiles(t, f, "sbx_1")
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.dropSnapshot(ctx, key); err != nil {
		t.Fatal(err)
	}
	inst, err := f.owner.Instance(ctx, "sbx-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.owner.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(r.machineRecordPath("sbx_1"))
	if err != nil {
		t.Fatal(err)
	}
	recordBefore, err := assetcache.ReadRecord(r.sandboxRoot("sbx_1"))
	if err != nil {
		t.Fatal(err)
	}
	req := restrictedCreate(machineSnapshotCreate("sbx_1"))
	req.Config.SpecFingerprint = workerclient.NewOptString("spec-2")
	req.Config.Start = workerclient.NewOptBool(false)
	req.Bundles = workerclient.NewOptNilBundlePinArray([]workerapimodel.BundlePin{{Name: "discobox-platform", Digest: "sha256:" + strings.Repeat("c", 64)}})
	if delivery(req).Agent == recordBefore.Agent && len(delivery(req).Bundles) == len(recordBefore.Bundles) && delivery(req).Bundles[0] == recordBefore.Bundles[0] {
		t.Fatal("the test's create pins what the box already is; it proves nothing")
	}
	// Asked first, as the handler does before it pulls anything, and by the
	// create itself: both answer the wait.
	if err := r.AwaitSnapshot(ctx, req); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("AwaitSnapshot = %v, want a pending answer", err)
	}
	if _, err := r.CreateSandbox(ctx, req); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("a create of a restricted box whose machine is lost, with no snapshot = %v, want a pending answer", err)
	}
	// Every start reads its pins from the asset record, so a waiting create
	// that rewrote it would place the new bundles on the old root.
	// The build the waits asked for writes into the test's tree: let it end.
	waitForSnapshotBuilds(t, r)
	if recordAfter, err := assetcache.ReadRecord(r.sandboxRoot("sbx_1")); err != nil || !slices.Equal(recordAfter.Bundles, recordBefore.Bundles) || recordAfter.Agent != recordBefore.Agent {
		t.Fatalf("the waiting create rewrote the box's bundle record: %+v, %v; was %+v", recordAfter, err, recordBefore)
	}
	after, err := os.ReadFile(r.machineRecordPath("sbx_1"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("the waiting create rewrote the machine record: %v\nbefore %s\nafter  %s", err, before, after)
	}
}

// A wait nobody has asked about for a while is reaped by the snapshot sweep;
// one still being asked about is kept.
func TestTheSnapshotSweepReapsStaleWaits(t *testing.T) {
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	now := time.Now()
	r.noteSnapshotWait("fresh", now, time.Time{})
	r.noteSnapshotWait("stale", now.Add(-2*snapshotWaitStale), time.Time{})
	r.sweepSnapshotFailures(now)
	if _, err := os.Stat(r.snapshotWaitPath("fresh")); err != nil {
		t.Errorf("a wait still asked about was reaped: %v", err)
	}
	if _, err := os.Stat(r.snapshotWaitPath("stale")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stale wait was kept: %v", err)
	}
}

// A replaced container that waits for its plan's snapshot leaves the box as it
// found it: the container is kept, and so is the bundle record every start
// reads its pins from.
func TestAWaitingCreateThatWouldReplaceAContainerKeepsItsBundleRecord(t *testing.T) {
	state := withTestRoot(t)
	var mu sync.Mutex
	var removed []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"ctr_old","Labels":{}}]`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/ctr_old/json"):
			_, _ = w.Write([]byte(`{"Id":"ctr_old","Image":"sha256:old","State":{"Status":"exited"},"Config":{"Labels":{"` + sandboxLabelSpec + `":"spec-old"}}}`))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json") && strings.Contains(path, snapshotRepository):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such image"}`))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			_, _ = w.Write([]byte(`{"Id":"sha256:base"}`))
		case r.Method == http.MethodDelete || strings.HasSuffix(path, "/stop"):
			// The failed build removes what it made; the box's container is
			// what must stay.
			if !strings.Contains(path, "discobox-snapshot-") {
				mu.Lock()
				removed = append(removed, r.Method+" "+path)
				mu.Unlock()
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	r := testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox/sandbox-base:x"})

	old := snapshotCreate("sbx_1", "a")
	if err := assetcache.WriteRecord(r.sandboxRoot("sbx_1"), delivery(old)); err != nil {
		t.Fatal(err)
	}
	req := restrictedCreate(snapshotCreate("sbx_1", "c"))
	req.Config.SpecFingerprint = workerclient.NewOptString("spec-new")
	req.ResolvedHarnessConfig = workerclient.NewOptResolvedHarnessConfig(workerclient.ResolvedHarnessConfig{})

	if err := r.AwaitSnapshot(context.Background(), req); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("AwaitSnapshot = %v, want a pending answer", err)
	}
	if _, err := r.CreateSandbox(context.Background(), req); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("CreateSandbox = %v, want a pending answer", err)
	}
	waitForSnapshotBuilds(t, r)
	got, err := assetcache.ReadRecord(r.sandboxRoot("sbx_1"))
	want := delivery(old)
	if err != nil || got.Agent != want.Agent || !slices.Equal(got.Bundles, want.Bundles) {
		t.Fatalf("the waiting create left the bundle record %+v, %v; want %+v", got, err, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) != 0 {
		t.Fatalf("the waiting create tore the container down: %v", removed)
	}
}

// A cache clear cancels the build in progress, so the build asked for next is
// a new one with the whole ceiling, not what the canceled build left of it.
func TestAClearDuringAWaitGivesTheNextBuildTheFullCeiling(t *testing.T) {
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	now := time.Now()
	r.noteSnapshotWait("plan", now.Add(-40*time.Minute), now.Add(-40*time.Minute))
	if err := r.forgetSnapshotHistory(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.snapshotWaitPath("plan")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a clear kept the plan's wait: %v", err)
	}
}

// A create of an existing machine, of the spec it was made from or of a new
// one, does not wait for a snapshot nothing would use: it resumes the machine
// or makes it again in place, on the root it has.
func TestAResumeOfARestrictedMachineDoesNotWaitForItsSnapshot(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	key := snapshotMachineWithFiles(t, f, "sbx_1")
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.dropSnapshot(ctx, key); err != nil {
		t.Fatal(err)
	}
	req := restrictedCreate(machineSnapshotCreate("sbx_1"))
	record, _, err := r.readMachineRecord("sbx_1")
	if err != nil {
		t.Fatal(err)
	}
	req.Config.SpecFingerprint = workerclient.NewOptString(record.SpecFingerprint)
	if err := r.AwaitSnapshot(ctx, req); err != nil {
		t.Fatalf("AwaitSnapshot of a create of the machine's own spec = %v, want none", err)
	}
	if _, err := r.CreateSandbox(ctx, req); errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("a resume of a restricted machine waited for a snapshot: %v", err)
	}
	waitForSnapshotBuilds(t, r)
	if err := r.dropSnapshot(ctx, key); err != nil {
		t.Fatal(err)
	}
	req.Config.SpecFingerprint = workerclient.NewOptString("spec-2")
	if err := r.AwaitSnapshot(ctx, req); err != nil {
		t.Fatalf("AwaitSnapshot of a spec change on an existing machine = %v, want none", err)
	}
	if _, err := r.CreateSandbox(ctx, req); err != nil {
		t.Fatalf("a spec change on a restricted machine with no snapshot = %v, want it rebuilt in place", err)
	}
	if f.driver.upgrades != 0 {
		t.Fatalf("upgrades = %d, want the machine rebuilt on its own root", f.driver.upgrades)
	}
	waitForSnapshotBuilds(t, r)
}
