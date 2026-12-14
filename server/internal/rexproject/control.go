package rexproject

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

// rpcError is a failed call's error, as rex writes it.
type rpcError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

func failure(code string, status int, format string, args ...any) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, args...), Status: status}
}

var (
	errBadRequest = failure("bad_request", http.StatusBadRequest, "invalid arguments")
	errNoSession  = failure("session_not_found", http.StatusNotFound, "no discobox in this project has that session")
)

// notSupported is a method the endpoint answers for no session.
func notSupported(reason string) *rpcError {
	return failure(rexrelay.NotSupported, http.StatusNotImplemented, "%s", reason)
}

// client is one Rex client of a project's endpoint: its control connection,
// while it has one, and the connection it holds to each box it reached. It
// outlives a connection that drops, for reconnectGrace, as rex keeps its own
// clients.
type client struct {
	e      *Endpoint
	caller caller
	id     string
	// ctx is the client's life, not one connection's: the boxes' connections
	// end with it.
	ctx    context.Context
	cancel context.CancelFunc

	// out orders what is sent to the client: each event's seq is taken and
	// the event written under it, so the client reads them in seq order.
	out  sync.Mutex
	conn *rexrelay.Client
	seq  int64
	// work holds a place for each request answered beside the client's
	// reads (a bootstrap, a target lookup): at most maxWork at once, and
	// the client's reads wait for a place.
	work chan struct{}

	mu sync.Mutex
	// principal is who the client's newest connection authenticated as.
	// What the endpoint does in the project for the client (listing its
	// boxes, dialing them) it does as that principal, as each box's own
	// route would for the same caller.
	principal auth.Principal
	// token is the reconnect token of the client's newest welcome.
	token string
	// scope is the event scope of the client's session.attach_all or
	// session.bootstrap, or empty.
	scope     string
	upstreams map[string]*upstream
}

// callerCtx is the client's life, carrying the principal of its newest
// connection.
func (c *client) callerCtx() context.Context {
	c.mu.Lock()
	principal := c.principal
	c.mu.Unlock()
	return auth.WithPrincipal(c.ctx, principal)
}

// serveControl serves one control connection.
func (e *Endpoint) serveControl(w http.ResponseWriter, r *http.Request) {
	conn := rexrelay.Accept(w, r, []string{rexrelay.ControlProtocol}, maxControl)
	if conn == nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	if conn.Subprotocol() != rexrelay.ControlProtocol {
		_ = conn.Close(websocket.StatusProtocolError, "protocol error")
		return
	}
	helloCtx, cancel := context.WithTimeout(r.Context(), handshakeWait)
	kind, message, err := conn.Read(helloCtx)
	cancel()
	if err != nil {
		return
	}
	var hello struct {
		Type           string `json:"type"`
		ReconnectToken string `json:"reconnect_token"`
		APIRevision    int    `json:"api_revision"`
		APIMinRevision int    `json:"api_min_revision"`
	}
	if kind != websocket.MessageText || json.Unmarshal(message, &hello) != nil || hello.Type != "hello" {
		_ = conn.Close(websocket.StatusProtocolError, "protocol error")
		return
	}
	if hello.APIRevision < apiRevision || hello.APIMinRevision > apiRevision {
		_ = conn.Close(websocket.StatusPolicyViolation, fmt.Sprintf(
			"no common API revision: this server speaks %d, the client %d to %d", apiRevision, hello.APIMinRevision, hello.APIRevision))
		return
	}
	who := callerOf(r)
	c, resumed := e.takeDropped(hello.ReconnectToken, who)
	if c == nil {
		// The client outlives this connection, for a reconnect, but not the
		// server.
		ctx, cancel := context.WithCancel(e.ctx)
		c = &client{e: e, caller: who, id: "client:" + newID(), ctx: ctx, cancel: cancel, work: make(chan struct{}, maxWork), upstreams: map[string]*upstream{}}
	}
	principal, _ := auth.PrincipalFromContext(r.Context())
	c.mu.Lock()
	c.principal = principal
	c.token = newToken()
	token := c.token
	c.mu.Unlock()
	welcome, err := json.Marshal(welcomeFor(c.id, token, resumed))
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "internal error")
		return
	}
	c.out.Lock()
	c.conn, c.seq = conn, 0
	err = conn.Write(r.Context(), websocket.MessageText, welcome)
	c.out.Unlock()
	if err != nil {
		c.drop(conn, err)
		return
	}
	ctx, cancelConn := context.WithCancel(r.Context())
	defer cancelConn()
	go conn.Keepalive(ctx)
	err = c.read(ctx, conn)
	if r.Context().Err() != nil {
		// The server ended the request (its shutdown, a peer revoked): the
		// client is not kept for a reconnect.
		err = errEnded
	}
	c.drop(conn, err)
}

// read takes the client's requests until its connection ends.
func (c *client) read(ctx context.Context, conn *rexrelay.Client) error {
	for {
		kind, message, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		req, ok := rexrelay.ReadRequest(message)
		if kind != websocket.MessageText || !ok {
			_ = conn.Close(websocket.StatusProtocolError, "protocol error")
			return errProtocol
		}
		c.out.Lock()
		at := c.seq
		c.out.Unlock()
		c.handle(req, at)
	}
}

var (
	errProtocol = errors.New("the client broke the control protocol")
	errEnded    = errors.New("the server ended the client's request")
)

// drop ends a connection of the client's. A client that closed it, or broke
// the protocol, ends with it. One whose connection dropped is kept, with its
// boxes' connections, for a reconnect.
func (c *client) drop(conn *rexrelay.Client, err error) {
	c.out.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.out.Unlock()
	var closed websocket.CloseError
	if errors.As(err, &closed) || errors.Is(err, errProtocol) || errors.Is(err, errEnded) {
		c.end()
		return
	}
	c.e.keepDropped(c)
}

// end ends the client and every box connection it holds, each with a close
// frame, so each box's rex ends its client and the data streams it opened.
func (c *client) end() {
	c.cancel()
	c.mu.Lock()
	upstreams := c.upstreams
	c.upstreams = map[string]*upstream{}
	c.mu.Unlock()
	for _, up := range upstreams {
		up.close()
	}
}

// keepDropped keeps a client whose connection dropped for reconnectGrace.
func (e *Endpoint) keepDropped(c *client) {
	c.mu.Lock()
	token := c.token
	c.mu.Unlock()
	projectID := c.caller.projectID
	e.mu.Lock()
	dropped := e.pendingLocked(projectID).dropped
	if len(dropped) >= maxPending {
		e.mu.Unlock()
		c.end()
		return
	}
	dropped[token] = c
	e.mu.Unlock()
	time.AfterFunc(reconnectGrace, func() {
		e.mu.Lock()
		kept := false
		if p, ok := e.projects[projectID]; ok {
			kept = p.dropped[token] == c
			if kept {
				delete(p.dropped, token)
				e.forgetLocked(projectID)
			}
		}
		e.mu.Unlock()
		if kept {
			c.end()
		}
	})
}

// takeDropped is the dropped client a hello's reconnect token continues, if
// the same caller is reconnecting.
func (e *Endpoint) takeDropped(token string, who caller) (*client, bool) {
	if token == "" {
		return nil, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.projects[who.projectID]
	if !ok {
		return nil, false
	}
	c, ok := p.dropped[token]
	if !ok || c.caller != who {
		return nil, false
	}
	delete(p.dropped, token)
	e.forgetLocked(who.projectID)
	return c, true
}

// respond answers a request, with a payload or an error.
func (c *client) respond(id string, at int64, payload any, failed *rpcError) {
	message := map[string]any{"type": "response", "id": id, "seq": at}
	if failed != nil {
		message["error"] = failed
	} else {
		message["payload"] = payload
	}
	data, err := json.Marshal(message)
	if err != nil {
		return
	}
	c.write(data)
}

// event sends the client an event, with the next seq.
func (c *client) event(payload json.RawMessage) {
	c.out.Lock()
	defer c.out.Unlock()
	if c.conn == nil {
		// Events while a client has no connection are lost, as rex's are.
		return
	}
	c.seq++
	data, err := json.Marshal(map[string]any{"type": "event", "seq": c.seq, "payload": payload})
	if err != nil {
		return
	}
	c.writeLocked(data)
}

func (c *client) write(data []byte) {
	c.out.Lock()
	defer c.out.Unlock()
	if c.conn != nil {
		c.writeLocked(data)
	}
}

// writeLocked writes one message to the client's connection, holding out.
// A client that takes none for writeWait loses the connection, which ends
// it as a drop: every box's stream waits on the client while it is written
// to, and none waits longer than that.
func (c *client) writeLocked(data []byte) {
	ctx, cancel := context.WithTimeout(c.ctx, writeWait)
	defer cancel()
	_ = c.conn.Write(ctx, websocket.MessageText, data)
}

// handle answers a request, or forwards it to the box whose session it names.
func (c *client) handle(req rexrelay.Request, at int64) {
	// By exact keys, as the box's rex reads the payload passed on.
	var payload any
	if len(req.Payload) > 0 && json.Unmarshal(req.Payload, &payload) != nil {
		c.respond(req.ID, at, nil, errBadRequest)
		return
	}
	sessionID := rexrelay.LookupString(payload, "session_id")
	switch req.Method {
	case "server.version":
		c.respond(req.ID, at, map[string]any{"rex_version": version.String(), "platform": "discobox", "dirty": false}, nil)
		return
	case "server.whoami":
		c.respond(req.ID, at, map[string]any{"principal": map[string]any{"kind": "discobox", "display": c.caller.userID}}, nil)
		return
	case "server.status":
		boxes, err := c.e.boxes.List(c.callerCtx(), c.caller.projectID)
		if err != nil {
			c.respond(req.ID, at, nil, failure("internal", http.StatusInternalServerError, "could not list the project's discoboxes"))
			return
		}
		c.respond(req.ID, at, c.e.status(c.caller.projectID, len(boxes)), nil)
		return
	case "hosts.list":
		c.respond(req.ID, at, map[string]any{"hosts": []any{}, "hash": ""}, nil)
		return
	case "client.keymap":
		c.respond(req.ID, at, map[string]any{"bindings": []any{}, "diagnostics": []any{}, "actions": []any{}, "config": map[string]any{"generation": 1, "hash": ""}}, nil)
		return
	case "client.set_label":
		c.respond(req.ID, at, map[string]any{}, nil)
		return
	case "session.list":
		c.listSessions(req.ID, at, "")
		return
	case "session.attach_all":
		scope := rexrelay.LookupString(payload, "event_scope")
		if scope != "session" && scope != "all" {
			c.respond(req.ID, at, nil, errBadRequest)
			return
		}
		c.listSessions(req.ID, at, scope)
		return
	case "session.bootstrap":
		// It may start boxes, so it does not hold up the client's other
		// requests.
		c.beside(func() { c.bootstrap(req, at) })
		return
	case "target.resolve":
		c.beside(func() { c.resolve(req, at) })
		return
	case "session.create", "session.destroy":
		c.respond(req.ID, at, nil, notSupported("A Rex session is a discobox: create and delete discoboxes with Discobox."))
		return
	case "client.list", "client.inspect":
		// Each box knows only its own clients, and a project's has none
		// to list.
		c.respond(req.ID, at, nil, notSupported("A Discobox project's Rex endpoint does not list its clients."))
		return
	}
	if reason, refused := rexrelay.Refused(req); refused {
		c.respond(req.ID, at, nil, notSupported(reason))
		return
	}
	if req.Method == "block_creator.list" || req.Method == "help.all" {
		// About rex itself, not a session: any box the client reached answers.
		if up := c.anyUpstream(); up != nil {
			up.forward(req, at)
			return
		}
		c.respond(req.ID, at, nil, failure("conflict", http.StatusConflict, "attach to a session first"))
		return
	}
	if sessionID == "" {
		c.respond(req.ID, at, nil, errBadRequest)
		return
	}
	up, failed := c.upstreamFor(sessionID)
	if failed != nil {
		c.respond(req.ID, at, nil, failed)
		return
	}
	up.forward(req, at)
}

// beside answers a request beside the client's reads, once one of maxWork
// places is free: until then the client's next request waits unread.
func (c *client) beside(answer func()) {
	select {
	case c.work <- struct{}{}:
	case <-c.ctx.Done():
		return
	}
	go func() {
		defer func() { <-c.work }()
		answer()
	}()
}

// listSessions answers session.list, and session.attach_all when scope is
// set: each of the project's boxes is a session.
func (c *client) listSessions(id string, at int64, scope string) {
	boxes, err := c.e.boxes.List(c.callerCtx(), c.caller.projectID)
	if err != nil {
		c.respond(id, at, nil, failure("internal", http.StatusInternalServerError, "could not list the project's discoboxes"))
		return
	}
	if scope != "" {
		c.mu.Lock()
		c.scope = scope
		c.mu.Unlock()
	}
	c.respond(id, at, map[string]any{"sessions": c.e.sessionList(boxes)}, nil)
}

func (e *Endpoint) sessionList(boxes []Box) []map[string]string {
	sessions := make([]map[string]string, 0, len(boxes))
	for _, box := range boxes {
		sessions = append(sessions, map[string]string{"session_id": e.namedID("session", box.ID), "label": box.Label})
	}
	return sessions
}

// status is the endpoint's server.status for a project.
func (e *Endpoint) status(projectID string, sessions int) map[string]any {
	return map[string]any{
		"pid":           os.Getpid(),
		"instance_id":   e.namedID("instance", e.instance+"/"+projectID),
		"host_id":       e.namedID("host", projectID),
		"started_at":    e.started.Format(time.RFC3339Nano),
		"exit_empty":    false,
		"session_count": sessions,
		"config":        map[string]any{"generation": 1, "hash": ""},
		"tailscale":     map[string]any{"state": "disabled", "allow_tailnet_members": false},
		"pairing":       map[string]any{"state": "off"},
	}
}

// boxOf is the box a project session ID names.
func (c *client) boxOf(sessionID string) (Box, *rpcError) {
	boxes, err := c.e.boxes.List(c.callerCtx(), c.caller.projectID)
	if err != nil {
		return Box{}, failure("internal", http.StatusInternalServerError, "could not list the project's discoboxes")
	}
	for _, box := range boxes {
		if c.e.namedID("session", box.ID) == sessionID {
			return box, nil
		}
	}
	return Box{}, errNoSession
}

// upstreamFor is the client's connection to the box a session ID names,
// made if the client has none.
func (c *client) upstreamFor(sessionID string) (*upstream, *rpcError) {
	c.mu.Lock()
	for _, up := range c.upstreams {
		if up.session == sessionID {
			c.mu.Unlock()
			return up, nil
		}
	}
	c.mu.Unlock()
	box, failed := c.boxOf(sessionID)
	if failed != nil {
		return nil, failed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil, failure("conflict", http.StatusConflict, "the client has ended")
	}
	if up, ok := c.upstreams[box.ID]; ok {
		return up, nil
	}
	up := newUpstream(c, box)
	c.upstreams[box.ID] = up
	return up, nil
}

// anyUpstream is a box connection the client holds, if it holds one.
func (c *client) anyUpstream() *upstream {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, up := range c.upstreams {
		return up
	}
	return nil
}

// bootstrap answers session.bootstrap: the project's sessions, attaching
// those asked for, or the preferred one, in their boxes, and handing out the
// data tickets asked for there.
func (c *client) bootstrap(req rexrelay.Request, at int64) {
	var args struct {
		EventScope         string            `json:"event_scope"`
		PreferredSessionID string            `json:"preferred_session_id"`
		AttachSessionIDs   *[]string         `json:"attach_session_ids"`
		DataTickets        []json.RawMessage `json:"data_tickets"`
	}
	if json.Unmarshal(req.Payload, &args) != nil || (args.EventScope != "session" && args.EventScope != "all") || len(args.DataTickets) > 8 {
		c.respond(req.ID, at, nil, errBadRequest)
		return
	}
	boxes, err := c.e.boxes.List(c.callerCtx(), c.caller.projectID)
	if err != nil {
		c.respond(req.ID, at, nil, failure("internal", http.StatusInternalServerError, "could not list the project's discoboxes"))
		return
	}
	c.mu.Lock()
	c.scope = args.EventScope
	c.mu.Unlock()
	sessions := c.e.sessionList(boxes)
	var chosen []string
	if args.AttachSessionIDs != nil {
		seen := map[string]bool{}
		for _, id := range *args.AttachSessionIDs {
			if !seen[id] {
				seen[id] = true
				chosen = append(chosen, id)
			}
		}
	} else if len(sessions) > 0 {
		chosen = []string{sessions[0]["session_id"]}
		for _, s := range sessions {
			if s["session_id"] == args.PreferredSessionID {
				chosen = []string{s["session_id"]}
			}
		}
	}
	attached := make([]json.RawMessage, 0, len(chosen))
	tickets := []json.RawMessage{}
	for _, id := range chosen {
		up, failed := c.upstreamFor(id)
		if failed == errNoSession {
			// An unknown session is skipped, as rex skips it.
			continue
		}
		if failed != nil {
			c.respond(req.ID, at, nil, failed)
			return
		}
		session, sessionTickets, failed := up.bootstrap(args.EventScope, args.DataTickets)
		if failed != nil {
			if args.AttachSessionIDs != nil && failed.Code == "session_not_found" {
				continue
			}
			c.respond(req.ID, at, nil, failed)
			return
		}
		attached = append(attached, session)
		tickets = append(tickets, sessionTickets...)
	}
	result := map[string]any{
		"client_id":     c.id,
		"server_status": c.e.status(c.caller.projectID, len(boxes)),
		"attach_all":    map[string]any{"sessions": sessions},
	}
	if args.AttachSessionIDs != nil {
		result["attached_sessions"] = attached
		result["selected_session"] = nil
	} else if len(attached) > 0 {
		result["selected_session"] = attached[0]
	} else {
		result["selected_session"] = nil
	}
	if args.DataTickets != nil {
		result["data_tickets"] = tickets
	}
	c.respond(req.ID, at, result, nil)
}

// resolve answers target.resolve: a session by the box's name or the end of
// its ID, here; windows and blocks by the box whose session the request is
// scoped to, which resolves them itself.
func (c *client) resolve(req rexrelay.Request, at int64) {
	var args struct {
		Kinds   []string `json:"kinds"`
		Queries []string `json:"queries"`
		Scope   struct {
			Session string `json:"session"`
		} `json:"scope"`
		Context struct {
			SessionID string `json:"session_id"`
		} `json:"context"`
	}
	if json.Unmarshal(req.Payload, &args) != nil {
		c.respond(req.ID, at, nil, errBadRequest)
		return
	}
	boxes, err := c.e.boxes.List(c.callerCtx(), c.caller.projectID)
	if err != nil {
		c.respond(req.ID, at, nil, failure("internal", http.StatusInternalServerError, "could not list the project's discoboxes"))
		return
	}
	matches := make([][]json.RawMessage, len(args.Queries))
	wantSessions, others := false, []string{}
	for _, kind := range args.Kinds {
		if kind == "session" {
			wantSessions = true
		} else {
			others = append(others, kind)
		}
	}
	if wantSessions {
		for i, query := range args.Queries {
			for _, box := range c.e.matchBoxes(boxes, query, args.Context.SessionID) {
				target, err := json.Marshal(sessionTarget{Kind: "session", SessionID: c.e.namedID("session", box.ID), Label: box.Label})
				if err != nil {
					c.respond(req.ID, at, nil, errBadRequest)
					return
				}
				matches[i] = append(matches[i], target)
			}
		}
	}
	// A window or a block is looked for in the session the request is scoped
	// to, else the caller's, as rex looks.
	scoped := args.Context.SessionID
	if args.Scope.Session != "" {
		scoped = ""
		if found := c.e.matchBoxes(boxes, args.Scope.Session, ""); len(found) == 1 {
			scoped = c.e.namedID("session", found[0].ID)
		}
	}
	if len(others) > 0 && scoped != "" {
		if up, failed := c.upstreamFor(scoped); failed == nil {
			found, failed := up.resolve(others, args.Queries)
			if failed != nil {
				c.respond(req.ID, at, nil, failed)
				return
			}
			for i := range matches {
				if i < len(found) {
					matches[i] = append(matches[i], found[i]...)
				}
			}
		}
	}
	results := make([]map[string]any, 0, len(args.Queries))
	for i, query := range args.Queries {
		result := map[string]any{"query": query, "status": "not_found"}
		switch len(matches[i]) {
		case 0:
		case 1:
			result["status"], result["target"] = "resolved", matches[i][0]
		default:
			result["status"], result["candidates"] = "ambiguous", matches[i]
		}
		results = append(results, result)
	}
	c.respond(req.ID, at, map[string]any{"results": results}, nil)
}

// matchBoxes are the boxes a session query names: by its session's ID or
// the end of it, or by the box's name, ignoring case. An empty query names
// the caller's session, or the first.
func (e *Endpoint) matchBoxes(boxes []Box, query, callerSession string) []Box {
	if query == "" {
		for _, box := range boxes {
			if e.namedID("session", box.ID) == callerSession {
				return []Box{box}
			}
		}
		if len(boxes) > 0 {
			return boxes[:1]
		}
		return nil
	}
	var found []Box
	for _, box := range boxes {
		id := e.namedID("session", box.ID)
		if id == query {
			return []Box{box}
		}
		if strings.EqualFold(box.Label, query) || strings.HasSuffix(id, query) {
			found = append(found, box)
		}
	}
	return found
}

// logged reports a failure to reach a box once, at the level it deserves.
func logged(box Box, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	slog.Warn("reach a discobox's Rex route", "sandbox", box.ID, "error", err)
}

// welcome is the endpoint's answer to a client's hello, as rex's.
type welcome struct {
	Type              string        `json:"type"`
	Protocol          string        `json:"protocol"`
	Limits            welcomeLimits `json:"limits"`
	Client            welcomeClient `json:"client"`
	APIRevision       int           `json:"api_revision"`
	APIServerRevision int           `json:"api_server_revision"`
	APIMinRevision    int           `json:"api_min_revision"`
}

type welcomeLimits struct {
	MaxMessageBytes int64 `json:"max_message_bytes"`
}

type welcomeClient struct {
	ID             string `json:"id"`
	ReconnectToken string `json:"reconnect_token"`
	Resumed        bool   `json:"resumed"`
}

func welcomeFor(id, token string, resumed bool) welcome {
	return welcome{
		Type: "welcome", Protocol: rexrelay.ControlProtocol,
		Limits:      welcomeLimits{MaxMessageBytes: maxControl},
		Client:      welcomeClient{ID: id, ReconnectToken: token, Resumed: resumed},
		APIRevision: apiRevision, APIServerRevision: apiRevision, APIMinRevision: apiRevision,
	}
}

// sessionTarget is a session target.resolve matched.
type sessionTarget struct {
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}
