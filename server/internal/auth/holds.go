package auth

import (
	"context"
	"log"
	"sync"
	"time"
)

// HoldRecheckInterval is how often what peers and people hold open is checked
// again. Whatever takes access away through the API asks for a check at once
// (Recheck); the interval bounds how long a change made any other way, such as
// on another server sharing the database, takes to end what is held
// (ADR 26-12-10-585, ADR 26-12-14-049 §9).
const HoldRecheckInterval = 15 * time.Second

// recheckTimeout bounds one round, so a database that stopped answering
// cannot stall the rechecks. The source decides what a round that timed out
// ends: nothing for peers and people, every child request for child requests.
const recheckTimeout = 10 * time.Second

// HoldSource says which of what is held open is no longer allowed.
type HoldSource interface {
	// Refused checks every subject at once and returns, for each in order,
	// why it is no longer allowed, or nil. What a check that cannot answer
	// returns is the source's to decide. For peers and people it is nil: the
	// next request is still refused, and tearing down every open stream over a
	// blip is not what taking access away asked for. A child request's
	// authority fails closed (ADR 26-11-04-684 §5), so it is a refusal.
	Refused(ctx context.Context, subjects []any) []error
}

// Holds is the registry of requests held open whose access can be taken away
// while they are: an event stream, an attach, a tunnel, HTTP to a port. Each
// is served with a context that ends once its source refuses it. Peers, people
// and a sandbox's requests to its children each have one (ADR 26-12-10-585,
// ADR 26-12-14-049 §9, ADR 26-11-04-684 §5).
type Holds struct {
	source HoldSource

	mu sync.Mutex
	// held is every request held open, and enforcing whether the goroutine
	// re-checking them runs. It runs only while something is held.
	held      map[*heldRequest]struct{}
	enforcing bool
	recheck   chan struct{}
	interval  time.Duration
}

// heldRequest is one request held open, ended by canceling its context.
type heldRequest struct {
	subject any
	end     context.CancelCauseFunc
}

// NewHolds is a registry of requests source can refuse, checked again every
// interval.
func NewHolds(source HoldSource, interval time.Duration) *Holds {
	return &Holds{source: source, held: map[*heldRequest]struct{}{}, recheck: make(chan struct{}, 1), interval: interval}
}

// Hold registers a request held open for subject, once it has been
// authorized, and returns the context to serve it with: one that ends, with
// the refusal as its cause, once a re-check refuses subject. The request
// calls release when it ends.
func (h *Holds) Hold(ctx context.Context, subject any) (_ context.Context, release func()) {
	ctx, end := context.WithCancelCause(ctx)
	request := &heldRequest{subject: subject, end: end}
	h.mu.Lock()
	h.held[request] = struct{}{}
	if !h.enforcing {
		h.enforcing = true
		go h.enforce()
	}
	h.mu.Unlock()
	return ctx, func() {
		h.mu.Lock()
		delete(h.held, request)
		h.mu.Unlock()
		end(context.Canceled)
	}
}

// Recheck asks for everything held to be checked again now, rather than at
// the next interval. It does not wait for the check.
func (h *Holds) Recheck() {
	select {
	case h.recheck <- struct{}{}:
	default:
		// A check is already asked for; it reads after this caller's change.
	}
}

// enforce re-checks what is held, on Recheck and every interval, and ends
// what is refused. It returns once nothing is held; the next Hold starts it
// again.
func (h *Holds) enforce() {
	ticker := time.NewTicker(h.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-h.recheck:
		}
		h.mu.Lock()
		if len(h.held) == 0 {
			h.enforcing = false
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		h.CheckNow()
	}
}

// CheckNow re-checks what is held before returning, and ends what is refused.
func (h *Holds) CheckNow() {
	h.mu.Lock()
	requests := make([]*heldRequest, 0, len(h.held))
	subjects := make([]any, 0, len(h.held))
	for request := range h.held {
		requests = append(requests, request)
		subjects = append(subjects, request.subject)
	}
	h.mu.Unlock()
	if len(subjects) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), recheckTimeout)
	refused := h.source.Refused(ctx, subjects)
	cancel()

	var ended int
	h.mu.Lock()
	for i, err := range refused {
		if err == nil {
			continue
		}
		if _, ok := h.held[requests[i]]; !ok {
			continue
		}
		delete(h.held, requests[i])
		requests[i].end(err)
		ended++
	}
	h.mu.Unlock()
	if ended > 0 {
		log.Printf("auth: ended %d requests held open whose access was taken away", ended)
	}
}

// Checking reports whether the re-checking goroutine runs, which it does only
// while something is held.
func (h *Holds) Checking() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.enforcing
}
