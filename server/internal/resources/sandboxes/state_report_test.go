package sandboxes

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// stateReportFixture builds a project with one pool and two sandboxes on it,
// each converged and observed running.
func stateReportFixture(t *testing.T) (context.Context, *Service, *store.Store) {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	appStore := store.New(db.Write, db.Read)
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("create reconcile engine: %v", err)
	}
	project := &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"}
	if err := db.Write.WithContext(ctx).Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: project.ID, Type: "test", Name: "Test"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	pool := &model.Pool{ID: "pool-1", ProjectID: project.ID, PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID}}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	for _, id := range []string{"sandbox-1", "sandbox-2"} {
		sandbox := &model.Sandbox{
			ID: id, ProjectID: project.ID, CreatedByUserID: "user-1", Name: id, PoolID: pool.ID,
			ResourceLifecycle: model.ResourceLifecycle{
				DesiredState: model.DesiredStatePresent,
				State:        model.SandboxStateReady,
			},
			RuntimeState: model.SandboxRuntimeStateRunning,
		}
		if err := appStore.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create sandbox %s: %v", id, err)
		}
	}
	return ctx, NewService(appStore, nil, "user-1", engine), appStore
}

func loadSandbox(ctx context.Context, t *testing.T, st *store.Store, id string) *model.Sandbox {
	t.Helper()
	sandbox, err := st.GetSandbox(ctx, "project-1", id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return sandbox
}

func runtimeStateOf(ctx context.Context, t *testing.T, st *store.Store, id string) string {
	t.Helper()
	return loadSandbox(ctx, t, st, id).RuntimeState
}

func stateOf(ctx context.Context, t *testing.T, st *store.Store, id string) string {
	t.Helper()
	return loadSandbox(ctx, t, st, id).State
}

// A delta says nothing about the sandboxes it does not mention.
func TestStateReportDeltaTouchesOnlyReportedSandboxes(t *testing.T) {
	ctx, service, st := stateReportFixture(t)

	err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
	})
	if err != nil {
		t.Fatalf("report states: %v", err)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-1"); got != model.SandboxRuntimeStateStopped {
		t.Fatalf("sandbox-1 runtime state = %q, want stopped", got)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-2"); got != model.SandboxRuntimeStateRunning {
		t.Fatalf("sandbox-2 runtime state = %q, want running: a delta must not touch what it omits", got)
	}
}

// A report moves the runtime axis and nothing else. The existence axis is the
// reconciler's, and an agent has no view of whether a sandbox has converged
// (ADR 0034 §§1–2).
func TestStateReportDoesNotWriteTheExistenceState(t *testing.T) {
	ctx, service, st := stateReportFixture(t)

	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
	}); err != nil {
		t.Fatalf("report states: %v", err)
	}

	if got := stateOf(ctx, t, st, "sandbox-1"); got != model.SandboxStateReady {
		t.Fatalf("sandbox-1 state = %q, want ready: a runtime report must not move the existence axis", got)
	}
}

// The regression this split exists to prevent: a report lands while a slow
// reconcile is in flight, and the reconcile's own write must not carry the
// pre-report value back over it. Before ADR 0034 both facts shared one column,
// so the sandbox was pushed back to `pending` and stayed there until the pool
// agent's next complete sync, up to 60 seconds later.
func TestStateReportSurvivesAConcurrentReconcileWrite(t *testing.T) {
	ctx, service, st := stateReportFixture(t)

	// What a reconcile holds: the sandbox as it looked before the provider call.
	stale := loadSandbox(ctx, t, st, "sandbox-1")
	stale.SetState(model.SandboxStatePending)
	stale.RuntimeState = ""

	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
	}); err != nil {
		t.Fatalf("report states: %v", err)
	}

	// The reconcile finishes and saves what it was holding.
	stale.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, stale); err != nil {
		t.Fatalf("write stale reconcile result: %v", err)
	}

	after := loadSandbox(ctx, t, st, "sandbox-1")
	if after.RuntimeState != model.SandboxRuntimeStateRunning {
		t.Fatalf("runtime state = %q, want running: a reconcile write must not replay a pre-report observation", after.RuntimeState)
	}
	if after.State != model.SandboxStateReady {
		t.Fatalf("state = %q, want ready: the reconciler still owns the existence axis", after.State)
	}
	if watermark := watermarkOf(ctx, t, st, "sandbox-1"); watermark.ReportBoot != "boot-1" || watermark.ReportSeq != 1 {
		t.Fatalf("report watermark = %q/%d, want boot-1/1: a reconcile write must not reset it",
			watermark.ReportBoot, watermark.ReportSeq)
	}
}

// watermarkOf is the last state report the store accepted for a sandbox.
func watermarkOf(ctx context.Context, t *testing.T, st *store.Store, id string) model.SandboxStateWatermark {
	t.Helper()
	reports, err := st.SandboxReports(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return reports[id].State
}

// A complete sync is the level-triggered half: a sandbox it omits has no
// container, which is the case that went unnoticed for 41 hours under the old
// destroy-only reporting.
func TestStateReportCompleteSyncStopsOmittedSandboxes(t *testing.T) {
	ctx, service, st := stateReportFixture(t)

	err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(), Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
	})
	if err != nil {
		t.Fatalf("report states: %v", err)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-1"); got != model.SandboxRuntimeStateRunning {
		t.Fatalf("sandbox-1 runtime state = %q, want running", got)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-2"); got != model.SandboxRuntimeStateStopped {
		t.Fatalf("sandbox-2 runtime state = %q, want stopped: a complete sync reports absence by omission", got)
	}
}

// A sandbox a complete sync names unread is held by the pool, which could not
// read its state: it is not omitted, so its row is left as it is, watermark
// and all, while a sandbox the same sync leaves out is still gone
// (ADR 26-12-05-569 §2). One unreadable machine used to withhold the whole
// sync, so a gone box read running for ever.
func TestStateReportCompleteSyncLeavesUnreadSandboxesAsTheyAre(t *testing.T) {
	ctx, service, st := stateReportFixture(t)

	archived := loadSandbox(ctx, t, st, "sandbox-2")
	archived.DesiredState = model.DesiredStateArchived
	archived.SetState(model.SandboxStateArchived)
	if err := st.UpdateSandbox(ctx, archived); err != nil {
		t.Fatalf("archive sandbox-2: %v", err)
	}
	gone := &model.Sandbox{
		ID: "sandbox-3", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sandbox-3", PoolID: "pool-1",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady},
		RuntimeState:      model.SandboxRuntimeStateRunning,
	}
	if err := st.CreateSandbox(ctx, gone); err != nil {
		t.Fatalf("create sandbox-3: %v", err)
	}

	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(), Complete: true,
		Unread: []string{"sandbox-1", "sandbox-2"},
	}); err != nil {
		t.Fatalf("report states: %v", err)
	}

	unread := loadSandbox(ctx, t, st, "sandbox-1")
	if unread.RuntimeState != model.SandboxRuntimeStateRunning {
		t.Fatalf("unread sandbox-1 runtime state = %q, want running as it was", unread.RuntimeState)
	}
	if watermark := watermarkOf(ctx, t, st, "sandbox-1"); watermark.ReportBoot != "" || watermark.ReportedAt != nil {
		t.Fatalf("unread sandbox-1 watermark = %q at %v, want none written", watermark.ReportBoot, watermark.ReportedAt)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-2"); got != model.SandboxRuntimeStateRunning {
		t.Fatalf("unread archived sandbox-2 runtime state = %q, want running as it was", got)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-3"); got != model.SandboxRuntimeStateStopped {
		t.Fatalf("omitted sandbox-3 runtime state = %q, want stopped: the same sync still reports absence by omission", got)
	}

	// On a delta an unread id changes nothing either.
	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 2, ReportedAt: time.Now().UTC(),
		Unread: []string{"sandbox-1"},
	}); err != nil {
		t.Fatalf("report delta: %v", err)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-1"); got != model.SandboxRuntimeStateRunning {
		t.Fatalf("sandbox-1 runtime state after a delta = %q, want running", got)
	}
}

// An archived sandbox has no container by intent, so every complete sync omits
// it — the same signal a lost container sends. Recording that as `stopped` would
// hand the reconciler drift to repair, and it would rebuild the container the
// archive just removed, putting the sandbox back beyond its retention policy
// (ADR 0022 §5). This is the sharpest edge in the archive change.
func TestStateReportCompleteSyncDoesNotResurrectArchivedSandboxes(t *testing.T) {
	ctx, service, st := stateReportFixture(t)

	archived := loadSandbox(ctx, t, st, "sandbox-2")
	archived.DesiredState = model.DesiredStateArchived
	archived.SetState(model.SandboxStateArchived)
	if err := st.UpdateSandbox(ctx, archived); err != nil {
		t.Fatalf("archive sandbox-2: %v", err)
	}

	// A complete sync listing only the live sandbox: sandbox-2 is absent, which
	// for any other sandbox would mean "your container is gone".
	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(), Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
	}); err != nil {
		t.Fatalf("report states: %v", err)
	}

	current := loadSandbox(ctx, t, st, "sandbox-2")
	if current.State != model.SandboxStateArchived {
		t.Fatalf("sandbox-2 state = %q, want archived: a runtime report must not un-archive a sandbox", current.State)
	}
	if current.DesiredState != model.DesiredStateArchived {
		t.Fatalf("sandbox-2 desired state = %q, want archived", current.DesiredState)
	}
	// Its last observation is stale by construction — reports stopped covering
	// it — so nothing may read it as live.
	if model.SandboxIsLive(current) {
		t.Fatal("archived sandbox reads as live: a stale runtime observation must not outrank the archive")
	}
}

// A delayed delta must not overwrite a newer sync.
func TestStateReportIgnoresOutOfOrderBatches(t *testing.T) {
	ctx, service, st := stateReportFixture(t)
	now := time.Now().UTC()

	newer := store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 5, ReportedAt: now,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
	}
	if err := service.ReportSandboxStates(ctx, newer); err != nil {
		t.Fatalf("report newer: %v", err)
	}

	stale := store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 2, ReportedAt: now.Add(-time.Minute),
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
	}
	if err := service.ReportSandboxStates(ctx, stale); err != nil {
		t.Fatalf("report stale: %v", err)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-1"); got != model.SandboxRuntimeStateStopped {
		t.Fatalf("sandbox-1 runtime state = %q, want stopped: a lower sequence in the same boot is stale", got)
	}
}

// A restarted agent counts from zero again, so its reports must still land.
func TestStateReportAcceptsANewBootRegardlessOfSequence(t *testing.T) {
	ctx, service, st := stateReportFixture(t)
	now := time.Now().UTC()

	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 9, ReportedAt: now,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
	}); err != nil {
		t.Fatalf("report first boot: %v", err)
	}
	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-2", Sequence: 1, ReportedAt: now.Add(time.Second),
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
	}); err != nil {
		t.Fatalf("report second boot: %v", err)
	}
	if got := runtimeStateOf(ctx, t, st, "sandbox-1"); got != model.SandboxRuntimeStateStopped {
		t.Fatalf("sandbox-1 runtime state = %q, want stopped: a new boot's sequence is not comparable to the old one", got)
	}
}

// Reports are observations. They must never be mistaken for intent.
func TestStateReportDoesNotWriteIntent(t *testing.T) {
	ctx, service, st := stateReportFixture(t)
	before := loadSandbox(ctx, t, st, "sandbox-1")

	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
	}); err != nil {
		t.Fatalf("report states: %v", err)
	}

	after := loadSandbox(ctx, t, st, "sandbox-1")
	if after.DesiredState != before.DesiredState {
		t.Fatalf("desired state moved from %q to %q: an observation is not a request", before.DesiredState, after.DesiredState)
	}
	if after.Generation != before.Generation {
		t.Fatalf("generation moved from %d to %d: an observation is not new intent", before.Generation, after.Generation)
	}
}

// A container that is gone is a different fact from a sandbox that is stopped,
// even though both record the same runtime state. Neither is intent: a report
// never bumps a generation, because a generation versions the spec and nobody
// edited it. The rebuild is driven by the dirty mark and the reconciler's
// idempotent ensure.
func TestCompleteSyncNeverBumpsAGeneration(t *testing.T) {
	ctx, service, st := stateReportFixture(t)
	for _, id := range []string{"sandbox-1", "sandbox-2"} {
		sandbox := loadSandbox(ctx, t, st, id)
		sandbox.ObservedGeneration = sandbox.Generation
		if err := st.UpdateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("converge %s: %v", id, err)
		}
	}

	// sandbox-1 is reported stopped; sandbox-2 is omitted, so its container is gone.
	if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(), Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
	}); err != nil {
		t.Fatalf("report states: %v", err)
	}

	for _, id := range []string{"sandbox-1", "sandbox-2"} {
		sandbox := loadSandbox(ctx, t, st, id)
		if !sandbox.Converged() {
			t.Fatalf("%s generations = %d/%d: an observation is not an orchestration event",
				id, sandbox.ObservedGeneration, sandbox.Generation)
		}
		if sandbox.RuntimeState != model.SandboxRuntimeStateStopped {
			t.Fatalf("%s runtime state = %q, want stopped", id, sandbox.RuntimeState)
		}
	}
}

// A sandbox that comes up has its whole proxy record delivered again — its
// sentinel set, and its egress policy and gateways — however it was started:
// the pool holds that record only in its proxy's files, which a start never
// sends, so a record the pool lost would otherwise stay lost until the
// container was rebuilt, and the sandbox would run unrestricted (#314). One
// that goes down has nothing delivered.
func TestStateReportOfASandboxComingUpDeliversItsProxyRecord(t *testing.T) {
	ctx, service, _ := stateReportFixture(t)
	report := func(seq int64, state string) {
		t.Helper()
		if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
			PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: time.Now().UTC(),
			Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: state}},
		}); err != nil {
			t.Fatalf("report states: %v", err)
		}
	}
	deliveries := []string{SentinelsResourceType, SandboxProxyPolicyResourceType}

	report(1, model.SandboxRuntimeStateStopped)
	for _, resourceType := range deliveries {
		if dirty, _ := service.engine.ListDirty(ctx, resourceType); len(dirty) != 0 {
			t.Fatalf("%s deliveries = %v, want none for a sandbox going down", resourceType, dirty)
		}
	}

	report(2, model.SandboxRuntimeStateRunning)
	for _, resourceType := range deliveries {
		dirty, err := service.engine.ListDirty(ctx, resourceType)
		if err != nil {
			t.Fatal(err)
		}
		if len(dirty) != 1 || dirty[0].ResourceID != SandboxDirtyID("project-1", "sandbox-1") {
			t.Fatalf("%s deliveries = %v, want sandbox-1's, which came up", resourceType, dirty)
		}
	}
}

// What a pool made a box from is recorded from the observation that says
// it, kept by one that does not — an older agent, or a power operation's
// own report — and replaced when the box is made again from something else
// (ADR 26-11-17-316 §5). A reconcile's save never carries it back.
func TestStateReportRecordsWhatABoxStartedFrom(t *testing.T) {
	ctx, service, st := stateReportFixture(t)
	report := func(seq int64, from string) {
		t.Helper()
		var startedFrom model.RawJSON
		if from != "" {
			startedFrom = model.RawJSON(from)
		}
		if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
			PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: time.Now().UTC(),
			Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning, StartedFrom: startedFrom}},
		}); err != nil {
			t.Fatalf("report states: %v", err)
		}
	}
	report(1, `{"from":"snapshot","snapshot":"k1"}`)
	if got := string(loadSandbox(ctx, t, st, "sandbox-1").StartedFrom); got != `{"from":"snapshot","snapshot":"k1"}` {
		t.Fatalf("started from %s, want the snapshot reported", got)
	}
	report(2, "")
	if got := string(loadSandbox(ctx, t, st, "sandbox-1").StartedFrom); got != `{"from":"snapshot","snapshot":"k1"}` {
		t.Fatalf("an observation that said nothing left %s, want the snapshot kept", got)
	}
	sandbox := loadSandbox(ctx, t, st, "sandbox-1")
	sandbox.StartedFrom = nil
	if err := st.UpdateSandbox(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	if got := string(loadSandbox(ctx, t, st, "sandbox-1").StartedFrom); got == "" {
		t.Fatal("a save of the row cleared what the pool reported")
	}
	report(3, `{"from":"base"}`)
	if got := string(loadSandbox(ctx, t, st, "sandbox-1").StartedFrom); got != `{"from":"base"}` {
		t.Fatalf("a box made again from the base reads %s", got)
	}
	if got := loadSandbox(ctx, t, st, "sandbox-2").StartedFrom; got != nil {
		t.Errorf("sandbox-2, never reported on, started from %s", got)
	}
}

// A box built before save-back was removed whose runtime is reported gone is
// marked for its reconcile as any other box is, whether it is meant to exist
// or is being deleted: the report changes no pin, and ensure is what keeps
// its rebuild off its older agent (ADR 26-12-18-506 §6).
func TestAMissingRuntimeOfABoxBuiltBeforeSaveBackRemovalIsReconciled(t *testing.T) {
	for _, desired := range []string{model.DesiredStatePresent, model.DesiredStateDeleted} {
		t.Run(desired, func(t *testing.T) {
			ctx, service, st := stateReportFixture(t)
			box := loadSandbox(ctx, t, st, "sandbox-2")
			box.DesiredState = desired
			box.AgentBundle, box.AgentBundleDigest = agentRef, agentOld
			if err := st.UpdateSandbox(ctx, box); err != nil {
				t.Fatal(err)
			}
			// Stopped before its container went, so the sync reports it
			// missing rather than stopping. Only reports write the runtime
			// state, so SQL does here.
			if err := st.Transaction(ctx, func(_ *store.Store, db *gorm.DB) error {
				return db.Exec("UPDATE sandboxes SET runtime_state = ? WHERE id = ?", model.SandboxRuntimeStateStopped, "sandbox-2").Error
			}); err != nil {
				t.Fatal(err)
			}
			if err := service.ReportSandboxStates(ctx, store.SandboxStateReportBatch{
				PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(), Complete: true,
				Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
			}); err != nil {
				t.Fatalf("report states: %v", err)
			}
			dirty, err := service.engine.ListDirty(ctx, SandboxResourceType)
			if err != nil {
				t.Fatal(err)
			}
			if len(dirty) != 1 || dirty[0].ResourceID != SandboxDirtyID("project-1", "sandbox-2") {
				t.Fatalf("sandbox reconciles = %v, want sandbox-2's", dirty)
			}
			if got := loadSandbox(ctx, t, st, "sandbox-2").AgentBundleDigest; got != agentOld {
				t.Fatalf("agent = %q, want it left to the reconcile", got)
			}
		})
	}
}
