package rexproject

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
)

const (
	// forwardQueue bounds the requests a client has sent one box that wait
	// for its connection: past it, the client's reads wait.
	forwardQueue = 8
	// callWait bounds a call the endpoint makes to a box itself.
	callWait = 30 * time.Second
	// recoverFor is how long a box connection that dropped is dialed again
	// for, to continue its client in the box's rex, before its session is
	// given up as gone.
	recoverFor   = 30 * time.Second
	recoverEvery = 2 * time.Second
)

// upstream is one client's control connection to one box's Rex route, and
// what the box's rex knows the client by: its client and session IDs there,
// which the client is shown as the project's.
type upstream struct {
	c       *client
	box     Box
	session string
	queue   chan queued
	stop    chan struct{}
	stopped sync.Once
	// ctx is the box connection's life: the server's, until close ends it
	// once its close frame is sent. Not the client's, whose end would cut
	// the connection, reads and writes on it, before the frame: the box's
	// rex would then keep the client, and the data streams it opened, as
	// one whose network dropped.
	ctx    context.Context
	cancel context.CancelFunc

	// dial serializes making the connection.
	dial sync.Mutex
	// writing orders the requests written to the box, outside mu: a box
	// slow to take one holds up the next request, not its own answers and
	// events, which the box's reader takes under mu.
	writing sync.Mutex

	mu      sync.Mutex
	conn    *websocket.Conn
	release func()
	// boxSession and boxClient are the box's rex's IDs for the session and
	// the client.
	boxSession, boxClient string
	// token continues the client in the box's rex after a drop.
	token string
	next  int
	// waiting are the requests sent and not answered, by the ID they were
	// sent to the box with.
	waiting map[string]waiter
	// attached is whether the client attached to the box's session.
	attached bool
	// recovering is whether recover runs: one at a time per upstream, so a
	// box failing over and over is dialed again on recover's schedule,
	// never more often. lostAgain is a connection recover made that was
	// lost while it still ran, which it then recovers too.
	recovering, lostAgain bool
	// established is whether connect finished making conn. One lost before
	// it did is connect's failure, which its caller retries.
	established bool
}

type queued struct {
	req rexrelay.Request
	at  int64
}

// waiter is a request waiting for the box's answer: the client's, by its ID
// and when the client sent it, or the endpoint's own, on reply.
type waiter struct {
	clientID string
	at       int64
	method   string
	reply    chan reply
}

type reply struct {
	payload json.RawMessage
	err     *rpcError
}

// errStopped is connect refused because close ended the upstream.
var errStopped = errors.New("the client's connection to the discobox ended")

var errBoxGone = failure("internal", http.StatusBadGateway, "the discobox's Rex connection dropped; the call may or may not have run")

func newUpstream(c *client, box Box) *upstream {
	ctx, cancel := context.WithCancel(c.e.ctx)
	u := &upstream{
		c: c, box: box, session: c.e.namedID("session", box.ID),
		queue: make(chan queued, forwardQueue), stop: make(chan struct{}), waiting: map[string]waiter{},
		ctx: ctx, cancel: cancel,
	}
	go u.run()
	return u
}

// run sends the client's requests to the box in the order the client sent
// them, as rex runs some of them in order.
func (u *upstream) run() {
	for {
		select {
		case <-u.stop:
			return
		case <-u.c.ctx.Done():
			return
		case q := <-u.queue:
			u.send(q)
		}
	}
}

// forward sends a client's request on to the box.
func (u *upstream) forward(req rexrelay.Request, at int64) {
	select {
	case u.queue <- queued{req: req, at: at}:
	case <-u.stop:
		u.c.respond(req.ID, at, nil, errBoxGone)
	case <-u.c.ctx.Done():
	}
}

func (u *upstream) send(q queued) {
	if err := u.connect(true); err != nil {
		u.c.respond(q.req.ID, q.at, nil, unreached(u.box, err))
		return
	}
	if err := u.write(q.req.Method, q.req.Payload, waiter{clientID: q.req.ID, at: q.at, method: q.req.Method}); err != nil {
		u.c.respond(q.req.ID, q.at, nil, err)
	}
}

// call makes a request of the box on the endpoint's own behalf, and returns
// its answer as the box gave it.
func (u *upstream) call(method string, payload any) (json.RawMessage, *rpcError) {
	if err := u.connect(true); err != nil {
		return nil, unreached(u.box, err)
	}
	return u.callRaw(method, payload)
}

// write sends one request to the box, its IDs made the box's, under an ID of
// the endpoint's: the client's and the endpoint's own requests share the
// connection.
func (u *upstream) write(method string, payload json.RawMessage, w waiter) *rpcError {
	u.writing.Lock()
	defer u.writing.Unlock()
	u.mu.Lock()
	conn := u.conn
	if conn == nil {
		u.mu.Unlock()
		return errBoxGone
	}
	toBox := map[string]string{u.session: u.boxSession, u.c.id: u.boxClient}
	payload, err := rewrite(payload, toBox, nil, "")
	if err != nil {
		u.mu.Unlock()
		return errBadRequest
	}
	u.next++
	id := fmt.Sprintf("discobox-%d", u.next)
	message := rexrelay.Request{Type: "request", ID: id, Method: method, Payload: payload}
	data, err := json.Marshal(message)
	if err != nil {
		u.mu.Unlock()
		return errBadRequest
	}
	u.waiting[id] = w
	u.mu.Unlock()
	// A box that takes no request for writeWait loses the connection, which
	// is recovered as one that dropped.
	ctx, cancel := context.WithTimeout(u.ctx, writeWait)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		u.mu.Lock()
		_, unanswered := u.waiting[id]
		delete(u.waiting, id)
		u.mu.Unlock()
		if !unanswered {
			// The connection was discarded meanwhile, which answered it.
			return nil
		}
		return errBoxGone
	}
	return nil
}

// connect makes the connection to the box's Rex route if there is none, and
// learns the box's session: it has one, the one its agent made. With start,
// a stopped box is started, for a client's request; without, only a running
// box is reached, for the endpoint's own reconnect.
func (u *upstream) connect(start bool) error {
	u.dial.Lock()
	defer u.dial.Unlock()
	if u.isStopped() {
		return errStopped
	}
	u.mu.Lock()
	up, token := u.conn != nil, u.token
	u.mu.Unlock()
	if up {
		return nil
	}
	// The dial, and the sandbox lease it takes, are under the connection's
	// own life, not the client's: one made under the client's is cut when
	// the client ends, before close sends its frame. Its own context is
	// canceled should close stop the upstream while the dial runs, before
	// the box's rex has a client to keep; past the dial, a connection this
	// is still making is this to close (close waits for it), with its frame
	// once rex has its hello. So the watcher of the dial returns before the
	// hello, and cancels nothing after it.
	life, err := u.c.actAs(u.ctx)
	if err != nil {
		return accessError{err}
	}
	ctx, cancel := context.WithCancel(life)
	dialed, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-u.stop:
			cancel()
		case <-dialed:
		}
	}()
	conn, release, err := u.c.e.boxes.Dial(ctx, u.c.caller.projectID, u.box.ID, rexrelay.ControlPath, []string{rexrelay.ControlProtocol}, start)
	close(dialed)
	// The watcher may first run after both channels closed, and pick either:
	// wait for it, so ctx.Err below says whether it canceled.
	<-watched
	if err != nil {
		cancel()
		return err
	}
	done := func() { release(); cancel() }
	if ctx.Err() != nil {
		// The dial returned its connection although it was canceled. The
		// connection ends with ctx, without a close frame, so it is dropped
		// before the hello and the box's rex makes no client of it.
		_ = conn.CloseNow()
		done()
		return errStopped
	}
	welcome, err := hello(ctx, conn, token)
	if err != nil {
		_ = conn.CloseNow()
		done()
		return err
	}
	u.mu.Lock()
	if u.isStopped() {
		// close stopped the upstream while this made the connection: it
		// took none to close, so this one is closed here.
		u.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		done()
		return errStopped
	}
	u.conn, u.release = conn, done
	u.boxClient, u.token = welcome.Client.ID, welcome.Client.ReconnectToken
	u.mu.Unlock()
	go u.read(conn)

	// A connection this fails to make is discarded, not lost: whoever
	// called connect retries it, recover on its own schedule, so a box whose
	// rex answers its hello and then fails starts no recovery of its own.
	listed, failed := u.callRaw("session.list", nil)
	if failed != nil {
		u.discard(conn)
		return fmt.Errorf("list the box's sessions: %s", failed.Message)
	}
	var list struct {
		Sessions []struct {
			ID string `json:"session_id"`
		} `json:"sessions"`
	}
	if json.Unmarshal(listed, &list) != nil || len(list.Sessions) == 0 {
		u.discard(conn)
		return errors.New("the discobox's Rex server has no session yet")
	}
	u.mu.Lock()
	u.boxSession = list.Sessions[0].ID
	u.mu.Unlock()
	u.c.mu.Lock()
	scope := u.c.scope
	u.c.mu.Unlock()
	if scope != "" {
		// The client may call any of its sessions, as attach_all lets it.
		if _, failed := u.callRaw("session.attach_all", map[string]any{"event_scope": scope}); failed != nil {
			u.discard(conn)
			return errors.New(failed.Message)
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.conn != conn {
		return errors.New("the discobox's Rex connection dropped")
	}
	u.established = true
	return nil
}

// accessError is connect refused for want of access to the project, not
// for the box: actAs's error.
type accessError struct{ error }

func (e accessError) Unwrap() error { return e.error }

// unreached is how a client is answered when connect failed.
func unreached(box Box, err error) *rpcError {
	var denied accessError
	if errors.As(err, &denied) {
		return accessFailure(denied.error)
	}
	logged(box, err)
	return failure("conflict", http.StatusConflict, "the discobox's Rex server could not be reached")
}

// callRaw is call on the connection as it is, which connect uses while it
// makes it. It waits on the connection's life, not the client's: a client
// that ends while connect waits here leaves the connection to close, which
// sends its frame, rather than to connect's discard, which would drop it.
func (u *upstream) callRaw(method string, payload any) (json.RawMessage, *rpcError) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, errBadRequest
	}
	answer := make(chan reply, 1)
	if failed := u.write(method, data, waiter{method: method, reply: answer}); failed != nil {
		return nil, failed
	}
	select {
	case r := <-answer:
		return r.payload, r.err
	case <-time.After(callWait):
		return nil, failure("timeout", http.StatusGatewayTimeout, "the discobox's Rex server did not answer")
	case <-u.ctx.Done():
		return nil, errBoxGone
	}
}

type welcomeMessage struct {
	Type        string `json:"type"`
	APIRevision int    `json:"api_revision"`
	Client      struct {
		ID             string `json:"id"`
		ReconnectToken string `json:"reconnect_token"`
		Resumed        bool   `json:"resumed"`
	} `json:"client"`
}

// hello makes a control connection's handshake with a box's rex, at the
// endpoint's revision, continuing the client token names when it is set.
func hello(ctx context.Context, conn *websocket.Conn, token string) (welcomeMessage, error) {
	conn.SetReadLimit(maxControl)
	message := map[string]any{
		"type": "hello", "api_revision": apiRevision, "api_min_revision": apiRevision,
		"client": map[string]any{"kind": "other", "name": "discobox"},
	}
	if token != "" {
		message["reconnect_token"] = token
	}
	data, err := json.Marshal(message)
	if err != nil {
		return welcomeMessage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, handshakeWait)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		return welcomeMessage{}, err
	}
	_, answer, err := conn.Read(ctx)
	if err != nil {
		return welcomeMessage{}, err
	}
	var welcome welcomeMessage
	if json.Unmarshal(answer, &welcome) != nil || welcome.Type != "welcome" {
		return welcomeMessage{}, fmt.Errorf("the box's rex answered its hello with %.200q", answer)
	}
	if welcome.APIRevision != apiRevision {
		return welcomeMessage{}, fmt.Errorf("the box's rex speaks API revision %d, not %d", welcome.APIRevision, apiRevision)
	}
	return welcome, nil
}

// read takes the box's answers and events until its connection ends.
func (u *upstream) read(conn *websocket.Conn) {
	for {
		_, message, err := conn.Read(u.ctx)
		if err != nil {
			u.lost(conn, err)
			return
		}
		var frame struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			Payload json.RawMessage `json:"payload"`
			Error   *rpcError       `json:"error"`
		}
		if json.Unmarshal(message, &frame) != nil {
			continue
		}
		switch frame.Type {
		case "response":
			u.answer(frame.ID, frame.Payload, frame.Error)
		case "event":
			payload, err := u.toClient(frame.Payload)
			if err == nil {
				u.c.event(payload)
			}
		}
	}
}

// toClient is a box's message as the client is shown it: the box's session
// and client IDs the project's, and the box's session labeled with its name.
// A message naming any session but the box's own is errForeign, and is not
// shown.
func (u *upstream) toClient(payload json.RawMessage) (json.RawMessage, error) {
	u.mu.Lock()
	ids := map[string]string{u.boxSession: u.session, u.boxClient: u.c.id}
	u.mu.Unlock()
	return rewrite(payload, ids, map[string]string{u.session: u.box.Label}, u.session)
}

// answer hands the box's answer to whoever asked.
func (u *upstream) answer(id string, payload json.RawMessage, failed *rpcError) {
	u.mu.Lock()
	w, ok := u.waiting[id]
	delete(u.waiting, id)
	if ok && failed == nil {
		switch w.method {
		case "session.attach", "session.bootstrap":
			u.attached = true
		case "session.detach":
			u.attached = false
		}
	}
	u.mu.Unlock()
	if !ok {
		return
	}
	if w.reply != nil {
		w.reply <- reply{payload: payload, err: failed}
		return
	}
	if failed == nil && len(payload) > 0 {
		rewritten, err := u.toClient(payload)
		if err == nil {
			rewritten, err = u.issueTickets(rewritten)
		}
		if err != nil {
			u.c.respond(w.clientID, w.at, nil, failure("internal", http.StatusBadGateway, "the discobox's Rex server answered with what could not be read"))
			return
		}
		payload = rewritten
	}
	u.c.respond(w.clientID, w.at, payload, failed)
}

// lost ends a connection to the box that ended: every request waiting on it
// is answered as gone, and the box is dialed again, to continue the client
// there, unless recover already runs, which then dials it again itself.
func (u *upstream) lost(conn *websocket.Conn, cause error) {
	attached, established, ok := u.discard(conn)
	if !ok || !established {
		return
	}
	select {
	case <-u.stop:
		return
	case <-u.c.ctx.Done():
		return
	default:
	}
	logged(u.box, cause)
	u.mu.Lock()
	if u.recovering {
		u.lostAgain = true
		u.mu.Unlock()
		return
	}
	u.recovering = true
	u.mu.Unlock()
	go u.recover(attached)
}

// discard ends a connection to the box: every request waiting on it is
// answered as gone. It reports whether the client was attached to the
// box's session on it, whether connect had finished making it, and false
// when conn is no longer the upstream's, or close has stopped the upstream.
func (u *upstream) discard(conn *websocket.Conn) (attached, established, ok bool) {
	u.mu.Lock()
	if u.conn != conn || u.isStopped() {
		// Another connection's, or close's: close, which has stopped the
		// upstream before it takes the connection, ends it with its frame.
		u.mu.Unlock()
		return false, false, false
	}
	_ = conn.CloseNow()
	u.conn = nil
	established = u.established
	u.established = false
	release := u.release
	u.release = nil
	waiting := u.waiting
	u.waiting = map[string]waiter{}
	attached = u.attached
	u.mu.Unlock()
	if release != nil {
		release()
	}
	for _, w := range waiting {
		if w.reply != nil {
			w.reply <- reply{err: errBoxGone}
		} else {
			u.c.respond(w.clientID, w.at, nil, errBoxGone)
		}
	}
	return attached, established, true
}

// recover dials the box again after its connection dropped. A box whose rex
// still holds the client continues it, with what happened meanwhile lost, as
// rex loses it for a client of its own. One whose rex does not, as after it
// restarted, has a new session the client must attach to again, so the
// client is told its session went and came back. A connection it made that
// is lost before it returns it recovers again.
func (u *upstream) recover(attached bool) {
	for {
		u.recoverOnce(attached)
		u.mu.Lock()
		again := u.lostAgain && u.c.ctx.Err() == nil && !u.isStopped()
		u.lostAgain = false
		u.recovering = again
		attached = u.attached
		u.mu.Unlock()
		if !again {
			return
		}
	}
}

func (u *upstream) recoverOnce(attached bool) {
	by := time.Now().Add(recoverFor)
	for {
		// A box whose connection dropped most often stopped: it is not
		// started again for a client that left it open.
		err := u.connect(false)
		if err == nil {
			break
		}
		if time.Now().After(by) {
			u.gone(attached, false)
			return
		}
		select {
		case <-u.stop:
			return
		case <-u.c.ctx.Done():
			return
		case <-time.After(recoverEvery):
		}
	}
	// The box's rex continued a client it kept, attached as it was, or
	// made a new one, attached to nothing.
	if attached && !u.stillAttached() {
		u.gone(attached, true)
	}
}

// stillAttached asks the box's rex whether the client is attached to its
// session: true of a client it continued.
func (u *upstream) stillAttached() bool {
	payload, failed := u.callRaw("session.list_clients", map[string]any{"session_id": u.session})
	if failed != nil {
		return false
	}
	var clients struct {
		Clients []struct {
			ID string `json:"client_id"`
		} `json:"clients"`
	}
	if json.Unmarshal(payload, &clients) != nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, client := range clients.Clients {
		if client.ID == u.boxClient {
			return true
		}
	}
	return false
}

// gone tells the client its session went, and came back when the box is
// still reached, so it attaches to it again.
func (u *upstream) gone(attached, back bool) {
	u.mu.Lock()
	u.attached = false
	u.mu.Unlock()
	if !attached {
		return
	}
	type session struct {
		SessionID string `json:"session_id"`
		Label     string `json:"label,omitempty"`
	}
	type event[T any] struct {
		Type    string `json:"type"`
		Payload T      `json:"payload"`
	}
	if destroyed, err := json.Marshal(event[session]{Type: "session_destroyed", Payload: session{SessionID: u.session}}); err == nil {
		u.c.event(destroyed)
	}
	if !back {
		return
	}
	type created struct {
		Session session `json:"session"`
	}
	if message, err := json.Marshal(event[created]{Type: "session_created", Payload: created{Session: session{SessionID: u.session, Label: u.box.Label}}}); err == nil {
		u.c.event(message)
	}
}

// isStopped is whether close ended the upstream.
func (u *upstream) isStopped() bool {
	select {
	case <-u.stop:
		return true
	default:
		return false
	}
}

// close ends the connection to the box with a close frame: the box's rex
// ends the client, and the data streams it opened. The handshake runs
// beside its caller, so a box slow to answer holds up no client's end; the
// connection's life ends after it.
func (u *upstream) close() {
	u.stopped.Do(func() { close(u.stop) })
	u.mu.Lock()
	conn, release := u.conn, u.release
	u.conn, u.release = nil, nil
	u.mu.Unlock()
	go func() {
		defer u.cancel()
		if conn != nil {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		} else {
			// A connect still making a connection closes it itself, under
			// the life this would end.
			u.dial.Lock()
			u.dial.Unlock() //nolint:staticcheck // waits for connect to finish
		}
		if release != nil {
			release()
		}
	}()
}

// bootstrap attaches the client to the box's session, with its view, and
// the data tickets filters ask for in it, as the client is shown them.
func (u *upstream) bootstrap(scope string, filters []json.RawMessage) (json.RawMessage, []json.RawMessage, *rpcError) {
	if err := u.connect(true); err != nil {
		return nil, nil, unreached(u.box, err)
	}
	u.mu.Lock()
	boxSession := u.boxSession
	u.mu.Unlock()
	args := map[string]any{"event_scope": scope, "attach_session_ids": []string{boxSession}}
	if filters != nil {
		args["data_tickets"] = filters
	}
	payload, failed := u.call("session.bootstrap", args)
	if failed != nil {
		return nil, nil, failed
	}
	payload, err := u.toClient(payload)
	if err == nil {
		payload, err = u.issueTickets(payload)
	}
	var result struct {
		Attached []json.RawMessage `json:"attached_sessions"`
		Tickets  []json.RawMessage `json:"data_tickets"`
	}
	if err != nil || json.Unmarshal(payload, &result) != nil {
		return nil, nil, failure("internal", http.StatusBadGateway, "the discobox's Rex server answered with what could not be read")
	}
	if len(result.Attached) == 0 {
		return nil, nil, errNoSession
	}
	u.mu.Lock()
	u.attached = true
	u.mu.Unlock()
	return result.Attached[0], result.Tickets, nil
}

// resolve resolves queries of kinds in the box's session, each query's
// matches as the client is shown them.
func (u *upstream) resolve(kinds, queries []string) ([][]json.RawMessage, *rpcError) {
	payload, failed := u.call("target.resolve", map[string]any{
		"kinds": kinds, "queries": queries, "scope": map[string]any{"session": u.session},
	})
	if failed != nil {
		return nil, failed
	}
	payload, err := u.toClient(payload)
	var result struct {
		Results []struct {
			Target     json.RawMessage   `json:"target"`
			Candidates []json.RawMessage `json:"candidates"`
		} `json:"results"`
	}
	if err != nil || json.Unmarshal(payload, &result) != nil {
		return nil, failure("internal", http.StatusBadGateway, "the discobox's Rex server answered with what could not be read")
	}
	matches := make([][]json.RawMessage, len(result.Results))
	for i, r := range result.Results {
		if len(r.Target) > 0 && string(r.Target) != "null" {
			matches[i] = append(matches[i], r.Target)
		}
		matches[i] = append(matches[i], r.Candidates...)
	}
	return matches, nil
}
