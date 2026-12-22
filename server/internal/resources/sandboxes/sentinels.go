package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// SentinelsResourceType is the reconcile resource that materializes a
// sandbox's effective use bindings as its sentinels and delivers the set, with
// each sentinel's route lists, to its pool (ADR 26-10-27-880 §2, §4). It is
// keyed like the sandbox (SandboxDirtyID) and marked in the transaction that
// changes a secret's routes (MarkSecretHoldersDirtyTx) or a binding covering
// the sandbox (MarkBindingHoldersDirtyTx), and in the one that records the
// sandbox coming up (cameUp).
//
// It is a resource of its own rather than a mark on the sandbox because a
// delivery that fails is retried, and nothing else: a sandbox reconcile that
// fails on a settled generation records the sandbox as failed, which would
// turn a pool that could not be reached for a moment into a running sandbox
// reading failed, and the routes into a change nothing retries.
//
// It is marked as well in the transaction that replaces a secret's value
// behind the sentinels that stand for it (MarkSecretHoldersDirtyTx), so the
// pool is sent the new value generation and drops the value it holds (#1022).
const SentinelsResourceType = "sandboxSentinels"

// SentinelReconciler materializes a sandbox's bindings and re-sends its
// sentinel set to its pool, with the route lists they carry now. A failure is
// returned, so the engine retries it with backoff until the pool takes it.
type SentinelReconciler struct {
	service *Service
}

// NewSentinelReconciler returns the reconciler for SentinelsResourceType.
func (s *Service) NewSentinelReconciler() *SentinelReconciler {
	return &SentinelReconciler{service: s}
}

func (r *SentinelReconciler) Reconcile(ctx context.Context, id string) (reconcile.Result, error) {
	projectID, sandboxID, err := splitSandboxDirtyID(id)
	if err != nil {
		return reconcile.Result{}, err
	}
	// From the primary, as sentinelsStale reads: a read replica that lags
	// would have this send the old set, find it stale, and send it again
	// until the replica caught up.
	sb, err := r.service.store.WithPrimaryRead().GetSandbox(ctx, projectID, sandboxID)
	if errors.Is(err, store.ErrNotFound) {
		return reconcile.Result{}, nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	// An archive removes the sandbox's sentinels from its pool; there is
	// nothing to deliver to one that is going away.
	if sb.DesiredState != model.DesiredStatePresent {
		return reconcile.Result{}, nil
	}
	if err := r.service.store.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
		_, err := materializeSandboxSecrets(ctx, txStore, sb)
		return err
	}); err != nil {
		return reconcile.Result{}, err
	}
	// Sent whether or not a create has recorded runtime state: one the pool
	// carried out but whose answer was lost records none, with the sandbox
	// running on the row's pool, and skipping it on the empty state left a
	// rotated or revoked secret never reaching it (#2251).
	sent, err := r.service.pushSandboxSentinels(ctx, sb)
	if errors.Is(err, ErrNotFound) {
		// No container at its pool, so nothing there holds its sentinels: the
		// create that builds one carries them, then checks what it sent
		// against the routes as they are by then (markSentinelsIfStale).
		return reconcile.Result{}, nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	stale, err := sentinelsStale(ctx, r.service.store, sb, sent)
	if err != nil {
		return reconcile.Result{}, err
	}
	if stale {
		// This delivery is the resource being reconciled, so it is run again
		// by a requeue. The engine refuses a mark here (reconcile.ErrSelfMark),
		// and the failed run would wait out a backoff (#2797).
		return reconcile.RequeueAt(time.Now()), nil
	}
	return reconcile.Result{}, nil
}

// sentinelSend is everything one send of a sandbox's sentinels carries to its
// pool, read from its bindings at one moment (readSentinelSend): what a create
// and a push both send, and what sentinelsStale compares with the
// bindings as they are once the send has landed.
type sentinelSend struct {
	Sentinels   []string
	SecretEnv   map[string]string
	RawSecrets  map[string]RawSecret
	Grants      map[string][]secretroute.Grant
	Generations map[string]string
	Metadata    map[string]sandboxconfig.SecretMetadata
	// SSHIdentities are the sandbox's SSH key bindings, which the pool's
	// proxy authenticates with when it terminates the sandbox's SSH, rather
	// than delivered as files.
	SSHIdentities map[string]sandboxconfig.SSHIdentity
}

// readSentinelSend reads what a send of sb's sentinels carries now.
func readSentinelSend(ctx context.Context, st *store.Store, sb *model.Sandbox) (sentinelSend, error) {
	assignments, err := st.ListSandboxSecrets(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		return sentinelSend{}, fmt.Errorf("list sandbox secret assignments: %w", err)
	}
	var send sentinelSend
	if send.SSHIdentities, err = st.SSHIdentities(ctx, sb.ProjectID, assignments); err != nil {
		return sentinelSend{}, fmt.Errorf("list SSH identities: %w", err)
	}
	send.Sentinels, send.SecretEnv, send.RawSecrets = sentinelDelivery(assignments)
	now := time.Now().UTC()
	if send.Grants, err = st.SentinelGrants(ctx, sb, assignments, now); err != nil {
		return sentinelSend{}, fmt.Errorf("list sentinel grants: %w", err)
	}
	if send.Generations, err = st.SentinelGenerations(ctx, sb.ProjectID, assignments); err != nil {
		return sentinelSend{}, fmt.Errorf("list sentinel value generations: %w", err)
	}
	if send.Metadata, err = st.SecretMetadata(ctx, sb, assignments, now); err != nil {
		return sentinelSend{}, fmt.Errorf("list secret metadata: %w", err)
	}
	withholdDisplacedRaw(send.RawSecrets, send.Metadata)
	return send, nil
}

// withholdDisplacedRaw drops from raw every raw secret at a variable a
// delivered sign-in displaces (ADR 26-12-15-359 §3). The box's agent keeps
// a sentinel it is sent there from its processes, but a raw value is a file
// the sandbox user can read, so it is not sent at all. It goes by the sign-in
// metadata the same send carries, read by the rule the box reads it by
// (sandboxconfig.DisplacedVariables), so the two agree on what is displaced.
func withholdDisplacedRaw(raw map[string]RawSecret, metadata map[string]sandboxconfig.SecretMetadata) {
	displaced := sandboxconfig.DisplacedVariables(metadata)
	maps.DeleteFunc(raw, func(_ string, secret RawSecret) bool {
		_, found := slices.BinarySearch(displaced, secret.EnvName)
		return found
	})
}

// same reports whether two sends carry the same delivery. None and empty are
// the same, as the pool reads them.
func (a sentinelSend) same(b sentinelSend) bool {
	return slices.Equal(slices.Sorted(slices.Values(a.Sentinels)), slices.Sorted(slices.Values(b.Sentinels))) &&
		maps.Equal(a.SecretEnv, b.SecretEnv) &&
		maps.Equal(a.RawSecrets, b.RawSecrets) &&
		maps.EqualFunc(a.Grants, b.Grants, func(x, y []secretroute.Grant) bool { return slices.EqualFunc(x, y, sameGrant) }) &&
		maps.Equal(a.Generations, b.Generations) &&
		maps.EqualFunc(a.Metadata, b.Metadata, sandboxconfig.SecretMetadata.Equal) &&
		maps.EqualFunc(a.SSHIdentities, b.SSHIdentities, func(x, y sandboxconfig.SSHIdentity) bool {
			return x.PublicKey == y.PublicKey && x.RawFile == y.RawFile && x.BindingID == y.BindingID &&
				slices.EqualFunc(x.Grants, y.Grants, sameGrant)
		})
}

// sentinelsStale reports whether what a send carried to a sandbox's pool is
// no longer what the sandbox's bindings give. A send reads them
// when it starts and lands when its pool answers — for a create that rebuilds
// a container, minutes later — so a change committed in between can be
// delivered first and then overwritten by the send: a route change, an
// addition that lapsed, a value replaced since the send read its generation,
// or a change to the secret environment, a raw binding or the metadata, which
// a pool takes from a push while a replacing create is still on its way (ADR
// 26-12-10-861). Every send checks after it lands, so the last delivery
// always follows the last send that read the bindings. The sentinel reconciler
// requeues itself when its own push is stale. Every other sender calls
// markSentinelsIfStale.
//
// sb is the copy of the sandbox the send was read with. The sandbox is loaded
// again here, because its harness configs decide which bindings apply and can
// change while the send is on its way. A send read with other harness configs
// is stale even when it matches the rows: a create that materialized with the
// old ones has removed the rows of a config attached since (#2799).
//
// Everything is read from the primary. A read replica can lag behind the very
// change this looks for, and the delivery would then not be made again.
func sentinelsStale(ctx context.Context, st *store.Store, sb *model.Sandbox, sent sentinelSend) (bool, error) {
	st = st.WithPrimaryRead()
	latest, err := st.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if errors.Is(err, store.ErrNotFound) {
		// Deleted since: nothing is left to deliver to.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !slices.Equal(store.SandboxBindingTargets(sb), store.SandboxBindingTargets(latest)) {
		return true, nil
	}
	current, err := readSentinelSend(ctx, st, latest)
	if err != nil {
		return false, err
	}
	return !sent.same(current), nil
}

// markSentinelsIfStale marks a sandbox's sentinel delivery when a send that
// has landed is stale (sentinelsStale). The sentinel reconciler can't call it,
// because the engine refuses a reconciler's mark on the resource it is
// reconciling.
func markSentinelsIfStale(ctx context.Context, st *store.Store, engine *reconcile.Engine, sb *model.Sandbox, sent sentinelSend) error {
	if engine == nil {
		return nil
	}
	stale, err := sentinelsStale(ctx, st, sb, sent)
	if err != nil || !stale {
		return err
	}
	return engine.MarkDirty(ctx, SentinelsResourceType, SandboxDirtyID(sb.ProjectID, sb.ID))
}

// ScanDirty finds nothing: there is no persisted delivery state to compare.
// The mark commits with the route change or the start that needs it and is
// kept until a delivery succeeds, so no change goes unmarked.
func (r *SentinelReconciler) ScanDirty(context.Context) ([]string, error) {
	return nil, nil
}

// sameGrant reports whether two grants hold a sentinel alike: the same route
// lists and the same expiry, marked with the same binding at the same
// revision. A binding written again with nothing else changed is a change
// too: its grant is reported delivered only once the pool holds it at its
// new revision (ADR 26-12-04-514 §2), so it has to be sent.
func sameGrant(a, b secretroute.Grant) bool {
	if (a.ExpiresAt == nil) != (b.ExpiresAt == nil) || (a.ExpiresAt != nil && !a.ExpiresAt.Equal(*b.ExpiresAt)) {
		return false
	}
	if a.Binding != b.Binding || a.Revision != b.Revision {
		return false
	}
	return slices.EqualFunc(a.Lists, b.Lists, model.SameRoutes)
}
