package rexproject

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

// members is a project's membership as the server's project authorization
// reads it, which a test changes while clients are connected.
type members struct {
	mu    sync.Mutex
	users map[string]map[string]bool
}

func newMembers(project string, users ...string) *members {
	m := &members{users: map[string]map[string]bool{project: {}}}
	for _, user := range users {
		m.users[project][user] = true
	}
	return m
}

func (m *members) set(project, user string, member bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.users[project][user] = member
}

// refusedError is a refusal, as auth.ProjectAuthorizer.Member makes one.
type refusedError struct{}

func (refusedError) Error() string   { return "project access denied" }
func (refusedError) StatusCode() int { return http.StatusForbidden }

func (m *members) Member(_ context.Context, projectID string, principal auth.Principal) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.users[projectID][principal.UserID] {
		return refusedError{}
	}
	return nil
}

// fakeRex is a box's rex as the endpoint reaches it: it welcomes a hello,
// lists one session, or none once noSession is set, and answers any other
// request with an empty payload, a session.view with a flood of events
// first while flood is set. It welcomes a data hello too, and then holds
// the stream.
type fakeRex struct {
	t         *testing.T
	url       string
	noSession atomic.Bool
	flood     atomic.Bool
	stall     atomic.Bool
	// slowList delays its answer to session.list, the first call connect
	// makes once the hello is answered, and slowHello its welcome.
	slowList, slowHello atomic.Bool

	mu    sync.Mutex
	dials []string
	conns []*websocket.Conn
	// hellos counts the control connections it read a hello on: each is a
	// client of its own, which a connection abandoned before its hello is
	// not.
	hellos int
	// closes are the close statuses its control connections ended with,
	// websocket.CloseStatus's -1 for one that dropped.
	closes []websocket.StatusCode
	// ended counts the control connections it is done with, hello or not.
	ended int
}

func newFakeRex(t *testing.T) *fakeRex {
	f := &fakeRex{t: t}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	f.url = "ws" + strings.TrimPrefix(server.URL, "http")
	return f
}

func (f *fakeRex) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{rexrelay.ControlProtocol, rexrelay.TerminalDataProtocol}})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	ctx := r.Context()
	if conn.Subprotocol() == rexrelay.TerminalDataProtocol {
		f.serveData(ctx, conn)
		return
	}
	f.mu.Lock()
	f.conns = append(f.conns, conn)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.ended++
		f.mu.Unlock()
	}()
	if _, _, err := conn.Read(ctx); err != nil {
		return
	}
	f.mu.Lock()
	f.hellos++
	f.mu.Unlock()
	if f.slowHello.Load() {
		time.Sleep(time.Second)
	}
	welcome := `{"type":"welcome","api_revision":31,"client":{"id":"client:box","reconnect_token":"token"}}`
	if conn.Write(ctx, websocket.MessageText, []byte(welcome)) != nil {
		f.mu.Lock()
		f.closes = append(f.closes, -1)
		f.mu.Unlock()
		return
	}
	for {
		_, message, err := conn.Read(ctx)
		if err != nil {
			f.mu.Lock()
			f.closes = append(f.closes, websocket.CloseStatus(err))
			f.mu.Unlock()
			return
		}
		var req struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(message, &req) != nil {
			return
		}
		payload := map[string]any{}
		if req.Method == "session.list" && f.slowList.Load() {
			time.Sleep(time.Second)
		}
		if req.Method == "session.list" {
			sessions := []any{map[string]any{"session_id": "session:box"}}
			if f.noSession.Load() {
				sessions = []any{}
			}
			payload["sessions"] = sessions
		}
		if req.Method == "session.bootstrap" {
			payload["attached_sessions"] = []any{map[string]any{"session_id": "session:box", "label": "sbx"}}
		}
		if req.Method == "session.view" && f.stall.Load() {
			// It takes no more requests, and sends events, from once the
			// endpoint's writes to it have backed up.
			stalled := []byte(`{"type":"event","payload":{"type":"stalled"}}`)
			time.Sleep(1500 * time.Millisecond)
			for {
				time.Sleep(100 * time.Millisecond)
				if conn.Write(ctx, websocket.MessageText, stalled) != nil {
					return
				}
			}
		}
		if req.Method == "session.view" && f.flood.Load() {
			// Events until the endpoint stops taking them: a client that
			// does not read backs them up to the endpoint's write to it.
			event := []byte(`{"type":"event","payload":{"type":"output","data":"` + strings.Repeat("x", 64<<10) + `"}}`)
			for {
				if conn.Write(ctx, websocket.MessageText, event) != nil {
					return
				}
			}
		}
		data, err := json.Marshal(map[string]any{"type": "response", "id": req.ID, "payload": payload})
		if err != nil {
			return
		}
		if conn.Write(ctx, websocket.MessageText, data) != nil {
			return
		}
	}
}

// serveData welcomes a data hello and holds the stream until it ends.
func (f *fakeRex) serveData(ctx context.Context, conn *websocket.Conn) {
	if _, _, err := conn.Read(ctx); err != nil {
		return
	}
	welcome := make([]byte, welcomeSize)
	welcome[0] = dataWelcome
	if conn.Write(ctx, websocket.MessageBinary, welcome) != nil {
		return
	}
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
	}
}

// left waits until n of the fake's control connections have ended, and
// checks each ended with a close frame of status, as a client that left
// closes it, not one that dropped.
func (f *fakeRex) left(n int, status websocket.StatusCode, what string) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.mu.Lock()
		closes := append([]websocket.StatusCode(nil), f.closes...)
		f.mu.Unlock()
		if len(closes) >= n {
			for _, got := range closes {
				if got != status {
					f.t.Fatalf("%s: the box's rex saw its connections end with %v, want each %d", what, closes, status)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%s: the box's rex saw %d of %d connections end: %v", what, len(closes), n, closes)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// everyClientLeft waits until every control connection the fake read a
// hello on has ended, and checks each ended with a close frame of status.
// A connection abandoned before its hello made no client, so it is not
// waited for.
func (f *fakeRex) everyClientLeft(status websocket.StatusCode, what string) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	settled := time.Time{}
	for {
		f.mu.Lock()
		closes := append([]websocket.StatusCode(nil), f.closes...)
		hellos, accepted := f.hellos, len(f.conns)
		f.mu.Unlock()
		for _, got := range closes {
			if got != status {
				f.t.Fatalf("%s: the box's rex saw its connections end with %v, want each %d", what, closes, status)
			}
		}
		switch {
		case hellos == 0 || len(closes) < hellos:
			settled = time.Time{}
		case settled.IsZero():
			settled = time.Now()
		case time.Since(settled) > 300*time.Millisecond:
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%s: the box's rex saw %d of %d clients end (%d connections): %v", what, len(closes), hellos, accepted, closes)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitFor waits until done, called with f.mu held, is true.
func (f *fakeRex) waitFor(what string, done func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.mu.Lock()
		ok := done()
		f.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// dropAll drops every connection to the fake, as a box's rex restarting
// does.
func (f *fakeRex) dropAll() {
	f.mu.Lock()
	conns := f.conns
	f.conns = nil
	f.mu.Unlock()
	for _, conn := range conns {
		_ = conn.CloseNow()
	}
}

func (f *fakeRex) dialed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dials...)
}

// rexBoxes is a project's boxes, each reached at the same fake rex.
type rexBoxes struct {
	rex   *fakeRex
	mu    sync.Mutex
	boxes []Box
	lists atomic.Int32
}

func (b *rexBoxes) add(box Box) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.boxes = append(b.boxes, box)
}

func (b *rexBoxes) List(context.Context, string) ([]Box, error) {
	b.lists.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Box(nil), b.boxes...), nil
}

func (b *rexBoxes) Dial(ctx context.Context, _, sandboxID, _ string, protocols []string, _ bool) (*websocket.Conn, func(), error) {
	b.rex.mu.Lock()
	b.rex.dials = append(b.rex.dials, sandboxID)
	b.rex.mu.Unlock()
	conn, response, err := websocket.Dial(ctx, b.rex.url, &websocket.DialOptions{Subprotocols: protocols})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return nil, nil, err
	}
	// As SandboxBoxes's does: the connection rides a sandbox lease and a
	// pool tunnel taken under ctx, and ends with it.
	stop := context.AfterFunc(ctx, func() { _ = conn.CloseNow() })
	return conn, func() { stop() }, nil
}

// serveEndpoint serves an endpoint over boxes, admitting the callers
// members does, as the X-Test-User header names them.
func serveEndpoint(t *testing.T, boxes Boxes, access Access) (*Endpoint, string) {
	t.Helper()
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal := auth.Principal{Type: auth.PrincipalTypeUser, UserID: r.Header.Get("X-Test-User")}
			if expires := r.Header.Get("X-Test-Expires"); expires != "" {
				principal.Expires, _ = time.Parse(time.RFC3339Nano, expires)
			}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
		})
	})
	e := New(t.Context(), boxes, access)
	e.RegisterRoutes(router)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return e, server.URL + "/api/rex/proj_a"
}

// sessionOf is the project session ID of the listing's box labeled label.
func sessionOf(t *testing.T, c *control, label string) string {
	t.Helper()
	for _, s := range payloadOf(t, c.call("session.list", nil))["sessions"].([]any) {
		if session := s.(map[string]any); session["label"] == label {
			return session["session_id"].(string)
		}
	}
	t.Fatalf("no session labeled %q", label)
	return ""
}

// closedFor waits for the endpoint to end c's connection, and returns the
// close status it gave.
func closedFor(t *testing.T, c *control) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		if _, _, err := c.conn.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the endpoint kept the connection open")
			}
			return websocket.CloseStatus(err)
		}
	}
}

// A client outlives the request that admitted it, so the endpoint asks the
// project's authorization again for everything it does for the client. Once
// its user leaves the project, the client lists no box and reaches none,
// the boxes made since included, and is ended with the box connections it
// held, at its next box list or dial, or the next re-check, whichever comes
// first.
// Ended, it is not resumed.
func TestAClientWhoseUserLeftTheProjectReachesNoBox(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	access := newMembers("proj_a", "usr_a")
	_, endpoint := serveEndpoint(t, boxes, access)

	// At its next request.
	c, welcome := dialControl(t, endpoint, "usr_a", "", "")
	one := sessionOf(t, c, "one")
	payloadOf(t, c.call("session.describe_block", map[string]any{"session_id": one, "block_id": "block:x"}))
	if got := rex.dialed(); len(got) != 1 {
		t.Fatalf("dialed %v, want the one box", got)
	}
	access.set("proj_a", "usr_a", false)
	boxes.add(Box{ID: "sbx_two", Label: "two"})
	lists := boxes.lists.Load()
	if err := c.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"request","id":"after","method":"session.list"}`)); err != nil {
		t.Fatal(err)
	}
	if status := closedFor(t, c); status != websocket.StatusPolicyViolation {
		t.Fatalf("closed with %d, want %d", status, websocket.StatusPolicyViolation)
	}
	if boxes.lists.Load() != lists || len(rex.dialed()) != 1 {
		t.Fatalf("a client whose user left listed or dialed the project's boxes: %v", rex.dialed())
	}
	rex.left(1, websocket.StatusNormalClosure, "a revoked client")
	waitClosed(t, rex, "the box connection of a client whose user left")

	// The user, back in the project, reconnects: a new client, not the one
	// ended.
	access.set("proj_a", "usr_a", true)
	token := welcome["client"].(map[string]any)["reconnect_token"].(string)
	again, rewelcome := dialControl(t, endpoint, "usr_a", "", token)
	if rewelcome["client"].(map[string]any)["resumed"] != false {
		t.Fatalf("an ended client was resumed: %v", rewelcome)
	}
	_ = again.conn.CloseNow()
}

// A client that sends nothing is ended by the endpoint's periodic re-check,
// the box connections it held with it.
func TestTheRecheckEndsAClientWhoseUserLeft(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	access := newMembers("proj_a", "usr_a", "usr_b")
	e, endpoint := serveEndpoint(t, boxes, access)

	stays, _ := dialControl(t, endpoint, "usr_b", "", "")
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	payloadOf(t, c.call("session.describe_block", map[string]any{"session_id": sessionOf(t, c, "one"), "block_id": "block:x"}))

	e.recheckClients()
	payloadOf(t, c.call("session.list", nil))
	access.set("proj_a", "usr_a", false)
	e.recheckClients()
	if status := closedFor(t, c); status != websocket.StatusPolicyViolation {
		t.Fatalf("closed with %d, want %d", status, websocket.StatusPolicyViolation)
	}
	waitClosed(t, rex, "the box connection of a client whose user left")
	// A member's client is left as it was.
	payloadOf(t, stays.call("session.list", nil))
}

// A check that cannot answer ends no client: a database that blinks must
// not end every Rex client. The client's next act is refused all the same.
func TestARecheckThatCannotAnswerEndsNoClient(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	failing := &switchedAccess{members: newMembers("proj_a", "usr_a")}
	e, endpoint := serveEndpoint(t, boxes, failing)
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	failing.fail.Store(true)
	e.recheckClients()
	response := c.call("session.list", nil)
	if response["error"] == nil {
		t.Fatalf("a list the endpoint could not check access for was answered: %v", response)
	}
	failing.fail.Store(false)
	payloadOf(t, c.call("session.list", nil))
}

// waitClosed waits until the fake rex holds no open connection.
func waitClosed(t *testing.T, rex *fakeRex, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rex.mu.Lock()
		open := 0
		for _, conn := range rex.conns {
			if conn.Ping(t.Context()) == nil {
				open++
			}
		}
		rex.mu.Unlock()
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is still open", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A box whose rex answers the endpoint's hello and then has no session, as
// one restarting does, is dialed again on recover's schedule, by one
// recovery: a failed connect starts none of its own.
func TestABoxFailingAfterItsHelloIsRecoveredOnce(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	_, endpoint := serveEndpoint(t, boxes, newMembers("proj_a", "usr_a"))
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	payloadOf(t, c.call("session.describe_block", map[string]any{"session_id": sessionOf(t, c, "one"), "block_id": "block:x"}))

	rex.noSession.Store(true)
	rex.dropAll()
	time.Sleep(recoverEvery + recoverEvery/2)
	// The first dial, then the recovery's: at once, and one recoverEvery
	// later.
	if dials := len(rex.dialed()); dials > 3 {
		t.Fatalf("the box was dialed %d times in %s; want at most 3", dials, recoverEvery+recoverEvery/2)
	}
}

// A connection lasts no longer than the credential it was made with, a
// discobot assertion's expiry: it drops then, as one that lost its network
// does, and the client resumes with a new one.
func TestAConnectionEndsWithItsCredential(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	_, endpoint := serveEndpoint(t, boxes, newMembers("proj_a", "usr_a"))
	url := "ws" + strings.TrimPrefix(endpoint, "http") + "/api/control"
	expires := time.Now().Add(time.Second)
	conn, response, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{
		Subprotocols: []string{rexrelay.ControlProtocol},
		HTTPHeader:   http.Header{"X-Test-User": {"usr_a"}, "X-Test-Expires": {expires.Format(time.RFC3339Nano)}},
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	c := &control{t: t, conn: conn}
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"hello","api_revision":31}`)); err != nil {
		t.Fatal(err)
	}
	_, answer, err := conn.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var welcome map[string]any
	if err := json.Unmarshal(answer, &welcome); err != nil {
		t.Fatal(err)
	}
	payloadOf(t, c.call("session.list", nil))
	if status := closedFor(t, c); status == websocket.StatusPolicyViolation || status == websocket.StatusNormalClosure {
		t.Fatalf("the expired connection was ended with %d, which a client does not resume from", status)
	}
	if time.Now().Before(expires) {
		t.Fatal("the connection dropped before its credential expired")
	}
	token := welcome["client"].(map[string]any)["reconnect_token"].(string)
	_, rewelcome := dialControl(t, endpoint, "usr_a", "", token)
	if rewelcome["client"].(map[string]any)["resumed"] != true {
		t.Fatalf("a client reconnecting with a new credential was not resumed: %v", rewelcome)
	}
}

// A request sent on to a box the client already reached lists and dials
// nothing, so it asks the project's authorization again once the client's
// last answer is older than staleAfter: a user who left is ended there, and
// a check that cannot answer refuses it until it can.
func TestARequestToABoxAlreadyReachedIsCheckedOnceStale(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	access := &switchedAccess{members: newMembers("proj_a", "usr_a")}
	e, endpoint := serveEndpoint(t, boxes, access)
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	one := sessionOf(t, c, "one")
	describe := map[string]any{"session_id": one, "block_id": "block:x"}
	payloadOf(t, c.call("session.describe_block", describe))
	stale := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		for held := range e.clients {
			held.mu.Lock()
			held.checked = time.Now().Add(-staleAfter - time.Second)
			held.mu.Unlock()
		}
	}

	// A check that cannot answer refuses the request, and ends nothing.
	stale()
	access.fail.Store(true)
	if response := c.call("session.describe_block", describe); response["error"] == nil {
		t.Fatalf("a request whose access could not be checked went on to the box: %v", response)
	}
	access.fail.Store(false)
	payloadOf(t, c.call("session.describe_block", describe))

	// Within staleAfter of an answer, a removed user's request still goes
	// on; the re-check ends the client within recheckEvery. Past it, the
	// request itself ends it.
	access.members.set("proj_a", "usr_a", false)
	stale()
	if err := c.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"request","id":"after","method":"session.describe_block","payload":{"session_id":"`+one+`","block_id":"block:x"}}`)); err != nil {
		t.Fatal(err)
	}
	if status := closedFor(t, c); status != websocket.StatusPolicyViolation {
		t.Fatalf("closed with %d, want %d", status, websocket.StatusPolicyViolation)
	}
	waitClosed(t, rex, "the box connection of a client whose user left")
}

// switchedAccess is members, or a check that cannot answer while fail is
// set.
type switchedAccess struct {
	members *members
	fail    atomic.Bool
}

func (s *switchedAccess) Member(ctx context.Context, projectID string, principal auth.Principal) error {
	if s.fail.Load() {
		return errors.New("the database did not answer")
	}
	return s.members.Member(ctx, projectID, principal)
}

// A client that ends closes each box connection it holds with a close
// frame, so the box's rex ends its client there, and the data streams it
// opened, at once: not one dropped, which rex keeps for a reconnect.
func TestAClientThatEndsLeavesEachBox(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex}
	const reached = 8
	for i := range reached {
		boxes.add(Box{ID: fmt.Sprintf("sbx_%d", i), Label: fmt.Sprintf("box-%d", i)})
	}
	_, endpoint := serveEndpoint(t, boxes, newMembers("proj_a", "usr_a"))
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	for i := range reached {
		payloadOf(t, c.call("session.describe_block", map[string]any{"session_id": sessionOf(t, c, fmt.Sprintf("box-%d", i)), "block_id": "block:x"}))
	}
	if err := c.conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	rex.left(reached, websocket.StatusNormalClosure, "a client that closed its connection")
}

// A revoked client's caller's data streams through the endpoint end with
// it, whatever the box's rex does with them.
func TestARevokedCallersDataStreamsEnd(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	access := newMembers("proj_a", "usr_a")
	e, endpoint := serveEndpoint(t, boxes, access)
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	payloadOf(t, c.call("session.list", nil))

	ticket, err := e.issueTicket(caller{projectID: "proj_a", userID: "usr_a"}, "sbx_one", base64.RawURLEncoding.EncodeToString(make([]byte, 16)))
	if err != nil {
		t.Fatal(err)
	}
	id, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		t.Fatal(err)
	}
	url := "ws" + strings.TrimPrefix(endpoint, "http") + "/api/data"
	data, response, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{
		Subprotocols: []string{rexrelay.TerminalDataProtocol}, HTTPHeader: http.Header{"X-Test-User": {"usr_a"}},
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.CloseNow() })
	if err := data.Write(t.Context(), websocket.MessageBinary, append([]byte{dataHello}, id...)); err != nil {
		t.Fatal(err)
	}
	if _, welcome, err := data.Read(t.Context()); err != nil || len(welcome) != welcomeSize || welcome[0] != dataWelcome {
		t.Fatalf("data handshake answered %x, %v", welcome, err)
	}

	access.set("proj_a", "usr_a", false)
	e.recheckClients()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := data.Read(ctx); ctx.Err() != nil {
		t.Fatal("a revoked caller's data stream was kept open")
	} else if err == nil {
		t.Fatal("the data stream carried a message after its caller was revoked")
	}
}

// A client that has stopped reading, its connection backed up behind the
// endpoint's write to it, is revoked at once: the re-check round ends its
// client and goes on to the next caller without waiting out writeWait.
func TestARecheckRevokesAClientThatStoppedReadingAtOnce(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	access := newMembers("proj_a", "usr_a")
	e, endpoint := serveEndpoint(t, boxes, access)
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	one := sessionOf(t, c, "one")
	payloadOf(t, c.call("session.describe_block", map[string]any{"session_id": one, "block_id": "block:x"}))

	// The box floods events the client never reads, until the endpoint's
	// write to the client blocks.
	rex.flood.Store(true)
	if err := c.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"request","id":"view","method":"session.view","payload":{"session_id":"`+one+`"}}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)

	access.set("proj_a", "usr_a", false)
	started := time.Now()
	e.recheckClients()
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("the re-check took %s to revoke a client that stopped reading", took)
	}
	e.mu.Lock()
	held := len(e.clients)
	e.mu.Unlock()
	if held != 0 {
		t.Fatalf("%d clients still held after the re-check revoked the only one", held)
	}
}

// A box that has stopped taking requests, the endpoint's write to it
// backed up, still has its events read and passed on to the client: the
// write holds up only the requests after it.
func TestABoxSlowToTakeRequestsStillSendsItsEvents(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	_, endpoint := serveEndpoint(t, boxes, newMembers("proj_a", "usr_a"))
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	one := sessionOf(t, c, "one")
	payloadOf(t, c.call("session.describe_block", map[string]any{"session_id": one, "block_id": "block:x"}))

	rex.stall.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() {
		// Requests the box does not take, until the endpoint's write to it
		// blocks.
		_ = c.conn.Write(ctx, websocket.MessageText, []byte(`{"type":"request","id":"view","method":"session.view","payload":{"session_id":"`+one+`"}}`))
		pad := strings.Repeat("x", 900<<10)
		for i := 0; ctx.Err() == nil; i++ {
			request := fmt.Sprintf(`{"type":"request","id":"big-%d","method":"session.describe_block","payload":{"session_id":%q,"block_id":"block:x","pad":%q}}`, i, one, pad)
			if c.conn.Write(ctx, websocket.MessageText, []byte(request)) != nil {
				return
			}
		}
	}()
	// Long enough for the writes to back up; then the box's events must
	// still come through, well within writeWait.
	time.Sleep(2 * time.Second)
	read, cancelRead := context.WithTimeout(ctx, 3*time.Second)
	defer cancelRead()
	for {
		_, message, err := c.conn.Read(read)
		if err != nil {
			t.Fatalf("no event from a box whose requests backed up: %v", err)
		}
		if strings.Contains(string(message), `"stalled"`) {
			return
		}
	}
}

// A bootstrap lists the project's boxes once, however many sessions it
// names, and names at most maxAttach.
func TestABootstrapListsTheBoxesOnce(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	_, endpoint := serveEndpoint(t, boxes, newMembers("proj_a", "usr_a"))
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	one := sessionOf(t, c, "one")

	ids := []string{one}
	for i := range maxAttach - 1 {
		ids = append(ids, fmt.Sprintf("session:unknown-%d", i))
	}
	lists := boxes.lists.Load()
	payload := payloadOf(t, c.call("session.bootstrap", map[string]any{"event_scope": "session", "attach_session_ids": ids}))
	if got := boxes.lists.Load() - lists; got != 1 {
		t.Fatalf("a bootstrap naming %d sessions listed the boxes %d times, want once", len(ids), got)
	}
	if attached, _ := payload["attached_sessions"].([]any); len(attached) != 1 {
		t.Fatalf("attached %v, want the one known session", payload["attached_sessions"])
	}

	ids = append(ids, "session:one-too-many")
	if response := c.call("session.bootstrap", map[string]any{"event_scope": "session", "attach_session_ids": ids}); response["error"] == nil {
		t.Fatalf("a bootstrap naming %d sessions was answered: %v", len(ids), response)
	}
}

// A client revoked while a box streams output to it, and it reads, is told
// why, every time of many, with the policy violation a client does not resume from, rather than
// dropped: its end sends the frame before it cuts what writes to it.
func TestAClientRevokedMidStreamIsToldWhy(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	access := newMembers("proj_a", "usr_a")
	e, endpoint := serveEndpoint(t, boxes, access)
	for round := range 40 {
		c, _ := dialControl(t, endpoint, "usr_a", "", "")
		one := sessionOf(t, c, "one")
		payloadOf(t, c.call("session.describe_block", map[string]any{"session_id": one, "block_id": "block:x"}))
		rex.flood.Store(true)
		if err := c.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"request","id":"view","method":"session.view","payload":{"session_id":"`+one+`"}}`)); err != nil {
			t.Fatal(err)
		}
		closed := make(chan websocket.StatusCode, 1)
		go func() {
			for {
				if _, _, err := c.conn.Read(t.Context()); err != nil {
					closed <- websocket.CloseStatus(err)
					return
				}
			}
		}()
		time.Sleep(50 * time.Millisecond)
		access.set("proj_a", "usr_a", false)
		e.recheckClients()
		select {
		case status := <-closed:
			if status != websocket.StatusPolicyViolation {
				t.Fatalf("round %d: a client revoked mid-stream was closed with %d, want %d", round, status, websocket.StatusPolicyViolation)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: the revoked client's connection was kept open", round)
		}
		rex.flood.Store(false)
		access.set("proj_a", "usr_a", true)
	}
}

// A client that ends while a box connection is still being made, its hello
// or its session.list in flight, closes that connection with a close frame
// too, not a drop the box's rex would keep the client for.
func TestAClientEndingWhileABoxConnectsLeavesIt(t *testing.T) {
	for _, stage := range []string{"hello", "session.list"} {
		t.Run(stage, func(t *testing.T) {
			const reached, rounds = 8, 3
			for round := range rounds {
				rex := newFakeRex(t)
				boxes := &rexBoxes{rex: rex}
				for i := range reached {
					boxes.add(Box{ID: fmt.Sprintf("sbx_%d", i), Label: fmt.Sprintf("box-%d", i)})
				}
				_, endpoint := serveEndpoint(t, boxes, newMembers("proj_a", "usr_a"))
				c, _ := dialControl(t, endpoint, "usr_a", "", "")
				sessions := make([]string, reached)
				for i := range reached {
					sessions[i] = sessionOf(t, c, fmt.Sprintf("box-%d", i))
				}
				if stage == "hello" {
					rex.slowHello.Store(true)
				} else {
					rex.slowList.Store(true)
				}
				for i, session := range sessions {
					request := fmt.Sprintf(`{"type":"request","id":"d%d","method":"session.describe_block","payload":{"session_id":%q,"block_id":"block:x"}}`, i, session)
					if err := c.conn.Write(t.Context(), websocket.MessageText, []byte(request)); err != nil {
						t.Fatal(err)
					}
				}
				// Each box has the hello; its welcome, or its answer to
				// session.list, is not sent yet.
				time.Sleep(300 * time.Millisecond)
				if err := c.conn.Close(websocket.StatusNormalClosure, ""); err != nil {
					t.Fatal(err)
				}
				rex.everyClientLeft(websocket.StatusNormalClosure, fmt.Sprintf("round %d: a client that ended while its boxes connected", round))
			}
		})
	}
}

// lateBoxes is rexBoxes whose Dial has its connection just as the dial is
// canceled: the box answered the upgrade, and the client ended before Dial
// returned it.
type lateBoxes struct{ *rexBoxes }

func (b lateBoxes) Dial(ctx context.Context, projectID, sandboxID, path string, protocols []string, start bool) (*websocket.Conn, func(), error) {
	conn, release, err := b.rexBoxes.Dial(context.WithoutCancel(ctx), projectID, sandboxID, path, protocols, start)
	if err != nil {
		return nil, nil, err
	}
	<-ctx.Done()
	// As rexBoxes's and SandboxBoxes's: the connection ends with ctx.
	stop := context.AfterFunc(ctx, func() { _ = conn.CloseNow() })
	return conn, func() { stop(); release() }, nil
}

// A client that ends as a box's dial returns leaves no client in that box's
// rex: the dial is canceled, so no hello goes over its connection.
func TestAClientEndingAsABoxDialReturnsLeavesIt(t *testing.T) {
	const reached, rounds = 8, 10
	for round := range rounds {
		rex := newFakeRex(t)
		boxes := &rexBoxes{rex: rex}
		for i := range reached {
			boxes.add(Box{ID: fmt.Sprintf("sbx_%d", i), Label: fmt.Sprintf("box-%d", i)})
		}
		_, endpoint := serveEndpoint(t, lateBoxes{boxes}, newMembers("proj_a", "usr_a"))
		c, _ := dialControl(t, endpoint, "usr_a", "", "")
		sessions := make([]string, reached)
		for i := range reached {
			sessions[i] = sessionOf(t, c, fmt.Sprintf("box-%d", i))
		}
		for i, session := range sessions {
			request := fmt.Sprintf(`{"type":"request","id":"d%d","method":"session.describe_block","payload":{"session_id":%q,"block_id":"block:x"}}`, i, session)
			if err := c.conn.Write(t.Context(), websocket.MessageText, []byte(request)); err != nil {
				t.Fatal(err)
			}
		}
		rex.waitFor(fmt.Sprintf("round %d: %d dials", round, reached), func() bool { return len(rex.conns) == reached })
		if err := c.conn.Close(websocket.StatusNormalClosure, ""); err != nil {
			t.Fatal(err)
		}
		rex.waitFor(fmt.Sprintf("round %d: the end of %d connections", round, reached), func() bool { return rex.ended == reached })
		rex.mu.Lock()
		hellos := rex.hellos
		rex.mu.Unlock()
		if hellos != 0 {
			t.Fatalf("round %d: the box's rex heard %d hellos on canceled dials, want none: each is a client it keeps", round, hellos)
		}
	}
}

// A target.resolve names at most maxResolveQueries queries of at most
// maxResolveKinds kinds: each query is matched against every box.
func TestATargetResolveIsBounded(t *testing.T) {
	rex := newFakeRex(t)
	boxes := &rexBoxes{rex: rex, boxes: []Box{{ID: "sbx_one", Label: "one"}}}
	_, endpoint := serveEndpoint(t, boxes, newMembers("proj_a", "usr_a"))
	c, _ := dialControl(t, endpoint, "usr_a", "", "")
	queries := make([]string, maxResolveQueries)
	for i := range queries {
		queries[i] = "one"
	}
	results := payloadOf(t, c.call("target.resolve", map[string]any{"kinds": []string{"session"}, "queries": queries}))["results"].([]any)
	if len(results) != maxResolveQueries || results[0].(map[string]any)["status"] != "resolved" {
		t.Fatalf("a resolve of %d queries answered %v", maxResolveQueries, results[:1])
	}
	if response := c.call("target.resolve", map[string]any{"kinds": []string{"session"}, "queries": append(queries, "one")}); response["error"] == nil {
		t.Fatalf("a resolve of %d queries was answered", maxResolveQueries+1)
	}
	kinds := make([]string, maxResolveKinds+1)
	for i := range kinds {
		kinds[i] = "session"
	}
	if response := c.call("target.resolve", map[string]any{"kinds": kinds, "queries": []string{"one"}}); response["error"] == nil {
		t.Fatalf("a resolve of %d kinds was answered", len(kinds))
	}
}
