package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/config"
)

const retiredDiscobotKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

// A retired Discobot key is no way in, so it cannot be what lets a server
// that requires authentication start.
func TestARetiredDiscobotKeyDoesNotSatisfyAuthRequired(t *testing.T) {
	for name, set := range map[string]struct{ file, env string }{
		"in server.yaml":     {file: "authRequired: true\ndiscobotPublicKey: " + retiredDiscobotKey + "\n"},
		"in the environment": {file: "authRequired: true\n", env: retiredDiscobotKey},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "server.yaml")
			if err := os.WriteFile(path, []byte(set.file), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(config.ConfigFileVar, path)
			t.Setenv("DISCOBOX_SERVER_LISTEN", "")
			t.Setenv("DISCOBOX_DISCOBOT_PUBLIC_KEY", set.env)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if err := checkTrustWithoutIroh(cfg, nil); err == nil {
				t.Fatal("authRequired was satisfied by a Discobot key alone, want startup refused")
			}
		})
	}
}

// A request still carrying the retired assertion header is refused, never
// answered as the default user.
func TestALegacyDiscobotAssertionIsNotTheDefaultUser(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	opts := DefaultAppOptions()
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
	get := func(assertion string) int {
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects", nil)
		if assertion != "" {
			request.Header.Set("X-Discobot-Assertion", assertion)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder.Code
	}
	if status := get(""); status != http.StatusOK {
		t.Fatalf("GET /api/projects as the default user = %d, want 200", status)
	}
	if status := get("v4.public.legacy"); status != http.StatusUnauthorized {
		t.Fatalf("GET /api/projects with a legacy assertion = %d, want 401", status)
	}
}
