package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/poolauth"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A pool's telemetry settings, through the real router: a person's side never
// shows a header value, and the pool's side shows a pool only its own.
func TestPoolTelemetrySettings(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	db := newAppTestDB(ctx, t)
	key, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultAppOptions()
	opts.AssetDir, opts.DataDir = t.TempDir(), t.TempDir()
	if opts.Keyring, err = encryption.New(ctx, config.EncryptionSettings{
		Provider: config.EncryptionLocal, Local: config.LocalEncryptionSettings{Key: key},
	}, store.NewEncryptionKeys(db.Write, db.CurrentRead())); err != nil {
		t.Fatal(err)
	}
	router, _, _, stop, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stop(context.Background()) })
	projectID := defaultProjectID(ctx, t, router)
	if err := db.Write.Create(&model.SandboxProviderInstance{ID: "provider-cred", ProjectID: projectID, Type: "docker", Name: "docker"}).Error; err != nil {
		t.Fatal(err)
	}
	keys := map[string]ed25519.PrivateKey{}
	for _, pool := range []string{"pool-a", "pool-b"} {
		keys[pool] = seedPool(ctx, t, db.Write, projectID, pool)
	}

	const secret = "s3cr3t"
	// update changes a pool as its admin, and returns what the answer shows of
	// its telemetry.
	update := func(pool, telemetrySettings string, want int) map[string]any {
		t.Helper()
		path := "/api/projects/" + projectID + "/pools/" + pool
		resp := callRoute(t, router, http.MethodPatch, path, `{"telemetry":`+telemetrySettings+`}`, "")
		if resp.Code != want {
			t.Fatalf("update %s with %s = %d, want %d; body = %s", pool, telemetrySettings, resp.Code, want, resp.Body)
		}
		read := callRoute(t, router, http.MethodGet, path, "", "")
		list := callRoute(t, router, http.MethodGet, "/api/projects/"+projectID+"/pools", "", "")
		for _, body := range []string{resp.Body.String(), read.Body.String(), list.Body.String()} {
			if strings.Contains(body, secret) {
				t.Fatalf("an answer shows a header value: %s", body)
			}
		}
		var out struct {
			Telemetry map[string]any `json:"telemetry"`
		}
		if err := json.Unmarshal(read.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Telemetry
	}
	// settings is what pool's own processes are answered.
	settings := func(pool string) *telemetry.Settings {
		t.Helper()
		resp := callRoute(t, router, http.MethodGet, "/api/pool-agent/"+pool+"/telemetry", "",
			signPoolAssertion(t, projectID, pool, keys[pool], poolauth.ScopeTelemetryRead))
		if resp.Code != http.StatusOK {
			t.Fatalf("read %s's settings = %d; body = %s", pool, resp.Code, resp.Body)
		}
		var out telemetry.PoolSettings
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Telemetry
	}
	generation := func(pool string) int64 {
		t.Helper()
		stored, err := store.New(db.Write, db.CurrentRead()).GetPoolByID(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		return stored.Generation
	}

	if got := settings("pool-a"); got != nil {
		t.Fatalf("a pool with no settings is answered %+v", got)
	}
	before := generation("pool-a")
	shown := update("pool-a", `{"endpoint":"https://a.example","headers":{"Authorization":"`+secret+`-a"},"traces":true,"samplingRatio":0.25}`, http.StatusOK)
	want := map[string]any{"endpoint": "https://a.example", "headerNames": []any{"Authorization"}, "traces": true, "metrics": false, "samplingRatio": 0.25}
	if !reflect.DeepEqual(shown, want) {
		t.Fatalf("shown = %v, want %v", shown, want)
	}
	update("pool-b", `{"endpoint":"https://b.example","headers":{"X-Key":"`+secret+`-b"},"metrics":true}`, http.StatusOK)
	poolB := &telemetry.Settings{Endpoint: "https://b.example", Headers: map[string]string{"X-Key": secret + "-b"}, Metrics: true, SamplingRatio: 1}
	if got := settings("pool-a"); got.Headers["Authorization"] != secret+"-a" || got.SamplingRatio != 0.25 || got.Metrics {
		t.Fatalf("pool-a is answered %+v", got)
	}
	if got := settings("pool-b"); !reflect.DeepEqual(got, poolB) {
		t.Fatalf("pool-b is answered %+v", got)
	}

	t.Run("a pool reads only its own", func(t *testing.T) {
		for name, token := range map[string]string{
			"another pool's credential": signPoolAssertion(t, projectID, "pool-b", keys["pool-b"], poolauth.ScopeTelemetryRead),
			"no scope":                  signPoolAssertion(t, projectID, "pool-a", keys["pool-a"]),
			"another scope":             signPoolAssertion(t, projectID, "pool-a", keys["pool-a"], poolauth.ScopeSecretResolve),
			"no credential":             "",
		} {
			resp := callRoute(t, router, http.MethodGet, "/api/pool-agent/pool-a/telemetry", "", token)
			if (resp.Code != http.StatusUnauthorized && resp.Code != http.StatusForbidden) || strings.Contains(resp.Body.String(), secret) {
				t.Errorf("%s: status = %d, want it refused; body = %s", name, resp.Code, resp.Body)
			}
		}
	})

	// What a read shows can be sent back, and keeps the headers.
	update("pool-a", `{"endpoint":"https://a.example","headerNames":["Authorization"],"traces":true,"metrics":true,"samplingRatio":1}`, http.StatusOK)
	if got := settings("pool-a"); got.Headers["Authorization"] != secret+"-a" || !got.Metrics {
		t.Fatalf("after a round trip pool-a is answered %+v", got)
	}
	// They do not follow an endpoint that changes.
	update("pool-a", `{"endpoint":"https://other.example","traces":true}`, http.StatusBadRequest)
	update("pool-a", `{"endpoint":"https://a.example:444","traces":true}`, http.StatusBadRequest)
	update("pool-a", `{"traces":false}`, http.StatusBadRequest)
	if got := settings("pool-a"); got.Endpoint != "https://a.example" {
		t.Fatalf("a refused update changed pool-a to %+v", got)
	}
	update("pool-a", `{"endpoint":"https://other.example","headers":{"Authorization":"`+secret+`-new"},"traces":true}`, http.StatusOK)
	if got := settings("pool-a"); got.Headers["Authorization"] != secret+"-new" {
		t.Fatalf("after a rotation pool-a is answered %+v", got)
	}
	// An update about something else leaves them alone.
	if resp := callRoute(t, router, http.MethodPatch, "/api/projects/"+projectID+"/pools/pool-a", `{"name":"renamed"}`, ""); resp.Code != http.StatusOK {
		t.Fatalf("rename = %d; body = %s", resp.Code, resp.Body)
	}
	if got := settings("pool-a"); got == nil || got.Headers["Authorization"] != secret+"-new" {
		t.Fatalf("after a rename pool-a is answered %+v", got)
	}
	if shown := update("pool-a", `{"endpoint":"https://third.example","headers":{},"traces":true}`, http.StatusOK); shown["headerNames"] != nil {
		t.Fatalf("cleared headers are shown: %v", shown)
	}
	if got := settings("pool-a"); len(got.Headers) != 0 {
		t.Fatal("cleared headers are answered")
	}
	update("pool-a", `{"endpoint":"http://a.example","headers":{"X-Key":"`+secret+`"}}`, http.StatusBadRequest)
	if shown := update("pool-a", `null`, http.StatusOK); shown != nil {
		t.Fatalf("removed settings are shown: %v", shown)
	}
	if got := settings("pool-a"); got != nil {
		t.Fatalf("removed settings are answered: %+v", got)
	}
	if got := settings("pool-b"); !reflect.DeepEqual(got, poolB) {
		t.Fatalf("changing pool-a changed pool-b to %+v", got)
	}
	// A new generation would place the pool's host again.
	if after := generation("pool-a"); after != before {
		t.Fatalf("telemetry changes moved the pool's generation from %d to %d", before, after)
	}
}

// Only who may change a pool may say where its telemetry goes.
func TestOnlyAProjectAdminSetsPoolTelemetry(t *testing.T) {
	s := newPersonServer(t)
	projectID, _, _ := s.teamProject()
	pool := "/projects/" + projectID + "/pools/pool_test"
	body := map[string]any{"telemetry": map[string]any{"endpoint": "https://collector.example", "traces": true}}
	s.want("outsider", http.MethodPatch, pool, body, http.StatusNotFound)
	for _, subject := range []string{"viewer", "member"} {
		s.want(subject, http.MethodPatch, pool, body, http.StatusForbidden)
	}
	if got := s.want("admin", http.MethodGet, pool, nil, http.StatusOK).Body.String(); strings.Contains(got, "collector.example") {
		t.Errorf("a refused change was made: %s", got)
	}
	if got := s.want("admin", http.MethodPatch, pool, body, http.StatusOK).Body.String(); !strings.Contains(got, "collector.example") {
		t.Errorf("the admin's change is not in the answer: %s", got)
	}
}
