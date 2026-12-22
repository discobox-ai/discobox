package rexproject

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/server/internal/auth"
)

// callerBoxes records who each List and Dial was made as, and reaches no
// box.
type callerBoxes struct {
	mu   sync.Mutex
	seen []string
}

func (b *callerBoxes) record(ctx context.Context, what string) {
	principal, _ := auth.PrincipalFromContext(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seen = append(b.seen, what+" "+principal.UserID+" "+strings.Join(principal.Scopes, ","))
}

func (b *callerBoxes) List(ctx context.Context, _ string) ([]Box, error) {
	b.record(ctx, "list")
	return []Box{{ID: "sbx_one", Label: "one"}}, nil
}

func (b *callerBoxes) Dial(ctx context.Context, _, _, _ string, _ []string, _ bool) (*websocket.Conn, func(), error) {
	b.record(ctx, "dial")
	return nil, nil, errors.New("no box here")
}

func (b *callerBoxes) took() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := b.seen
	b.seen = nil
	return seen
}

// The endpoint lists and dials a project's boxes as the caller of the
// client's newest connection: the sandbox service refuses a lease onto a box
// to a context without a user. A reconnect resumes the client only for a
// credential with the same scopes.
func TestTheEndpointActsAsItsCaller(t *testing.T) {
	boxes := &callerBoxes{}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal := auth.Principal{Type: auth.PrincipalTypeUser, UserID: r.Header.Get("X-Test-User"), Scopes: strings.Split(r.Header.Get("X-Test-Scopes"), " ")}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
		})
	})
	New(t.Context(), boxes, newMembers("proj_a", "usr_a")).RegisterRoutes(router)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	endpoint := server.URL + "/api/rex/proj_a"

	c, welcome := dialControl(t, endpoint, "usr_a", "exec:write sandbox:read", "")
	sessions := payloadOf(t, c.call("session.list", nil))["sessions"].([]any)
	session := sessions[0].(map[string]any)["session_id"].(string)
	if response := c.call("session.describe_block", map[string]any{"session_id": session, "block_id": "block:x"}); response["error"] == nil {
		t.Fatalf("a box that cannot be dialed answered: %v", response)
	}
	if got, want := strings.Join(boxes.took(), "; "), "list usr_a exec:write,sandbox:read; list usr_a exec:write,sandbox:read; dial usr_a exec:write,sandbox:read"; got != want {
		t.Fatalf("acted as %q, want %q", got, want)
	}

	// The same user reconnects with the same credential: the client
	// resumes. With one holding less, it does not: the box connections the
	// client opened were opened with more, so the narrower credential gets
	// a client of its own, which acts with what it holds.
	_ = c.conn.CloseNow()
	token := welcome["client"].(map[string]any)["reconnect_token"].(string)
	again, rewelcome := dialControl(t, endpoint, "usr_a", "sandbox:read exec:write", token)
	if rewelcome["client"].(map[string]any)["resumed"] != true {
		t.Fatalf("the same credential did not resume the client: %v", rewelcome)
	}
	_ = again.conn.CloseNow()
	token = rewelcome["client"].(map[string]any)["reconnect_token"].(string)
	narrow, narrowed := dialControl(t, endpoint, "usr_a", "sandbox:read", token)
	if narrowed["client"].(map[string]any)["resumed"] != false || narrowed["client"].(map[string]any)["id"] == welcome["client"].(map[string]any)["id"] {
		t.Fatalf("a narrower credential resumed the client: %v", narrowed)
	}
	payloadOf(t, narrow.call("session.list", nil))
	narrow.call("session.describe_block", map[string]any{"session_id": session, "block_id": "block:x"})
	seen := boxes.took()
	if len(seen) == 0 {
		t.Fatal("the new client did nothing in the project")
	}
	for _, what := range seen {
		if !strings.HasSuffix(what, "usr_a sandbox:read") {
			t.Fatalf("the narrower credential's client acted as %q", what)
		}
	}
}
