package irohd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

// storeWait is how long an admission check waits for the store before giving
// up on it. It bounds the cost of the wait: until the store arrives the gate
// cannot tell an unenrolled peer from one that might be enrolled, so every
// non-file peer parks, and the endpoint ID is not a secret (ADR 0095 §4, enrolled iroh IDs).
//
// It is generous relative to what it covers — opening the database, migrating
// it, building the services — because expiring early turns a slow start into a
// wrong answer, which is the failure this wait exists to prevent.
const storeWait = 60 * time.Second

// errNotAuthorized marks a refusal that is an answer — the peer is in neither
// layer — as opposed to one the gate gave because it could not tell. Only an
// answer ends what a peer holds open.
var errNotAuthorized = errors.New("not authorized")

// PeerStore is the managed half of the allowlist: the peers ADR 0095 (enrolled iroh IDs) made a
// resource. It is an interface rather than *store.Store because admission
// needs exactly one question answered, and naming that question is what keeps
// the gate auditable.
//
// It takes the identity, not a string. Admission compares an identity proven
// by a TLS handshake against a row, and the two must not be able to differ by
// spelling.
type PeerStore interface {
	PeerExists(ctx context.Context, peer endpoint.IrohID) (bool, error)
}

// Admission decides which peers may connect to this server's iroh listener.
//
// It exists as a value with a settable store because of the order the server
// starts in: it binds before it initializes and answers while initializing, so
// the listener — and this gate — are built before there is a database to ask
// (ADR 0095 §4, enrolled iroh IDs). The file layer answers immediately; the managed layer waits
// for SetStore.
type Admission struct {
	dataDir string

	mu    sync.Mutex
	store PeerStore
	ready chan struct{}

	// holds is every request an admitted peer holds open (Hold).
	holds *auth.Holds
}

// NewAdmission builds the gate for a server whose data directory is dataDir.
// It is usable at once, admitting whatever is in authorized_ids.
func NewAdmission(dataDir string) *Admission {
	a := &Admission{
		dataDir: dataDir,
		ready:   make(chan struct{}),
	}
	a.holds = auth.NewHolds(a, auth.HoldRecheckInterval)
	return a
}

// SetStore installs the managed layer, releasing any admission check waiting
// for it. Calling it twice is a programming error rather than a race to
// tolerate: there is one store per server.
func (a *Admission) SetStore(store PeerStore) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.store != nil {
		return
	}
	a.store = store
	close(a.ready)
}

// Authorize is the accept-time policy, matching endpoint.IrohConfig.Authorize.
// A nil error admits the peer; the error it returns otherwise is the close
// reason that peer reads, so a refusal says which refusal it is.
//
// The layers are checked file-first, which is ADR 0024 §5's ordering: the
// recovery layer is the one that answers when both would. Today both grant the
// same principal, so the order arbitrates nothing — it is kept so that it
// already means the right thing if the grants ever diverge.
func (a *Admission) Authorize(ctx context.Context, id endpoint.IrohID) error {
	return a.check(ctx, id, a.awaitStore)
}

// check is Authorize with the way it reaches the managed layer passed in:
// a connection or request waits for it (awaitStore), a re-check of what is
// already open does not (installedStore). A refusal that is an answer wraps
// errNotAuthorized.
func (a *Admission) check(ctx context.Context, id endpoint.IrohID, storeFor func(context.Context) (PeerStore, error)) error {
	authorized, err := LoadAuthorizedIDs(a.dataDir)
	if err != nil {
		// Fail closed. An unreadable allowlist is not a reason to admit
		// everyone.
		log.Printf("iroh: read authorized IDs: %v", err)
		return errors.New("this server cannot read its allowlist")
	}
	if authorized.Allows(id) {
		return nil
	}

	store, err := storeFor(ctx)
	if err != nil {
		return err
	}
	enrolled, err := store.PeerExists(ctx, id)
	if err != nil {
		log.Printf("iroh: look up enrolled peer %s: %v", id.Short(), err)
		return errors.New("this server cannot read its enrollments")
	}
	if !enrolled {
		log.Printf("iroh: refused peer %s: not enrolled", id.Short())
		return fmt.Errorf("peer %s is %w on this server", id, errNotAuthorized)
	}
	return nil
}

// Hold registers a request peer holds open, once it has been authorized, and
// returns the context to serve it with: one that ends, with the refusal as
// its cause, once a re-check finds peer no longer authorized. The request
// calls release when it ends.
//
// This is what makes revoking a peer end what it already has open, and not
// only refuse its next request (ADR 26-12-10-585): an event stream, or an
// attach or tunnel the server proxies, ends with its request's context, and a
// hijacked connection is closed with it (auth.HoldIrohPeerRequests).
func (a *Admission) Hold(ctx context.Context, peer endpoint.IrohID) (_ context.Context, release func()) {
	return a.holds.Hold(ctx, peer)
}

// Recheck asks for every peer holding a request open to be checked again
// now, rather than at the next interval. It does not wait for the check. A
// caller that has just revoked a peer calls it.
func (a *Admission) Recheck() { a.holds.Recheck() }

// Refused is auth.HoldSource: each peer is checked once. A check that cannot
// answer — an unreadable allowlist, a database that does not reply, a store
// not yet installed — ends nothing.
func (a *Admission) Refused(ctx context.Context, subjects []any) []error {
	checked := map[endpoint.IrohID]error{}
	out := make([]error, len(subjects))
	for i, subject := range subjects {
		peer, ok := subject.(endpoint.IrohID)
		if !ok {
			continue
		}
		err, done := checked[peer]
		if !done {
			err = a.check(ctx, peer, a.installedStore)
			if err != nil && !errors.Is(err, errNotAuthorized) {
				err = nil
			}
			checked[peer] = err
			if err != nil {
				log.Printf("iroh: peer %s is no longer authorized; ending what it holds open", peer.Short())
			}
		}
		out[i] = err
	}
	return out
}

// installedStore returns the managed layer without waiting for it: a check
// of what is already open has nothing to wait for, and cannot tell before the
// store arrives.
func (a *Admission) installedStore(context.Context) (PeerStore, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.store == nil {
		return nil, errors.New("this server has not finished starting")
	}
	return a.store, nil
}

// awaitStore returns the managed layer, waiting for startup to install it.
//
// Waiting rather than refusing is the decision in ADR 0095 §4 (enrolled iroh IDs): refusing would
// tell a correctly enrolled peer it is not enrolled because the server was
// still opening its database, and send its operator looking in the wrong file.
// The wait ends three ways, and each says something different to the peer.
func (a *Admission) awaitStore(ctx context.Context) (PeerStore, error) {
	a.mu.Lock()
	store := a.store
	a.mu.Unlock()
	if store != nil {
		return store, nil
	}

	timeout := time.NewTimer(storeWait)
	defer timeout.Stop()
	select {
	case <-a.ready:
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.store, nil
	case <-ctx.Done():
		// The listener is going away: startup failed, or the server is
		// shutting down. Answering beats dying unanswered.
		return nil, errors.New("this server is shutting down")
	case <-timeout.C:
		return nil, errors.New("this server has not finished starting")
	}
}
