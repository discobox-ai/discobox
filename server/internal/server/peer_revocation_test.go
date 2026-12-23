package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Revoking a peer ends what it already holds open, not only its next request:
// an event stream an enrolled peer opened ends, within a bounded time, once
// the peer is revoked.
func TestRevokingAPeerEndsItsOpenEventStream(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)

	// The store the server builds the gate with: the identity's, on the
	// current-read handle (ADR 26-12-23-131).
	admission := irohd.NewAdmission(t.TempDir(), store.New(db.Write, db.CurrentRead()))
	opts := DefaultAppOptions()
	opts.AssetDir = t.TempDir()
	opts.DataDir = t.TempDir()
	opts.IrohAdmission = admission
	router, _, _, stop, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), opts)
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(stopCtx); err != nil {
			t.Errorf("stop services: %v", err)
		}
	})

	var key [32]byte
	key[0] = 0xbb
	peer, err := endpoint.IrohIDFromPublicKey(key[:])
	if err != nil {
		t.Fatalf("IrohIDFromPublicKey() error = %v", err)
	}

	// The operator, on a connection that is not the peer's.
	operator := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if rec := operator(http.MethodPost, "/peers", `{"peerId":"`+peer.String()+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /peers = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	rec := operator(http.MethodGet, "/projects", "")
	var projects struct {
		Projects []struct {
			ID string `json:"id"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &projects); err != nil || len(projects.Projects) == 0 {
		t.Fatalf("GET /projects = %d (%s), want a project", rec.Code, rec.Body.String())
	}

	// Every connection to this listener is the peer's, as the server's
	// connContext makes every stream the iroh listener accepts.
	srv := httptest.NewUnstartedServer(router)
	srv.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return auth.WithIrohPeer(ctx, peer)
	}
	srv.Start()
	t.Cleanup(srv.Close)

	stream, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/projects/"+projects.Projects[0].ID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(stream)
	if err != nil {
		t.Fatalf("open event stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("event stream as the enrolled peer = %d (%s), want 200", resp.StatusCode, body)
	}
	lines := bufio.NewScanner(resp.Body)
	if !lines.Scan() {
		t.Fatalf("event stream sent nothing: %v", lines.Err())
	}

	if rec := operator(http.MethodDelete, "/peers/"+peer.String(), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /peers = %d (%s), want 204", rec.Code, rec.Body.String())
	}

	// Its next request is refused already.
	nextRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/projects", nil)
	if err != nil {
		t.Fatal(err)
	}
	next, err := srv.Client().Do(nextRequest)
	if err != nil {
		t.Fatalf("request after revocation: %v", err)
	}
	_ = next.Body.Close()
	if next.StatusCode != http.StatusUnauthorized {
		t.Fatalf("request after revocation = %d, want 401", next.StatusCode)
	}

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for lines.Scan() {
		}
	}()
	const bound = 10 * time.Second
	select {
	case <-ended:
	case <-time.After(bound):
		t.Fatalf("the revoked peer's event stream is still open %s after revocation", bound)
	}
}
