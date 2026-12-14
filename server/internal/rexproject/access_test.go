package rexproject

import (
	"context"
	"encoding/json"
	"errors"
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
// request with an empty payload.
type fakeRex struct {
	t         *testing.T
	url       string
	noSession atomic.Bool

	mu    sync.Mutex
	dials []string
	conns []*websocket.Conn
}

func newFakeRex(t *testing.T) *fakeRex {
	f := &fakeRex{t: t}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	f.url = "ws" + strings.TrimPrefix(server.URL, "http")
	return f
}

func (f *fakeRex) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{rexrelay.ControlProtocol}})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	f.mu.Lock()
	f.conns = append(f.conns, conn)
	f.mu.Unlock()
	ctx := r.Context()
	if _, _, err := conn.Read(ctx); err != nil {
		return
	}
	welcome := `{"type":"welcome","api_revision":31,"client":{"id":"client:box","reconnect_token":"token"}}`
	if conn.Write(ctx, websocket.MessageText, []byte(welcome)) != nil {
		return
	}
	for {
		_, message, err := conn.Read(ctx)
		if err != nil {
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
		if req.Method == "session.list" {
			sessions := []any{map[string]any{"session_id": "session:box"}}
			if f.noSession.Load() {
				sessions = []any{}
			}
			payload["sessions"] = sessions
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
	return conn, func() {}, nil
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
	return e, server.URL + "/rex/proj_a"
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
