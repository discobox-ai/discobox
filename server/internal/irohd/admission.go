package irohd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/model"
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

// recheckInterval is how often the requests enrolled peers hold open are
// checked against the enrollments again. Revoking a peer through the API
// asks for a check at once (Recheck); the interval is what bounds how long a
// revocation that never passed through the API (a line removed from
// authorized_ids) or a missed request for one takes to end what the peer
// holds open.
const recheckInterval = 15 * time.Second

// recheckTimeout bounds one peer's check, so a database that stopped
// answering delays the next round rather than ending it.
const recheckTimeout = 10 * time.Second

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
// spelling. It answers with the row, because the row says what the peer acts
// as (ADR 26-12-09-609 §2).
type PeerStore interface {
	EnrolledPeer(ctx context.Context, peer endpoint.IrohID) (model.Peer, bool, error)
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

	// held is every request an admitted peer holds open (Hold), and
	// enforcing whether the goroutine re-checking them runs. It runs only
	// while something is held, so a server whose peers hold nothing open,
	// or one with no peers, checks nothing.
	held      map[*heldRequest]struct{}
	enforcing bool
	recheck   chan struct{}
}

// heldRequest is one request a peer holds open, ended by canceling its
// context.
type heldRequest struct {
	peer endpoint.IrohID
	end  context.CancelCauseFunc
}

// NewAdmission builds the gate for a server whose data directory is dataDir.
// It is usable at once, admitting whatever is in authorized_ids.
func NewAdmission(dataDir string) *Admission {
	return &Admission{
		dataDir: dataDir,
		ready:   make(chan struct{}),
		held:    make(map[*heldRequest]struct{}),
		recheck: make(chan struct{}, 1),
	}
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
func (a *Admission) Authorize(ctx context.Context, id endpoint.IrohID) error {
	_, err := a.Enrollment(ctx, id)
	return err
}

// Enrollment returns what an admitted peer is enrolled as, or the refusal
// Authorize gives. A peer in authorized_ids is the operator's own client: an
// admin of the whole server acting as the default user, which is what that
// file has always granted (ADR 26-12-09-609 §1).
//
// The layers are checked file-first, which is ADR 0024 §5's ordering: the
// recovery layer is the one that answers when both would, so a peer in the
// file keeps the operator's access whatever its enrollment says. The file is
// the way back in, and is not reachable from the API.
func (a *Admission) Enrollment(ctx context.Context, id endpoint.IrohID) (model.Peer, error) {
	return a.check(ctx, id, a.awaitStore)
}

// check is Enrollment with the way it reaches the managed layer passed in:
// a connection or request waits for it (awaitStore), a re-check of what is
// already open does not (installedStore). A refusal that is an answer wraps
// errNotAuthorized.
func (a *Admission) check(ctx context.Context, id endpoint.IrohID, storeFor func(context.Context) (PeerStore, error)) (model.Peer, error) {
	authorized, err := LoadAuthorizedIDs(a.dataDir)
	if err != nil {
		// Fail closed. An unreadable allowlist is not a reason to admit
		// everyone.
		log.Printf("iroh: read authorized IDs: %v", err)
		return model.Peer{}, errors.New("this server cannot read its allowlist")
	}
	if authorized.Allows(id) {
		return model.Peer{ID: id.Key(), Role: model.PeerRoleAdmin}, nil
	}

	store, err := storeFor(ctx)
	if err != nil {
		return model.Peer{}, err
	}
	enrolled, ok, err := store.EnrolledPeer(ctx, id)
	if err != nil {
		log.Printf("iroh: look up enrolled peer %s: %v", id.Short(), err)
		return model.Peer{}, errors.New("this server cannot read its enrollments")
	}
	if !ok {
		log.Printf("iroh: refused peer %s: not enrolled", id.Short())
		return model.Peer{}, fmt.Errorf("peer %s is %w on this server", id, errNotAuthorized)
	}
	return enrolled, nil
}

// Hold registers a request peer holds open, once it has been authorized, and
// returns the context to serve it with: one that ends, with the refusal as
// its cause, once a re-check finds peer no longer authorized. The request
// calls release when it ends.
//
// This is what makes revoking a peer end what it already has open, and not
// only refuse its next request (ADR 26-12-10-585): an event stream, or an attach or tunnel the
// server proxies, ends with its request's context. A connection itself is
// not closed: a hijacked one whose handler does not end with the context
// outlives it.
func (a *Admission) Hold(ctx context.Context, peer endpoint.IrohID) (_ context.Context, release func()) {
	ctx, end := context.WithCancelCause(ctx)
	request := &heldRequest{peer: peer, end: end}
	a.mu.Lock()
	a.held[request] = struct{}{}
	if !a.enforcing {
		a.enforcing = true
		go a.enforce()
	}
	a.mu.Unlock()
	return ctx, func() {
		a.mu.Lock()
		delete(a.held, request)
		a.mu.Unlock()
		end(context.Canceled)
	}
}

// Recheck asks for every peer holding a request open to be checked again
// now, rather than at the next interval. It does not wait for the check. A
// caller that has just revoked a peer calls it.
func (a *Admission) Recheck() {
	select {
	case a.recheck <- struct{}{}:
	default:
		// A check is already asked for; it reads the enrollments after
		// this caller changed them.
	}
}

// enforce re-checks the peers holding requests open, on Recheck and every
// recheckInterval, and ends what each peer that is no longer authorized
// holds. It returns once nothing is held; the next Hold starts it again.
func (a *Admission) enforce() {
	ticker := time.NewTicker(recheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-a.recheck:
		}
		a.mu.Lock()
		if len(a.held) == 0 {
			a.enforcing = false
			a.mu.Unlock()
			return
		}
		peers := make(map[endpoint.IrohID]struct{})
		for request := range a.held {
			peers[request.peer] = struct{}{}
		}
		a.mu.Unlock()
		for peer := range peers {
			a.recheckPeer(peer)
		}
	}
}

// recheckPeer checks one peer again, and ends every request it holds open
// if the answer is that it is not authorized. A check that cannot answer —
// an unreadable allowlist, a database that does not reply, a store not yet
// installed — ends nothing: the peer's next request is refused all the same,
// and tearing down every open stream over a blip is not what revocation
// asked for.
func (a *Admission) recheckPeer(peer endpoint.IrohID) {
	ctx, cancel := context.WithTimeout(context.Background(), recheckTimeout)
	defer cancel()
	_, err := a.check(ctx, peer, a.installedStore)
	if err == nil || !errors.Is(err, errNotAuthorized) {
		return
	}
	a.mu.Lock()
	var ended int
	for request := range a.held {
		if request.peer == peer {
			delete(a.held, request)
			request.end(err)
			ended++
		}
	}
	a.mu.Unlock()
	if ended > 0 {
		log.Printf("iroh: peer %s is no longer authorized; ended %d requests it held open", peer.Short(), ended)
	}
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
