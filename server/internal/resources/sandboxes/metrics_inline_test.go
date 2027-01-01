package sandboxes

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/metrictest"
	"github.com/discobox-ai/discobox/server/internal/model"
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

// A client that leaves during its repair ends the run, which says nothing of
// the sandbox: the mark is kept, and the engine runs it again. A failure that
// was recorded on the sandbox before the client left is settled, and still
// counts.
func TestARepairWhoseClientLeavesIsCountedOnlyIfItsFailureWasRecorded(t *testing.T) {
	const failures = "discobox.reconcile.failures"
	setup := func(t *testing.T) (*metrictest.Reader, *Service, *containerProvider, *gorm.DB) {
		metrics := metrictest.Install(t)
		service, provider, db := useFixture(t)
		if err := service.engine.Stop(useContext(t)); err != nil {
			t.Fatal(err)
		}
		return metrics, service, provider, db
	}

	t.Run("left during the create", func(t *testing.T) {
		metrics, service, provider, db := setup(t)
		ctx, leave := context.WithCancel(useContext(t))
		defer leave()
		provider.onCreate.Store(&leave)
		provider.createErr.Store(&context.Canceled)

		if _, err := service.RepairSandbox(ctx, "project-1", "sb-1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("repair error = %v, want context canceled", err)
		}
		if got := metrics.Collect(t, failures); len(got) != 0 {
			t.Fatalf("counted %v, want nothing", got)
		}
		if storedSandbox(t, service).Converged() {
			t.Fatal("the repair is settled, want it left for the engine")
		}
		var marks int64
		if err := db.Table("reconcile_dirty").Where("resource_type = ? AND resource_id = ?",
			SandboxResourceType, SandboxDirtyID("project-1", "sb-1")).Count(&marks).Error; err != nil {
			t.Fatal(err)
		}
		if marks != 1 {
			t.Fatalf("sandbox has %d marks, want the repair's", marks)
		}
	})

	t.Run("left once another run had recorded its own failure", func(t *testing.T) {
		metrics, service, provider, db := setup(t)
		ctx, leave := context.WithCancel(useContext(t))
		defer leave()
		// The engine reconciles the same repair beside the request, and its
		// create fails first. It counts that failure itself.
		var settleThenLeave context.CancelFunc = func() {
			if err := db.Exec("UPDATE sandboxes SET state = ?, error_message = ?, observed_generation = generation WHERE id = ?",
				model.SandboxStateFailed, "refused in the engine's run", "sb-1").Error; err != nil {
				t.Error(err)
			}
			leave()
		}
		provider.onCreate.Store(&settleThenLeave)
		provider.createErr.Store(&context.Canceled)

		if _, err := service.RepairSandbox(ctx, "project-1", "sb-1"); err == nil {
			t.Fatal("repair whose client left succeeded")
		}
		if got := metrics.Collect(t, failures); len(got) != 0 {
			t.Fatalf("counted %v, want nothing", got)
		}
	})

	t.Run("left once the failure was recorded", func(t *testing.T) {
		metrics, service, provider, db := setup(t)
		ctx, leave := context.WithCancel(useContext(t))
		defer leave()
		refused := errors.New("sb-1 was refused")
		provider.createErr.Store(&refused)
		// The client leaves at the first query after the write that recorded
		// the failure has committed. A query inside that write is too early.
		if err := db.Callback().Query().Before("gorm:query").Register("test:leave", func(tx *gorm.DB) {
			if _, inWrite := tx.Statement.ConnPool.(gorm.TxCommitter); inWrite || ctx.Err() != nil {
				return
			}
			var recorded int64
			if err := db.Raw("SELECT count(*) FROM sandboxes WHERE id = ? AND error_message = ? AND observed_generation = generation",
				"sb-1", refused.Error()).Row().Scan(&recorded); err != nil {
				t.Error(err)
			}
			if recorded > 0 {
				leave()
			}
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := service.RepairSandbox(ctx, "project-1", "sb-1"); err == nil || ctx.Err() == nil {
			t.Fatalf("repair error = %v, request error = %v, want both", err, ctx.Err())
		}
		want := map[string]float64{"error.type=other,kind=sandbox": 1}
		if got := metrics.Collect(t, failures); !maps.Equal(got, want) {
			t.Fatalf("counted %v, want %v", got, want)
		}
	})
}

// A sandbox can wait for its source more than once. Only its first create is
// provisioning, whatever took it back to waiting.
func TestASandboxThatWaitsForItsSourceAgainIsNotProvisionedAgain(t *testing.T) {
	const duration = "discobox.sandbox.provision.duration"
	timeOut := func(w *waitingSandbox) {
		// The deadline counts from when the state last changed.
		w.save(func(sb *model.Sandbox) { sb.StateChangedAt = time.Now().Add(-sourcePushTimeout - time.Second) })
		w.reconcile(model.SandboxStateFailed)
	}
	for _, tc := range []struct {
		name  string
		again func(t *testing.T, w *waitingSandbox)
		want  map[string]float64
	}{
		{name: "delivered the first time", again: func(*testing.T, *waitingSandbox) {}, want: map[string]float64{"outcome=ready": 1}},
		{name: "timed out twice and repaired", want: map[string]float64{"outcome=failed": 1}, again: func(_ *testing.T, w *waitingSandbox) {
			for range 2 {
				timeOut(w)
				w.intend(model.DesiredStatePresent, func(sb *model.Sandbox) { sb.RepairGeneration = sb.Generation })
				w.reconcile(model.SandboxStateAwaitingSource)
			}
		}},
		{name: "archived and unarchived", want: map[string]float64{}, again: func(t *testing.T, w *waitingSandbox) {
			if _, err := w.service.DeleteSandbox(w.ctx, "project-1", "sb-2"); err != nil {
				t.Fatal(err)
			}
			w.reconcile(model.SandboxStateArchived)
			if err := w.service.UnarchiveSandbox(w.ctx, "project-1", "sb-2"); err != nil {
				t.Fatal(err)
			}
			w.reconcile(model.SandboxStateAwaitingSource)
		}},
		// A server from before the mark settled the failure without it.
		{name: "failed on an older server and repaired", want: map[string]float64{}, again: func(_ *testing.T, w *waitingSandbox) {
			w.save(func(sb *model.Sandbox) { sb.State = model.SandboxStateFailed })
			w.intend(model.DesiredStatePresent, func(sb *model.Sandbox) { sb.RepairGeneration = sb.Generation })
			w.reconcile(model.SandboxStateAwaitingSource)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics := metrictest.Install(t)
			w := newWaitingSandbox(t)
			tc.again(t, w)
			w.save(func(sb *model.Sandbox) { sb.SourceDeliveredAt = new(time.Now()) })
			w.reconcile(model.SandboxStateReady)
			if got := metrics.Collect(t, duration); !maps.Equal(got, tc.want) {
				t.Fatalf("recorded %v, want %v", got, tc.want)
			}
		})
	}
}

// waitingSandbox is sb-2, created and waiting for its client to deliver its
// source. The engine is stopped, so only the test reconciles it.
type waitingSandbox struct {
	t       *testing.T
	ctx     context.Context
	service *Service
}

func newWaitingSandbox(t *testing.T) *waitingSandbox {
	t.Helper()
	service, _, _ := useFixture(t)
	w := &waitingSandbox{t: t, ctx: useContext(t), service: service}
	if err := service.engine.Stop(w.ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.store.CreateSandbox(w.ctx, &model.Sandbox{
		ID: "sb-2", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sb-2",
		SandboxManifest: model.SandboxManifest{
			Bundle: codexBundle, BundleDigest: codexBundleV1,
			Source: &model.GitSource{Kind: "git", Delivery: model.GitSourceDeliveryPush},
		},
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1},
	}); err != nil {
		t.Fatal(err)
	}
	w.reconcile(model.SandboxStateAwaitingSource)
	return w
}

func (w *waitingSandbox) load() *model.Sandbox {
	w.t.Helper()
	sb, err := w.service.store.GetSandbox(w.ctx, "project-1", "sb-2")
	if err != nil {
		w.t.Fatal(err)
	}
	return sb
}

func (w *waitingSandbox) save(change func(*model.Sandbox)) {
	w.t.Helper()
	sb := w.load()
	change(sb)
	if err := w.service.store.UpdateSandbox(w.ctx, sb); err != nil {
		w.t.Fatal(err)
	}
}

func (w *waitingSandbox) intend(desiredState string, change func(*model.Sandbox)) {
	w.t.Helper()
	if _, err := w.service.recordSandboxIntent(w.ctx, "project-1", "sb-2", desiredState, true, "", change); err != nil {
		w.t.Fatal(err)
	}
}

func (w *waitingSandbox) reconcile(state string) {
	w.t.Helper()
	if _, err := w.service.NewSandboxReconciler().Reconcile(w.ctx, SandboxDirtyID("project-1", "sb-2")); err != nil {
		w.t.Fatal(err)
	}
	if sb := w.load(); sb.State != state {
		w.t.Fatalf("state = %q, want %q (%v)", sb.State, state, sb.ErrorMessage)
	}
}
