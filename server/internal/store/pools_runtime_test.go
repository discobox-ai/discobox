package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestPoolRegisterStatusAndSchedulableGate(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	enrolled, err := s.EnrollPool(ctx, "pool-1", "public")
	if err != nil {
		t.Fatalf("enroll pool: %v", err)
	}
	// Enrollment records the key its maker read from the box, and nothing
	// else: the pool is registered by its own first heartbeat, health
	// arrives on that heartbeat, and State/ObservedGeneration are the
	// reconciler's to write.
	if enrolled.PublicKey != "public" || enrolled.RegisteredAt != nil || enrolled.LastSeenAt != nil {
		t.Fatalf("enrolled pool = %#v", enrolled)
	}
	if enrolled.Ready || enrolled.Schedulable {
		t.Fatalf("enrollment reported health: %#v", enrolled)
	}
	if enrolled.State == model.PoolStateActive {
		t.Fatal("enrollment wrote the reconciler's state")
	}
	updated, _, err := s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, true, 2, 4<<30, 10<<30, []byte(`{"pressure":"high"}`))
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if updated.PublicKey != "public" || updated.RegisteredAt == nil || updated.LastSeenAt == nil {
		t.Fatalf("first heartbeat did not register the pool: %#v", updated)
	}
	if !updated.Degraded || updated.AvailableCPUVCPUs != 2 || updated.AvailableMemoryBytes != 4<<30 || updated.AvailableStorageBytes != 10<<30 || string(updated.Conditions) == "" {
		t.Fatalf("updated pool = %#v", updated)
	}
	// A ready heartbeat cannot admit work while startup is still preloading.
	if _, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", "pool-1")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("startup admitted work: %v", err)
	}
	updated.SetState(model.PoolStateActive)
	if err := s.UpdatePoolWithGeneration(ctx, updated, updated.Generation); err != nil {
		t.Fatal(err)
	}
	pool, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", "pool-1"))
	if err != nil {
		t.Fatalf("schedulable pool: %v", err)
	}
	if pool.ID != "pool-1" {
		t.Fatalf("schedulable pool = %q, want pool-1", pool.ID)
	}
}

// TestUpdatePoolStatusLeavesReconcilerVerdictAlone pins the ownership split: a
// heartbeat reports health, and health alone. Writing State=active whenever
// the agent reported ready would repaint a recorded `offline` every few
// seconds — so a pool whose reconcile kept failing would read as active with a
// stale error hanging off it.
func TestUpdatePoolStatusLeavesReconcilerVerdictAlone(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	pool.RecordFailure(model.PoolStateOffline, "runtime did not converge", "")
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatalf("record failure: %v", err)
	}

	updated, _, err := s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1<<30, 1<<30, nil)
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if !updated.Ready || !updated.Schedulable || updated.LastSeenAt == nil {
		t.Fatalf("heartbeat did not record health: %#v", updated)
	}
	if updated.State != model.PoolStateOffline {
		t.Fatalf("state = %q, want the reconciler's %q to survive the heartbeat", updated.State, model.PoolStateOffline)
	}
	if updated.ErrorMessage == nil {
		t.Fatal("heartbeat dropped the recorded error; only a successful reconcile clears it")
	}
}

// TestSchedulablePoolForSandboxIgnoresCapacity pins that placement is never
// refused for low reported CPU/memory/storage (docs/adr/0029): sandboxes
// share their pool's resources with no per-sandbox reservation, so a pool
// reporting almost no available capacity is still schedulable as long as it
// is ready and schedulable.
func TestSchedulablePoolForSandboxIgnoresCapacity(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	if _, _, err := s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 0, 0, 0, nil); err != nil {
		t.Fatalf("update status: %v", err)
	}

	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	pool.SetState(model.PoolStateActive)
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatal(err)
	}
	if pool, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", "pool-1")); err != nil || pool.ID != "pool-1" {
		t.Fatalf("schedulable pool = %v err=%v, want pool-1", pool, err)
	}
}

func TestSchedulablePoolForSandboxRequiresReadiness(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	// A pool that never reported ready cannot accept placement.
	if _, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", "pool-1")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("schedulable pool error = %v, want ErrNotFound", err)
	}
}

// A fresh heartbeat recovers placement even if the runtime reconciler is still
// blocked and has not refreshed its older offline verdict.
func TestSchedulablePoolForSandboxUsesFreshHealthRatherThanLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	pool.RecordFailure(model.PoolStateOffline, "pool agent has not reported", "")
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1<<30, 1<<30, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", "pool-1")); err != nil {
		t.Fatalf("fresh heartbeat did not recover placement: %v", err)
	}
}

func TestPoolStartupInvalidatesHealthAndPreservesIdentity(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	pool, err = s.EnrollPool(ctx, pool.ID, "durable-key")
	if err != nil {
		t.Fatal(err)
	}
	pool.SetState(model.PoolStateActive)
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatal(err)
	}
	reported, _, err := s.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A restart follows the report it invalidates. Windows' clock can return
	// the same instant for both, which reads as a report from after the restart.
	for !time.Now().After(*reported.StatusReportedAt) {
		time.Sleep(time.Millisecond)
	}
	if err := s.BeginPoolHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	pool, err = s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if pool.Health(time.Now()) != model.PoolHealthUnknown || pool.PublicKey != "durable-key" || pool.RegisteredAt == nil || pool.State != model.PoolStateActive {
		t.Fatalf("restart changed identity/lifecycle or kept health: %+v", pool)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", pool.ID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("startup placement = %v, want wait", err)
	}
	if _, _, err := s.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, false, false, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	// A reconcile holding a pre-heartbeat snapshot must not erase freshness.
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", pool.ID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale reconcile overwrote a negative heartbeat: %v", err)
	}
	if _, _, err := s.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", pool.ID)); err != nil {
		t.Fatalf("fresh heartbeat did not reopen placement: %v", err)
	}
}

func TestPoolGenerationOptions(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	pool, err := s.GetPoolByID(ctx, "pool-1", store.WithPoolGeneration(0))
	if err != nil {
		t.Fatalf("get matching generation: %v", err)
	}
	if _, err := s.GetPoolByID(ctx, "pool-1", store.WithPoolGeneration(pool.Generation+1)); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatalf("get stale generation error = %v, want ErrGenerationConflict", err)
	}

	pool.Name = "pool-renamed"
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatalf("update matching generation: %v", err)
	}
	pool.Name = "pool-stale"
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation+1); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatalf("update stale generation error = %v, want ErrGenerationConflict", err)
	}
}

func sandboxForClaim(projectID, poolID string) *model.Sandbox {
	return &model.Sandbox{
		ProjectID: projectID,
		PoolID:    poolID,
		Platform:  platform.Pool(),
	}
}

func TestSchedulablePoolKeepsPreloadGateDespiteFreshHeartbeat(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	if _, _, err := s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	pool.SetState(model.PoolStateRegistering)
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, sandboxForClaim("project-1", "pool-1")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("placement during preload = %v, want ErrNotFound", err)
	}
}

// A pool hosts the one platform its agent declares, at registration and on
// every heartbeat, and placement refuses a sandbox of any other — as a
// mismatch naming both, not as a pool that is merely not ready yet, which a
// caller would wait on forever (ADR 0145 §1).
func TestSchedulablePoolForSandboxRefusesAnotherPlatform(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	arm := platform.Platform{OS: "linux", Arch: "arm64"}
	registered, _, err := s.UpdatePoolStatus(ctx, "pool-1", arm, platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1<<30, 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if registered.Platform != arm {
		t.Fatalf("registered platform = %q, want %q", registered.Platform, arm)
	}
	// The heartbeat is what a pool from before platforms corrects itself by.
	amd := platform.Platform{OS: "linux", Arch: "amd64"}
	updated, _, err := s.UpdatePoolStatus(ctx, "pool-1", amd, platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1<<30, 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Platform != amd {
		t.Fatalf("reported platform = %q, want %q", updated.Platform, amd)
	}
	updated.SetState(model.PoolStateActive)
	if err := s.UpdatePoolWithGeneration(ctx, updated, updated.Generation); err != nil {
		t.Fatal(err)
	}

	sb := sandboxForClaim("project-1", "pool-1")
	sb.Platform = platform.Platform{OS: "darwin", Arch: "arm64"}
	_, err = s.SchedulablePoolForSandbox(ctx, sb)
	var mismatch *platform.MismatchError
	if !errors.As(err, &mismatch) || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want a platform mismatch", err)
	}
	if mismatch.Sandbox != sb.Platform || mismatch.Pool != amd {
		t.Fatalf("mismatch = %+v", mismatch)
	}
	sb.Platform = amd
	if _, err := s.SchedulablePoolForSandbox(ctx, sb); err != nil {
		t.Fatalf("a sandbox of the pool's own platform: %v", err)
	}
}

// An agent from before platforms declares none and still reports. Its pool
// keeps whatever was recorded for it, and nothing is guessed when nothing was:
// the pool may be any architecture. Placement on such a pool works as it did
// before platforms, settling no sandbox's platform.
func TestAnAgentThatDeclaresNoPlatformIsNotGuessedAt(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	schedulablePool(t, s, "pool-1", platform.Platform{}, platform.OCI)
	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if !pool.Platform.IsZero() {
		t.Fatalf("platform = %q, want none guessed", pool.Platform)
	}
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sbx-1", ProjectID: "project-1", PoolID: "pool-1", Name: "one", CreatedByUserID: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: "sbx-1", ProjectID: "project-1", PoolID: "pool-1"}); err != nil {
		t.Fatalf("placement on an undeclared pool: %v", err)
	}
	if sb, err := s.GetSandbox(ctx, "project-1", "sbx-1"); err != nil || !sb.Platform.IsZero() {
		t.Fatalf("sandbox platform = %v, %v; want none written", sb.Platform, err)
	}

	riscv := platform.Platform{OS: "linux", Arch: "riscv64"}
	if _, _, err := s.UpdatePoolStatus(ctx, "pool-1", riscv, platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	pool, _, err = s.UpdatePoolStatus(ctx, "pool-1", platform.Platform{}, platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pool.Platform != riscv {
		t.Fatalf("platform = %q, want the recorded %q kept", pool.Platform, riscv)
	}
}

// schedulablePool brings a pool to where placement accepts it, hosting hosts
// and running images of kind runs.
func schedulablePool(t *testing.T, s *store.Store, poolID string, hosts platform.Platform, runs platform.ImageKind) {
	t.Helper()
	ctx := context.Background()
	createTestPool(t, s, "project-1", poolID)
	pool, _, err := s.UpdatePoolStatus(ctx, poolID, hosts, runs, store.AgentDeclarations{}, true, true, nil, false, 1, 1<<30, 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool.SetState(model.PoolStateActive)
	if err := s.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatal(err)
	}
}

// A sandbox created while its pool's agent had declared nothing takes the
// pool's platform when it is placed, written to its row. Its harness rules no
// platform out: a harness is a bundle, whose steps select the platform they
// run on (ADR 26-11-01-122).
func TestPlacementSettlesASandboxsPlatform(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	riscv := platform.Platform{OS: "linux", Arch: "riscv64"}
	schedulablePool(t, s, "pool-1", riscv, platform.OCI)
	if err := s.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: "hc-codex", ProjectID: "project-1", Slug: "codex", Name: "codex"}); err != nil {
		t.Fatal(err)
	}
	harnessID := "hc-codex"
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sbx-codex", ProjectID: "project-1", PoolID: "pool-1", Name: "codex", CreatedByUserID: "user-1",
		SandboxManifest: model.SandboxManifest{HarnessConfigID: &harnessID}}); err != nil {
		t.Fatal(err)
	}
	// The stand-in a provider places with carries no platform: the row was
	// written before the pool declared one.
	if _, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: "sbx-codex", ProjectID: "project-1", PoolID: "pool-1"}); err != nil {
		t.Fatalf("a harness on a pool of another platform than this machine's: %v", err)
	}
	if sb, err := s.GetSandbox(ctx, "project-1", "sbx-codex"); err != nil || sb.Platform != riscv {
		t.Fatalf("platform = %v, %v; want the pool's %q recorded", sb.Platform, err, riscv)
	}
}

// An import places its tree before the row exists, with a stand-in that
// carries the archive's platform; one from before platforms carries none and
// lands on its pool rather than being refused as no platform at all.
func TestPlacementOfAStandInFromBeforePlatforms(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	riscv := platform.Platform{OS: "linux", Arch: "riscv64"}
	schedulablePool(t, s, "pool-1", riscv, platform.OCI)
	if _, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: "sbx-new", ProjectID: "project-1", PoolID: "pool-1"}); err != nil {
		t.Fatalf("a stand-in with no platform: %v", err)
	}
	_, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: "sbx-new", ProjectID: "project-1", PoolID: "pool-1", Platform: platform.Pool()})
	var mismatch *platform.MismatchError
	if riscv != platform.Pool() && !errors.As(err, &mismatch) {
		t.Fatalf("err = %v, want a stand-in of another platform refused", err)
	}
}

// Placement writes the platform it settles onto the row, and the reconciler
// then saves the sandbox it loaded before placing it — whose platform is
// still empty. That save must not undo the settlement.
func TestASettledPlatformSurvivesTheReconcilersSave(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	riscv := platform.Platform{OS: "linux", Arch: "riscv64"}
	schedulablePool(t, s, "pool-1", riscv, platform.OCI)
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sbx-1", ProjectID: "project-1", PoolID: "pool-1", Name: "one", CreatedByUserID: "user-1"}); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.GetSandbox(ctx, "project-1", "sbx-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: "sbx-1", ProjectID: "project-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	for _, update := range []func() error{
		func() error { return s.UpdateSandbox(ctx, loaded) },
		func() error { return s.UpdateSandbox(ctx, loaded, store.WithGeneration(loaded.Generation)) },
	} {
		if err := update(); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetSandbox(ctx, "project-1", "sbx-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.Platform != riscv {
			t.Fatalf("platform = %q after the reconciler's save, want the settled %q", got.Platform, riscv)
		}
	}
}

// A pool that has declared no platform places a sandbox that has none, as
// before platforms, but refuses one that has: only an import's tree brings a
// platform onto such a pool, and nothing could check it there.
func TestAnUndeclaredPoolRefusesASandboxWithAPlatform(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	schedulablePool(t, s, "pool-1", platform.Platform{}, platform.OCI)
	_, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: "sbx-import", ProjectID: "project-1", PoolID: "pool-1", Platform: platform.Pool()})
	var mismatch *platform.MismatchError
	if !errors.As(err, &mismatch) || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want a mismatch for a stand-in with a platform", err)
	}
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sbx-row", ProjectID: "project-1", PoolID: "pool-1", Name: "row", CreatedByUserID: "user-1", Platform: platform.Pool()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: "sbx-row", ProjectID: "project-1", PoolID: "pool-1"}); !errors.As(err, &mismatch) {
		t.Fatalf("err = %v, want a mismatch for a row with a platform", err)
	}
}

// A harness names no image kind: a sandbox on it is the kind of box its pool
// runs (ADR 26-10-16-423 §2, ADR 26-11-01-122). The same harness places on a
// boxd pool and on a Docker pool of the same platform.
func TestPlacementTakesThePoolsImageKind(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	schedulablePool(t, s, "docker", platform.Pool(), platform.OCI)
	schedulablePool(t, s, "boxd", platform.Pool(), platform.VM("boxd"))
	if err := s.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: "hc-shell", ProjectID: "project-1", Slug: "shell", Name: "shell"}); err != nil {
		t.Fatal(err)
	}
	for _, pool := range []string{"docker", "boxd"} {
		harnessID := "hc-shell"
		id := "sbx-" + pool
		if err := s.CreateSandbox(ctx, &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: pool, Name: id, CreatedByUserID: "user-1",
			SandboxManifest: model.SandboxManifest{HarnessConfigID: &harnessID}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: pool}); err != nil {
			t.Fatalf("a bundle harness on the %s pool: %v", pool, err)
		}
	}
}

// An agent from before image kinds declares none, and runs OCI images — there
// was no other kind — so OCI is what its pool records, at registration and on
// every report. An agent that declares a kind has it recorded as declared.
func TestAnAgentThatDeclaresNoImageKindRunsOCI(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if !pool.ImageKind.IsZero() {
		t.Fatalf("image kind = %q before the agent reported, want none", pool.ImageKind)
	}
	pool, _, err = s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.ImageKind{}, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pool.ImageKind != platform.OCI {
		t.Fatalf("first report with no kind: image kind = %q, want oci", pool.ImageKind)
	}
	pool, _, err = s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.VM("boxd"), store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pool.ImageKind != platform.VM("boxd") {
		t.Fatalf("reported vm/boxd: image kind = %q", pool.ImageKind)
	}
	pool, _, err = s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.ImageKind{}, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pool.ImageKind != platform.OCI {
		t.Fatalf("reported no kind: image kind = %q, want oci", pool.ImageKind)
	}
}

// A pool that names its sandboxes' OS holds its agent to it (ADR
// 26-11-11-963 §1): a darwin pool whose agent reports linux, or nothing at
// all, keeps its platform and takes no sandbox until the agent declares
// darwin, and an agent that reports linux after it has does not turn it back.
func TestADarwinPoolKeepsItsPlatformWhenItsAgentReportsLinux(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-0")
	if err := s.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "prov-pool-0", SandboxOS: platform.Darwin}}); err != nil {
		t.Fatal(err)
	}
	// The OS is immutable: an update of the pool's settings leaves it.
	pool, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	pool.SandboxOS = platform.Linux
	if err := s.UpdatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if pool, err = s.GetPool(ctx, "project-1", "pool-1"); err != nil || pool.SandboxOS != platform.Darwin {
		t.Fatalf("sandbox OS after an update = %q, %v; want darwin kept", pool.SandboxOS, err)
	}
	report := func(hosts platform.Platform) *model.Pool {
		t.Helper()
		reported, _, err := s.UpdatePoolStatus(ctx, "pool-1", hosts, platform.VM("vz"), store.AgentDeclarations{}, true, true, nil, false, 1, 1<<30, 1<<30, nil)
		if err != nil {
			t.Fatal(err)
		}
		return reported
	}
	placeable := func() error {
		t.Helper()
		_, err := s.SchedulablePoolForSandbox(ctx, &model.Sandbox{ProjectID: "project-1", PoolID: "pool-1"})
		return err
	}

	linux := platform.Platform{OS: platform.Linux, Arch: "arm64"}
	for _, hosts := range []platform.Platform{linux, {}} {
		reported := report(hosts)
		if !reported.Platform.IsZero() || reported.Schedulable {
			t.Fatalf("after a report of %q: platform %q, schedulable %v; want none recorded and not schedulable", hosts, reported.Platform, reported.Schedulable)
		}
	}
	reported := report(linux)
	reported.SetState(model.PoolStateActive)
	if err := s.UpdatePoolWithGeneration(ctx, reported, reported.Generation); err != nil {
		t.Fatal(err)
	}
	if err := placeable(); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("placement on a darwin pool whose agent reports linux = %v, want not schedulable", err)
	}

	darwin := platform.Platform{OS: platform.Darwin, Arch: "arm64"}
	if reported := report(darwin); reported.Platform != darwin || !reported.Schedulable {
		t.Fatalf("after a report of darwin: platform %q, schedulable %v", reported.Platform, reported.Schedulable)
	}
	if err := placeable(); err != nil {
		t.Fatalf("placement once the agent declares darwin: %v", err)
	}

	if reported := report(linux); reported.Platform != darwin || reported.Schedulable {
		t.Fatalf("after linux again: platform %q, schedulable %v; want darwin kept and not schedulable", reported.Platform, reported.Schedulable)
	}
	if err := placeable(); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("placement once the agent reports linux again = %v, want not schedulable", err)
	}
}

// A pool made before pools named their OS still takes what its agent
// declares: the column a migration adds is empty on it.
func TestAPoolThatNamesNoOSTakesItsAgentsPlatform(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	darwin := platform.Platform{OS: platform.Darwin, Arch: "arm64"}
	reported, _, err := s.UpdatePoolStatus(ctx, "pool-1", darwin, platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reported.SandboxOS != "" || reported.Platform != darwin || !reported.Schedulable {
		t.Fatalf("pool = os %q, platform %q, schedulable %v", reported.SandboxOS, reported.Platform, reported.Schedulable)
	}
}

// RecordPoolHost saves what a pool's provider records of its host while the
// reconcile still runs, and nothing else: no generation guards it, and the
// reconciler's verdict, the agent's health and the pool's intent are left as
// they stand.
func TestRecordPoolHostWritesOnlyTheHostsRecord(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	before, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	before.RecordFailure(model.PoolStateOffline, "runtime did not converge", "")
	if err := s.UpdatePoolWithGeneration(ctx, before, before.Generation); err != nil {
		t.Fatal(err)
	}

	credential := &model.PoolHostCredential{Key: model.PoolHostKeySentinel}
	if err := s.RecordPoolHost(ctx, "pool-1", model.RawJSON(`{"instance":"m-1"}`), credential, &model.PoolMachineSize{CPUs: 4}); err != nil {
		t.Fatalf("RecordPoolHost() = %v", err)
	}
	after, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(after.RuntimeState) != `{"instance":"m-1"}` || after.HostCredential == nil || after.HostCredential.Key != model.PoolHostKeySentinel ||
		after.PoolMachineSize == nil || *after.PoolMachineSize != (model.PoolMachineSize{CPUs: 4}) {
		t.Fatalf("pool after RecordPoolHost: runtime state %s, host credential %+v, machine size %+v", after.RuntimeState, after.HostCredential, after.PoolMachineSize)
	}
	if after.State != model.PoolStateOffline || after.ErrorMessage == nil || after.Generation != before.Generation || after.ObservedGeneration != before.ObservedGeneration {
		t.Fatalf("RecordPoolHost wrote more than the host's record: %#v", after)
	}
	// New intent written from a copy read before the save leaves the host's
	// record as saved: the generation guard passes, since the save bumps
	// nothing, so only leaving the columns out keeps it.
	stale := *before
	stale.IncrementGeneration()
	stale.RecordIntent(model.DesiredStateDeleted)
	if err := s.UpdatePoolIntentWithGeneration(ctx, &stale, before.Generation); err != nil {
		t.Fatalf("UpdatePoolIntentWithGeneration() = %v", err)
	}
	after, err = s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if after.Generation != before.Generation+1 || after.DesiredState != model.DesiredStateDeleted {
		t.Fatalf("intent not written: generation %d, desired %q", after.Generation, after.DesiredState)
	}
	if string(after.RuntimeState) != `{"instance":"m-1"}` || after.HostCredential == nil || after.HostCredential.Key != model.PoolHostKeySentinel || after.PoolMachineSize == nil {
		t.Fatalf("intent from a stale copy put back the host's record: runtime state %s, host credential %+v, machine size %+v", after.RuntimeState, after.HostCredential, after.PoolMachineSize)
	}
	if err := s.RecordPoolHost(ctx, "pool-gone", model.RawJSON(`{}`), nil, nil); err != nil {
		t.Fatalf("RecordPoolHost() on a pool that is gone = %v, want it left gone", err)
	}
}

// An agent's health conditions (ADR 26-11-26-003 §3) are kept as reported,
// each with its own status and message, and each report replaces them.
func TestPoolStatusKeepsTheAgentsHealthConditions(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	if _, err := s.EnrollPool(ctx, "pool-1", "public"); err != nil {
		t.Fatalf("enroll pool: %v", err)
	}
	since := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	held := []poolhealth.Condition{
		{Type: poolhealth.TypeHost, Status: poolhealth.StatusOK},
		{Type: poolhealth.TypeDisk, Status: poolhealth.StatusLow, Message: "the pool's disk is nearly full", Since: &since},
	}
	if _, _, err := s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, false, held, false, 1, 1, 1, nil); err != nil {
		t.Fatalf("update status: %v", err)
	}
	got, err := s.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	disk, ok := poolhealth.Find(got.HealthConditions, poolhealth.TypeDisk)
	if got.Schedulable || len(got.HealthConditions) != 2 || !ok || disk.Status != poolhealth.StatusLow ||
		disk.Message != "the pool's disk is nearly full" || disk.Since == nil || !disk.Since.Equal(since) {
		t.Fatalf("held pool = schedulable %t, conditions %#v, want both conditions read back as reported", got.Schedulable, got.HealthConditions)
	}
	freed := []poolhealth.Condition{{Type: poolhealth.TypeHost, Status: poolhealth.StatusOK}, {Type: poolhealth.TypeDisk, Status: poolhealth.StatusOK}}
	got, _, err = s.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, freed, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if len(poolhealth.Unhealthy(got.HealthConditions)) != 0 || !got.Schedulable {
		t.Fatalf("pool after space was freed = schedulable %t, conditions %#v, want every condition ok", got.Schedulable, got.HealthConditions)
	}
}
