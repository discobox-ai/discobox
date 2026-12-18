// Package rexproject serves a project's Rex endpoint, /api/rex/{projectId}
// (ADR 26-12-08-817 §9): one Rex server, to a Rex client, whose sessions are
// the project's boxes. It routes rather than implements. The methods about
// the project — the session list and bootstrap, server.*, hosts.*, target
// resolution, the client's own state — it answers itself. Every method about
// a session, its blocks or their creators it forwards to the box that owns
// the session, over the box's Rex route, which the sandbox agent serves onto
// the box's rex-server. Each box's session ID is namespaced by its box, and
// the events of every box a client reaches are merged into one stream whose
// sequence the endpoint assigns.
package rexproject

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

const (
	// apiRevision is the control API revision the endpoint speaks, both to a
	// client and to each box's rex: it answers project methods in this
	// revision's shapes and passes a box's answers on as they are, so the
	// two must agree. A client too old for it is refused.
	apiRevision = 31
	// handshakeWait is how long a client has to send its hello, or its data
	// handshake, as rex gives it.
	handshakeWait = 5 * time.Second
	// reconnectGrace is how long a client whose connection dropped is kept
	// for a reconnect, with the boxes it reached: rex keeps its own clients
	// as long.
	reconnectGrace = 60 * time.Second
	// maxPending bounds the tickets, stream tokens and dropped clients the
	// endpoint holds for a project, each kind on its own: a project's boxes
	// and clients can use up their own project's, never another's.
	maxPending = 4096
	// maxWork bounds the requests of one client the endpoint answers at
	// once while it reads the client's next: a bootstrap or a target lookup,
	// each of which lists the project's boxes and may reach them.
	maxWork = 4
	// maxAttach bounds the sessions one session.bootstrap attaches to, and
	// maxTicketFilters the data ticket filters it asks for there.
	maxAttach        = 64
	maxTicketFilters = 8
	// maxResolveQueries and maxResolveKinds bound one target.resolve: each
	// query is matched against every box, and passed on to a box.
	maxResolveQueries = 64
	maxResolveKinds   = 8
	// writeWait is how long a client may take to read one message before
	// its connection is dropped.
	writeWait = 30 * time.Second
	// recheckEvery is how often every client's access to its project is
	// checked again, as SSH grants are (sshd.Grants): a client whose user is
	// no longer a member is ended, with its boxes' connections.
	recheckEvery = 15 * time.Second
	// recheckWait bounds one caller's check.
	recheckWait = 10 * time.Second
	// staleAfter is how old a client's last answered access check may be
	// for a request it forwards to a box it already reached: past it, the
	// request asks again first.
	staleAfter = 2 * recheckEvery
)

// Box is one of a project's boxes, as a session of its endpoint.
type Box struct {
	// ID is the sandbox's ID.
	ID string
	// Label is the name a listing shows the box by.
	Label string
}

// Boxes is how the endpoint knows a project's boxes and reaches each box's
// Rex route.
type Boxes interface {
	// List is the project's unarchived boxes, in listing order. It starts
	// none of them.
	List(ctx context.Context, projectID string) ([]Box, error)
	// Dial opens a WebSocket to a box's Rex route, path being
	// rexrelay.ControlPath or rexrelay.DataPath, asking for protocols. With
	// start, it starts a stopped box, as an attach does: a client asked for
	// the box. Without, it reaches only a box that is running, for the
	// endpoint's own reconnect to a box whose connection dropped, which is
	// most often a box that stopped. release is called once the connection
	// is done with. The connection lasts no longer than ctx: it rides what
	// was taken under it (a sandbox lease, a pool tunnel), so a connection
	// meant to outlive a request or a client is dialed under its own life.
	Dial(ctx context.Context, projectID, sandboxID, path string, protocols []string, start bool) (conn *websocket.Conn, release func(), err error)
}

// Access is the server's project authorization (auth.ProjectAuthorizer),
// asked again for what the endpoint does for a client after the client's
// connection was admitted: a client outlives the request that admitted it.
type Access interface {
	// Member is nil if principal may act in projectID. An error with an HTTP
	// status of 403 (StatusCode) is a refusal; any other is a check that
	// could not answer.
	Member(ctx context.Context, projectID string, principal auth.Principal) error
}

// Endpoint is the Rex endpoint of every project.
type Endpoint struct {
	boxes  Boxes
	access Access
	// ctx is the server's life: every client ends with it, its boxes'
	// connections with it.
	ctx     context.Context
	started time.Time
	// instance names this server's endpoint, for the instance IDs its
	// status reports.
	instance string
	// key keys the project's IDs for a box's (namedID), so a box cannot
	// name another box's session.
	key []byte

	mu sync.Mutex
	// projects holds what the endpoint keeps for reconnects, by project.
	projects map[string]*pending
	// clients are every client that has not ended, connected or kept for a
	// reconnect, whose access enforce checks again while any is held.
	clients   map[*client]struct{}
	enforcing bool
	// relays are the data streams the endpoint passes through, each ended
	// with its caller's clients when the project no longer admits it
	// (endRelays).
	relays map[*relay]struct{}
}

// relay is one data stream the endpoint passes through, for its caller.
type relay struct {
	caller caller
	cancel context.CancelFunc
}

// pending is what the endpoint keeps of one project for reconnects.
type pending struct {
	// dropped are the clients whose connection dropped, by reconnect token,
	// each kept for reconnectGrace.
	dropped map[string]*client
	// tickets are the data tickets the endpoint handed out, by ticket.
	tickets map[string]*ticket
	// streams are the data streams a client may resume, by the token the
	// endpoint handed it.
	streams map[string]*stream
}

// New makes an endpoint over boxes, for the server's life, ctx, acting for
// each client only while access admits its caller.
func New(ctx context.Context, boxes Boxes, access Access) *Endpoint {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &Endpoint{
		boxes: boxes, access: access, ctx: ctx, started: time.Now().UTC(), instance: uuid.NewString(), key: key,
		projects: map[string]*pending{}, clients: map[*client]struct{}{}, relays: map[*relay]struct{}{},
	}
}

// hold registers a new client for the re-check, which it starts if nothing
// was held: it runs the recipe of sshd.Grants and irohd.Admission, without a
// re-check on demand, since nothing in the server removes a member alone.
func (e *Endpoint) hold(c *client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.clients[c] = struct{}{}
	if !e.enforcing {
		e.enforcing = true
		go e.enforce()
	}
}

// enforce re-checks every client's access every recheckEvery, and ends
// each client whose caller is refused. It returns once nothing is held, or
// the server ends; the next hold starts it again.
func (e *Endpoint) enforce() {
	ticker := time.NewTicker(recheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			e.mu.Lock()
			e.enforcing = false
			e.mu.Unlock()
			return
		case <-ticker.C:
		}
		e.mu.Lock()
		if len(e.clients) == 0 {
			e.enforcing = false
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
		e.recheckClients()
	}
}

// recheckClients is one round of enforce: each caller is checked once, in
// its own recheckWait, however many clients it holds. A check that cannot
// answer ends nothing, as an SSH grant's does; those clients' forwarded
// requests are refused once their last answer is older than staleAfter
// (client.verify), so an outage that lasts fails closed.
func (e *Endpoint) recheckClients() {
	type who struct {
		projectID, userID, issuer, assertedProject, role string
	}
	e.mu.Lock()
	callers := map[who][]*client{}
	principals := map[who]auth.Principal{}
	for c := range e.clients {
		c.mu.Lock()
		principal := c.principal
		c.mu.Unlock()
		key := who{c.caller.projectID, principal.UserID, principal.Issuer, principal.ProjectID, principal.ProjectRole}
		callers[key] = append(callers[key], c)
		principals[key] = principal
	}
	e.mu.Unlock()
	for key, clients := range callers {
		ctx, cancel := context.WithTimeout(e.ctx, recheckWait)
		err := e.access.Member(ctx, key.projectID, principals[key])
		cancel()
		switch {
		case err == nil:
			for _, c := range clients {
				c.verified(time.Now())
			}
		case refusal(err):
			for _, c := range clients {
				c.revoke()
			}
		default:
			slog.Warn("re-check a Rex client's project access; ending none", "project", key.projectID, "error", err)
		}
	}
}

// holdRelay registers a data stream for its caller, and returns its
// unregistering.
func (e *Endpoint) holdRelay(r *relay) func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.relays[r] = struct{}{}
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.relays, r)
	}
}

// endRelays ends every data stream of who's, whose access the project
// refused: a revoked client's streams end with it, not when the box's rex
// next finds its client gone.
func (e *Endpoint) endRelays(who caller) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for r := range e.relays {
		if r.caller == who {
			r.cancel()
		}
	}
}

// refusal is whether an Access error refuses the caller, rather than
// reports a check that could not answer.
func refusal(err error) bool {
	var status interface{ StatusCode() int }
	return errors.As(err, &status) && status.StatusCode() == http.StatusForbidden
}

// pendingLocked is what the endpoint keeps of a project, made if there is
// none. e.mu is held.
func (e *Endpoint) pendingLocked(projectID string) *pending {
	p, ok := e.projects[projectID]
	if !ok {
		p = &pending{dropped: map[string]*client{}, tickets: map[string]*ticket{}, streams: map[string]*stream{}}
		e.projects[projectID] = p
	}
	return p
}

// forgetLocked forgets a project the endpoint keeps nothing of any more.
// e.mu is held.
func (e *Endpoint) forgetLocked(projectID string) {
	if p, ok := e.projects[projectID]; ok && len(p.dropped) == 0 && len(p.tickets) == 0 && len(p.streams) == 0 {
		delete(e.projects, projectID)
	}
}

// RegisterRoutes serves the endpoint's control and data connections under
// /api/rex/{projectId}, behind the server's project authorization, which reads
// the project from the same path segment it does for /api/projects/{projectId}.
func (e *Endpoint) RegisterRoutes(router chi.Router) {
	router.Get("/api/rex/{projectId}"+rexControlPath, e.serveControl)
	router.Get("/api/rex/{projectId}"+rexDataPath, e.serveData)
}

// A Rex client takes a server's address and appends these: the box route's
// paths without its prefix.
const (
	rexControlPath = "/api/control"
	rexDataPath    = "/api/data"
)

// caller is who a connection is from, and with what access: a ticket or a
// stream token works only for the caller it was handed to, in its project,
// as rex's do for the same user, and a client resumes only for it. The
// scopes are part of it, so a credential holding less than the one a client
// was made with starts a client of its own, rather than inherit the box
// connections the other opened.
type caller struct {
	projectID, userID, issuer, scopes, role string
}

func callerOf(r *http.Request) caller {
	principal, _ := auth.PrincipalFromContext(r.Context())
	scopes := slices.Clone(principal.Scopes)
	slices.Sort(scopes)
	return caller{projectID: chi.URLParam(r, "projectId"), userID: principal.UserID, issuer: principal.Issuer, scopes: strings.Join(scopes, " "), role: principal.ProjectRole}
}

// namedID is a project-wide ID derived from a box's: its session's, which
// stays the same however often the box's rex starts again. It is keyed by
// the endpoint's key, so a box, which hands the endpoint what the client
// reads, cannot name another box's session to the client; the IDs change
// when the server starts again, as a rex's do.
func (e *Endpoint) namedID(kind, sandboxID string) string {
	return kind + ":" + uuid.NewHash(hmac.New(sha256.New, e.key), uuid.NameSpaceURL, []byte("discobox-rex/"+kind+"/"+sandboxID), 8).String()
}

// newToken is a random 16-byte token, written as rex writes a ticket.
func newToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// maxControl bounds one control message.
const maxControl = rexrelay.MaxControlMessage

// newID is a random ID for a client of the endpoint.
func newID() string { return uuid.NewString() }
