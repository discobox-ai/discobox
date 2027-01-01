package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	services "github.com/discobox-ai/discobox/server/internal/services"
)

// longBody is a JSON string that goes on for 32 MiB, and counts what is read
// of it.
type longBody struct{ read int64 }

func (b *longBody) Read(p []byte) (int, error) {
	if b.read >= 32<<20 {
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'a'
	}
	if b.read == 0 {
		p[0] = '"'
	}
	b.read += int64(len(p))
	return len(p), nil
}

func requireBodyLimits(t *testing.T, router http.Handler, projectID string) {
	t.Helper()
	box := "/api/projects/" + projectID + "/sandboxes/sandbox-1"
	for path, limit := range map[string]int64{
		box + "/skills":                maxSkillsBodyBytes,
		box + "/sources/primary/reset": maxSourceResetBodyBytes,
	} {
		body := new(longBody)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, body)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code < 400 || recorder.Code >= 500 {
			t.Errorf("POST %s = %d, want it refused: %s", path, recorder.Code, recorder.Body)
		}
		// The body is read, so the limit is what stopped it, and the reader
		// asks for a buffer at a time.
		if body.read < limit || body.read > 2*limit+64<<10 {
			t.Errorf("POST %s read %d bytes, want about %d", path, body.read, limit)
		}
	}
}

func TestTheRouterLimitsRequestBodies(t *testing.T) {
	stubs := newRouterTestServices()
	router, err := NewRouter(services.Services{Projects: stubs, HarnessConfigs: stubs, Sandboxes: stubs, Providers: stubs, Pools: stubs, Jobs: stubs})
	if err != nil {
		t.Fatal(err)
	}
	requireBodyLimits(t, router, testDefaultProjectID)
}

func TestTheAppLimitsRequestBodies(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	opts := DefaultAppOptions()
	opts.AssetDir = t.TempDir()
	opts.DataDir = t.TempDir()
	router, _, _, stop, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(stopCtx); err != nil {
			t.Errorf("stop services: %v", err)
		}
	})
	requireBodyLimits(t, router, "default")
}
