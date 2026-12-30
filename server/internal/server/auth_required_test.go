package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

// onePeer is an admission gate with one enrolled peer.
type onePeer struct{ enrolled endpoint.IrohID }

func (p onePeer) Authorize(_ context.Context, peer endpoint.IrohID) error {
	if peer != p.enrolled {
		return errors.New("not enrolled")
	}
	return nil
}

func (onePeer) Hold(ctx context.Context, _ endpoint.IrohID) (context.Context, func()) {
	return ctx, func() {}
}

func (onePeer) Recheck() {}

// With authentication required the server never answers as the default user:
// a request with no credential is refused on any listener, the public paths
// still answer, and the operator gets in as an enrolled iroh peer. A Discobot
// assertion is refused, from the peer as well.
func TestAuthRequiredServesNoDefaultUser(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	var peer endpoint.IrohID
	peer[0] = 1
	opts := DefaultAppOptions()
	opts.IrohAdmission = onePeer{enrolled: peer}
	opts.AuthRequired = true
	opts.AssetDir = t.TempDir()
	opts.DataDir = t.TempDir()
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
	overIroh := auth.WithIrohPeer(ctx, peer)
	for _, tc := range []struct {
		name      string
		ctx       context.Context //nolint:containedctx // One request's.
		path      string
		assertion string
		want      int
	}{
		{"no credential", ctx, "/api/projects", "", http.StatusUnauthorized},
		{"no credential, a public path", ctx, "/healthz", "", http.StatusOK},
		{"no credential, SSH", ctx, "/api/ssh/connect", "", http.StatusUnauthorized},
		{"an enrolled peer", overIroh, "/api/projects", "", http.StatusOK},
		{"an assertion", ctx, "/api/projects", "v4.public.legacy", http.StatusUnauthorized},
		{"an assertion from an enrolled peer", overIroh, "/api/projects", "v4.public.legacy", http.StatusUnauthorized},
		{"an assertion, SSH", overIroh, "/api/ssh/connect", "v4.public.legacy", http.StatusUnauthorized},
	} {
		request := httptest.NewRequestWithContext(tc.ctx, http.MethodGet, tc.path, nil)
		if tc.assertion != "" {
			request.Header.Set("X-Discobot-Assertion", tc.assertion)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code != tc.want {
			t.Errorf("%s: GET %s = %d, want %d", tc.name, tc.path, recorder.Code, tc.want)
		}
	}
}
