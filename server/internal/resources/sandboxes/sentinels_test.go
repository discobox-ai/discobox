package sandboxes

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// sentinelFixture is a placed sandbox holding one injected secret whose
// routes send github.com unjudged.
func sentinelFixture(t *testing.T) (*Service, *recordingProvider, *model.Secret) {
	t.Helper()
	ctx := context.Background()
	svc, rec := newAssignFixture(t)
	st := svc.store
	sec := bearerSecret(t, st, "github", "")
	if _, err := sec.ReplaceRoutes([]model.SecretRoute{{Hosts: []string{"github.com"}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}
	deliver(t, st, "sb-1", sec.ID, "GH_TOKEN", "SENT-1")
	sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sb.ProviderState = []byte(`{"poolId":"pool-1"}`)
	if err := st.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	return svc, rec, sec
}

// A delivery the pool does not take is returned, so the engine retries it,
// and it leaves the sandbox as it was: a pool unreachable for a moment is not
// a failed sandbox. The retry delivers the sentinel with its routes.
func TestSentinelDeliveryRetriesWithoutFailingTheSandbox(t *testing.T) {
	ctx := context.Background()
	svc, rec, _ := sentinelFixture(t)
	rec.updateErrs = []error{errors.New("pool unreachable")}
	r := svc.NewSentinelReconciler()
	id := SandboxDirtyID("project-1", "sb-1")

	if _, err := r.Reconcile(ctx, id); err == nil {
		t.Fatal("Reconcile succeeded with the pool refusing, want its error returned for a retry")
	}
	sb, err := svc.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	if sb.ErrorMessage != nil || sb.State == model.SandboxStateFailed {
		t.Fatalf("sandbox state = %q, error = %v, want it untouched by a failed delivery", sb.State, sb.ErrorMessage)
	}

	if _, err := r.Reconcile(ctx, id); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(rec.updated) != 1 || len(rec.updated[0]) != 1 || rec.updated[0][0] != "SENT-1" {
		t.Fatalf("updated = %v, want the sentinel set delivered on the retry", rec.updated)
	}
	if got := rec.routes[0]["SENT-1"]; len(got) != 1 || len(got[0].Lists) != 1 || len(got[0].Lists[0]) != 1 || !slices.Equal(got[0].Lists[0][0].Hosts, []string{"github.com"}) {
		t.Fatalf("routes = %v, want the secret's routes delivered with it", rec.routes)
	}
}

// Nothing is sent for a sandbox going away: an archive removes its sentinels
// from its pool.
func TestSentinelDeliverySkipsASandboxGoingAway(t *testing.T) {
	ctx := context.Background()
	svc, rec, _ := sentinelFixture(t)
	r := svc.NewSentinelReconciler()
	id := SandboxDirtyID("project-1", "sb-1")
	sb, err := svc.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}

	sb.DesiredState = model.DesiredStateArchived
	if err := svc.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	if result, err := r.Reconcile(ctx, id); err != nil || !result.RequeueAt.IsZero() {
		t.Fatalf("archived: result = %+v, err = %v, want settled", result, err)
	}

	if len(rec.updated) != 0 {
		t.Fatalf("updated = %v, want nothing sent", rec.updated)
	}
}

// A create the pool carried out but whose answer was lost leaves the row with
// no runtime state while the sandbox runs on its pool. Its delivery is still
// sent, to the pool the row names: skipping it on the empty state left a
// rotated or revoked secret never reaching a running sandbox (#2251).
func TestSentinelDeliveryWithoutRuntimeStateIsSentToTheRowsPool(t *testing.T) {
	ctx := context.Background()
	svc, rec, _ := sentinelFixture(t)
	sb, err := svc.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sb.ProviderState = nil
	if err := svc.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.NewSentinelReconciler().Reconcile(ctx, SandboxDirtyID("project-1", "sb-1")); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(rec.updated) != 1 || len(rec.updated[0]) != 1 || rec.updated[0][0] != "SENT-1" {
		t.Fatalf("updated = %v, want the sentinel set sent to the row's pool", rec.updated)
	}
	if len(rec.updateRefs) != 1 || rec.updateRefs[0].PoolID != "pool-1" {
		t.Fatalf("update refs = %+v, want the row's pool named", rec.updateRefs)
	}
}

// A pool that holds no container for the sandbox answers not found, and
// nothing there holds its sentinels: the create that builds one carries them,
// so the delivery settles rather than retrying until the rebuild.
func TestSentinelDeliverySettlesWhenThePoolHasNoContainer(t *testing.T) {
	svc, rec, _ := sentinelFixture(t)
	rec.updateErrs = []error{ErrNotFound}

	result, err := svc.NewSentinelReconciler().Reconcile(context.Background(), SandboxDirtyID("project-1", "sb-1"))
	if err != nil || !result.RequeueAt.IsZero() {
		t.Fatalf("result = %+v, err = %v, want settled", result, err)
	}
}

// A send that carried routes a change has since replaced marks the delivery
// again, so a create that read the routes before the change and landed after
// its delivery cannot leave the pool holding the old ones. One that carried
// the routes as they are marks nothing.
func TestASendThatCarriedStaleRoutesMarksTheDeliveryAgain(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	sec := bearerSecret(t, st, "github", "")
	if _, err := sec.ReplaceRoutes([]model.SecretRoute{{Hosts: []string{"github.com"}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}
	binding := deliver(t, st, "sb-1", sec.ID, "GH_TOKEN", "SENT-1")
	sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	storedBinding, err := st.SecretBindingByExactID(ctx, "project-1", binding.ID)
	if err != nil {
		t.Fatal(err)
	}
	current := map[string][]secretroute.Grant{"SENT-1": {{Lists: [][]secretroute.Route{{{Hosts: []string{"github.com"}}}}, Binding: binding.ID, Revision: storedBinding.RevisionMark()}}}
	stored, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	generations := map[string]string{"SENT-1": stored.ValueGeneration()}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sentSend(t, st, sb, current, generations)); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 0 {
		t.Fatalf("dirty = %v, want nothing for a send that carried the routes as they are", dirty)
	}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sentSend(t, st, sb, nil, generations)); err != nil {
		t.Fatal(err)
	}
	dirty, err := svc.engine.ListDirty(ctx, SentinelsResourceType)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != SandboxDirtyID("project-1", "sb-1") {
		t.Fatalf("dirty = %v, want the sandbox's delivery marked again", dirty)
	}
}

// A send that carried a binding at a revision since written marks the
// delivery again, though its routes and expiry are the same: the grant is
// reported delivered only once the pool holds it at its revision now (ADR
// 26-12-04-514 §2).
func TestASendThatCarriedAnOlderRevisionMarksTheDeliveryAgain(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	sec := bearerSecret(t, st, "github", "")
	binding := deliver(t, st, "sb-1", sec.ID, "GH_TOKEN", "SENT-1")
	sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListSandboxSecrets(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := st.SentinelGrants(ctx, sb, rows, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	generations := map[string]string{"SENT-1": stored.ValueGeneration()}
	time.Sleep(2 * time.Millisecond)
	if err := st.UpdateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sentSend(t, st, sb, sent, generations)); err != nil {
		t.Fatal(err)
	}
	dirty, err := svc.engine.ListDirty(ctx, SentinelsResourceType)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != SandboxDirtyID("project-1", "sb-1") {
		t.Fatalf("dirty = %v, want the sandbox's delivery marked again for the binding's new revision", dirty)
	}
}

// A send that carried a value generation since replaced marks the delivery
// again, as one that carried stale routes does: a save landing while a create
// was on its way would otherwise leave the pool holding the replaced value
// (#1022).
func TestASendThatCarriedAReplacedValueMarksTheDeliveryAgain(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	sec := bearerSecret(t, st, "github", "github.com")
	deliver(t, st, "sb-1", sec.ID, "GH_TOKEN", "SENT-1")
	sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	assignments, err := st.ListSandboxSecrets(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	grants, err := st.SentinelGrants(ctx, sb, assignments, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	sent, err := st.SentinelGenerations(ctx, "project-1", assignments)
	if err != nil {
		t.Fatal(err)
	}
	if sent["SENT-1"] == "" {
		t.Fatalf("generations = %v, want one for the delivered sentinel", sent)
	}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sentSend(t, st, sb, grants, sent)); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 0 {
		t.Fatalf("dirty = %v, want nothing for a send that carried the value as it is", dirty)
	}

	stored, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.EncryptedValue = []byte(`{"token":"sk-replaced"}`)
	if err := st.UpdateSecret(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sentSend(t, st, sb, grants, sent)); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 1 {
		t.Fatalf("dirty = %v, want the delivery marked again for the replaced value", dirty)
	}
}

// An addition reaches the pool as a grant of its own beside its base's, with
// its expiry, under the base's sentinel; once it lapses the next delivery
// holds the sentinel to the base's grant alone (ADR 26-11-03-329 §3).
func TestAnAdditionIsDeliveredAsAGrantOfItsOwn(t *testing.T) {
	ctx := context.Background()
	svc, rec, sec := sentinelFixture(t)
	hour := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	addition := &model.SecretBinding{ProjectID: "project-1", SecretID: sec.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1",
		Use: true, Adds: true, EnvName: "GH_TOKEN", Routes: []model.SecretRoute{{Hosts: []string{"github.com"}, Methods: []string{"POST"}}}, ExpiresAt: &hour}
	if err := svc.store.CreateSecretBinding(ctx, addition, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	r := svc.NewSentinelReconciler()
	id := SandboxDirtyID("project-1", "sb-1")
	if _, err := r.Reconcile(ctx, id); err != nil {
		t.Fatal(err)
	}
	got := rec.routes[len(rec.routes)-1]["SENT-1"]
	if len(got) != 2 || got[0].ExpiresAt != nil || got[1].ExpiresAt == nil || !got[1].ExpiresAt.Equal(hour) ||
		len(got[1].Lists) != 2 || !slices.Equal(got[1].Lists[1][0].Methods, []string{"POST"}) {
		t.Fatalf("grants = %+v, want the base's and the addition's with its expiry", got)
	}

	lapsed := time.Now().UTC().Add(-time.Second)
	addition.ExpiresAt = &lapsed
	if err := svc.store.UpdateSecretBinding(ctx, addition, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := rec.routes[len(rec.routes)-1]["SENT-1"]; len(got) != 1 || got[0].ExpiresAt != nil {
		t.Fatalf("grants = %+v, want the base's alone once the addition lapsed", got)
	}
	if updated := rec.updated[len(rec.updated)-1]; len(updated) != 1 || updated[0] != "SENT-1" {
		t.Fatalf("sentinels = %v, want the same sentinel kept", updated)
	}
}

// sentSend is a send of sb's sentinels as its bindings give it now, but for
// the grants and generations it carried.
func sentSend(t *testing.T, st *store.Store, sb *model.Sandbox, grants map[string][]secretroute.Grant, generations map[string]string) sentinelSend {
	t.Helper()
	send, err := readSentinelSend(context.Background(), st, sb)
	if err != nil {
		t.Fatal(err)
	}
	send.Grants, send.Generations = grants, generations
	return send
}

// A send whose secret environment is no longer what the bindings give marks
// the delivery again, its grants and generations unchanged: a pool takes a
// push while a replacing create is on its way, and the create's older
// environment can land over it (ADR 26-12-10-861).
func TestASendThatCarriedAnOlderSecretEnvironmentMarksTheDeliveryAgain(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	sec := bearerSecret(t, st, "github", "github.com")
	deliver(t, st, "sb-1", sec.ID, "GH_TOKEN", "SENT-1")
	sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := readSentinelSend(ctx, st, sb)
	if err != nil {
		t.Fatal(err)
	}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sent); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 0 {
		t.Fatalf("dirty = %v, want nothing for a send that carried the bindings as they are", dirty)
	}

	sent.SecretEnv = map[string]string{"OLD_NAME": "SENT-1"}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sent); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 1 {
		t.Fatalf("dirty = %v, want the delivery marked again for the changed environment", dirty)
	}
}

// A send whose SSH identities are no longer what the bindings give marks the
// delivery again, as one with an older secret environment does: the pool's
// proxy would otherwise keep authenticating with a key binding that went, or
// never with one added while a create was on its way.
func TestASendThatCarriedOlderSSHIdentitiesMarksTheDeliveryAgain(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	sec := bearerSecret(t, st, "github", "github.com")
	deliver(t, st, "sb-1", sec.ID, "GH_TOKEN", "SENT-1")
	sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := readSentinelSend(ctx, st, sb)
	if err != nil {
		t.Fatal(err)
	}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sent); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 0 {
		t.Fatalf("dirty = %v, want nothing for a send that carried the bindings as they are", dirty)
	}

	sent.SSHIdentities = map[string]sandboxconfig.SSHIdentity{"SENT-OLD": {PublicKey: "ssh-ed25519 AAAAold"}}
	if err := markSentinelsIfStale(ctx, st, svc.engine, sb, sent); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 1 {
		t.Fatalf("dirty = %v, want the delivery marked again for the changed SSH identities", dirty)
	}
}

// A binding that changes while the sentinel reconciler's own push is on its
// way is delivered by a requeue. The delivery is the resource being
// reconciled, so marking it is refused and would fail the run into a backoff.
func TestSentinelDeliveryRequeuesWhenABindingChangesDuringItsPush(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	rec := &recordingProvider{}
	manager := sandbox.NewProviderManager(st)
	manager.RegisterProvider("test", rec)
	manager.SetDefault("test")
	svc.sandboxProviders = manager
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	sec := bearerSecret(t, st, "github", "github.com")
	deliver(t, st, "sb-1", sec.ID, "GH_TOKEN", "SENT-1")
	hour := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	pushes := 0
	var changeErr error
	rec.onUpdate = func() {
		pushes++
		if pushes > 1 {
			return
		}
		changeErr = st.CreateSecretBinding(ctx, &model.SecretBinding{
			ProjectID: "project-1", SecretID: sec.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1",
			Use: true, Adds: true, EnvName: "GH_TOKEN", Routes: []model.SecretRoute{{Hosts: []string{"github.com"}, Methods: []string{"POST"}}}, ExpiresAt: &hour,
		}, store.BindingChange{Actor: "user-1"})
	}
	results := make(chan error, 10)
	r := svc.NewSentinelReconciler()
	if err := svc.engine.Register(SentinelsResourceType, reconcileFunc(func(ctx context.Context, id string) (reconcile.Result, error) {
		result, err := r.Reconcile(ctx, id)
		results <- err
		return result, err
	})); err != nil {
		t.Fatal(err)
	}
	if err := svc.engine.MarkDirty(ctx, SentinelsResourceType, SandboxDirtyID("project-1", "sb-1")); err != nil {
		t.Fatal(err)
	}
	if err := svc.engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.engine.Stop(context.Background()) })

	for run := 1; run <= 2; run++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("reconcile %d = %v, want a requeue for the binding changed during the push", run, err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("reconcile %d never ran, want the changed binding redelivered", run)
		}
	}
	if err := svc.engine.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if changeErr != nil {
		t.Fatal(changeErr)
	}
	if len(rec.routes) != 2 || len(rec.routes[0]["SENT-1"]) != 1 || len(rec.routes[1]["SENT-1"]) != 2 {
		t.Fatalf("delivered grants = %+v, want the base's, then the base's and the addition's", rec.routes)
	}
}

// A delivery reads the primary. With a read replica that has not seen the
// sandbox yet, the set is still sent, once, and is not found stale.
// TestTheCheckAfterASendReadsThePrimary covers the read of the check.
func TestSentinelDeliveryReadsThePrimary(t *testing.T) {
	ctx, svc, st, db := createIntentFixture(t)
	_, _, _, lagging := createIntentFixture(t)
	rec := &recordingProvider{}
	manager := sandbox.NewProviderManager(st)
	manager.RegisterProvider("test", rec)
	manager.SetDefault("test")
	svc.sandboxProviders = manager
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	deliver(t, st, "sb-1", bearerSecret(t, st, "github", "github.com").ID, "GH_TOKEN", "SENT-1")
	svc.store = store.New(db.Write, lagging.Write)

	result, err := svc.NewSentinelReconciler().Reconcile(ctx, SandboxDirtyID("project-1", "sb-1"))
	if err != nil || !result.RequeueAt.IsZero() {
		t.Fatalf("result = %+v, err = %v, want settled", result, err)
	}
	if len(rec.routes) != 1 || len(rec.routes[0]["SENT-1"]) != 1 {
		t.Fatalf("delivered grants = %+v, want one delivery of the sentinel", rec.routes)
	}
}

// The check after a send reads the primary. The read replica here has the
// sandbox but not the binding made during the send, so what was sent still
// matches the replica, and a check that read it would leave the binding
// undelivered.
func TestTheCheckAfterASendReadsThePrimary(t *testing.T) {
	ctx, svc, st, db := createIntentFixture(t)
	_, _, replicaStore, replica := createIntentFixture(t)
	for _, each := range []*store.Store{st, replicaStore} {
		if err := each.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
			t.Fatal(err)
		}
	}
	sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := readSentinelSend(ctx, st, sb)
	if err != nil {
		t.Fatal(err)
	}
	deliver(t, st, "sb-1", bearerSecret(t, st, "github", "github.com").ID, "GH_TOKEN", "SENT-1")

	if err := markSentinelsIfStale(ctx, store.New(db.Write, replica.Write), svc.engine, sb, sent); err != nil {
		t.Fatal(err)
	}
	dirty, err := svc.engine.ListDirty(ctx, SentinelsResourceType)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != SandboxDirtyID("project-1", "sb-1") {
		t.Fatalf("dirty = %v, want the delivery marked again for the binding only the primary has", dirty)
	}
}

// reconcileFunc is a reconciler made of its Reconcile alone.
type reconcileFunc func(context.Context, string) (reconcile.Result, error)

func (f reconcileFunc) Reconcile(ctx context.Context, id string) (reconcile.Result, error) {
	return f(ctx, id)
}
