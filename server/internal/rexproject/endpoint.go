// Package rexproject serves a project's Rex endpoint, /rex/{projectId}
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
	// writeWait is how long a client may take to read one message before
	// its connection is dropped.
	writeWait = 30 * time.Second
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
	// is done with.
	Dial(ctx context.Context, projectID, sandboxID, path string, protocols []string, start bool) (conn *websocket.Conn, release func(), err error)
}

// Endpoint is the Rex endpoint of every project.
type Endpoint struct {
	boxes Boxes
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

// New makes an endpoint over boxes, for the server's life, ctx.
func New(ctx context.Context, boxes Boxes) *Endpoint {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &Endpoint{
		boxes: boxes, ctx: ctx, started: time.Now().UTC(), instance: uuid.NewString(), key: key,
		projects: map[string]*pending{},
	}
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
// /rex/{projectId}, behind the server's project authorization, which reads
// the project from the same path segment it does for /projects/{projectId}.
func (e *Endpoint) RegisterRoutes(router chi.Router) {
	router.Get("/rex/{projectId}"+rexControlPath, e.serveControl)
	router.Get("/rex/{projectId}"+rexDataPath, e.serveData)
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
	projectID, userID, issuer, scopes string
}

func callerOf(r *http.Request) caller {
	principal, _ := auth.PrincipalFromContext(r.Context())
	scopes := slices.Clone(principal.Scopes)
	slices.Sort(scopes)
	return caller{projectID: chi.URLParam(r, "projectId"), userID: principal.UserID, issuer: principal.Issuer, scopes: strings.Join(scopes, " ")}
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
