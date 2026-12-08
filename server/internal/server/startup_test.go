package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// Until the router exists, every request is answered with what startup is
// doing. 503 rather than a refused connection is the whole point: a caller can
// tell a server that is coming up from one that is not there.
func TestStartupHandlerReportsItsPhase(t *testing.T) {
	handler := newStartupHandler("opening the database")

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, health.Path, nil))
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", resp.Code, http.StatusServiceUnavailable)
	}
	var status health.Status
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if !status.Starting() {
		t.Fatalf("status = %q, want %q", status.Status, health.StatusStarting)
	}
	if status.Phase != "opening the database" {
		t.Fatalf("phase = %q", status.Phase)
	}

	handler.setPhase("migrating the database")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, health.Path, nil))
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status.Phase != "migrating the database" {
		t.Fatalf("phase = %q, want the phase set most recently", status.Phase)
	}
}

// Handing over swaps the whole handler, so the listeners never rebind and a
// request in flight at the moment of readiness is served by the real router.
func TestStartupHandlerHandsOverToTheRouter(t *testing.T) {
	handler := newStartupHandler("starting services")
	handler.setReady(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}), nil)

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/anything", nil))
	if resp.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want the real handler's %d", resp.Code, http.StatusTeapot)
	}
}

// A ready server says so, and says which server it is: a caller that just
// launched one wants to know it reached the binary it started.
func TestReadyStatusIdentifiesTheServer(t *testing.T) {
	status := readyStatus()
	if status.Starting() {
		t.Fatalf("status = %q, want %q", status.Status, health.StatusReady)
	}
	if status.Version == "" {
		t.Fatal("ready status carries no version")
	}
	if status.UptimeSeconds <= 0 {
		t.Fatalf("uptimeSeconds = %v, want a positive uptime", status.UptimeSeconds)
	}
}

func TestStartupWarningsSurviveReadiness(t *testing.T) {
	h := newStartupHandler("starting services")
	h.addWarning("KVM unavailable; using Docker without VM isolation")
	for _, ready := range []bool{false, true} {
		if ready {
			h.setReady(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { t.Error("health bypassed startup warning status") }), nil)
		}
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, health.Path, nil))
		var status health.Status
		if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
			t.Fatal(err)
		}
		if len(status.Warnings) != 1 || status.Warnings[0] != "KVM unavailable; using Docker without VM isolation" {
			t.Fatalf("warnings = %q", status.Warnings)
		}
		if ready && (resp.Code != http.StatusOK || status.Status != health.StatusReady) {
			t.Fatalf("ready status: %d %+v", resp.Code, status)
		}
	}
}

func TestStartupHarnessChangesReturnsDecodableUnavailable(t *testing.T) {
	const phase = "starting services"
	server := httptest.NewServer(newStartupHandler(phase))
	defer server.Close()
	client, err := serverapi.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.GetSandboxHarnessConfigChanges(t.Context(), serverapi.GetSandboxHarnessConfigChangesParams{ProjectId: "default", SandboxId: "box"})
	if err != nil {
		t.Fatalf("startup 503 must decode as an API error carrying phase %q: %v", phase, err)
	}
	unavailable, ok := response.(*serverapi.ErrorResponseStatusCode)
	if !ok || unavailable.StatusCode != http.StatusServiceUnavailable || !strings.Contains(unavailable.Response.Error, phase) {
		t.Fatalf("response = %#v, want 503 with phase %q", response, phase)
	}
}

func TestStartupProblemErrorsDecodeWithGeneratedClient(t *testing.T) {
	const phase = "opening the database"
	server := httptest.NewServer(newStartupHandler(phase))
	defer server.Close()
	client, err := serverapi.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.GetServerInfo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	unavailable, ok := response.(*serverapi.ErrorModelStatusCode)
	if !ok || unavailable.StatusCode != http.StatusServiceUnavailable || unavailable.Response.Status.Value != http.StatusServiceUnavailable || !strings.Contains(unavailable.Response.Detail.Value, phase) {
		t.Fatalf("response = %#v, want 503 with phase %q", response, phase)
	}
}

func TestStartupSaveChangesUsesProblemJSON(t *testing.T) {
	h := newStartupHandler("starting services")
	// Save is a problem-JSON operation beside the legacy capture operations.
	for _, prefix := range []string{"", "/api"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, prefix+"/projects/default/sandboxes/box/harness-config-changes/save", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Content-Type") != "application/problem+json" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("startup response: %d %v %s", w.Code, w.Header(), w.Body)
		}
		var body serverapi.ErrorModel
		if err := body.UnmarshalJSON(w.Body.Bytes()); err != nil {
			t.Fatal(err)
		}
		if body.Detail.Value != "server is starting: starting services" {
			t.Fatalf("detail = %q", body.Detail.Value)
		}
	}
}

func TestStartupEventAliasesUseLegacyJSON(t *testing.T) {
	h := newStartupHandler("starting services")
	for _, prefix := range []string{"", "/api"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, prefix+"/projects/default/events", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s: startup response: %d %v %s", r.URL.Path, w.Code, w.Header(), w.Body)
		}
	}
}

// fakePoolUpgrades counts what its test sets: n upgrading, draining of them
// waiting on a drain.
type fakePoolUpgrades struct {
	n, draining int
	errors      []health.PoolError
}

func (f *fakePoolUpgrades) PoolsUpgrading(context.Context) services.PoolUpgrades {
	return services.PoolUpgrades{Upgrading: f.n, Draining: f.draining, Errors: f.errors}
}

func readHealth(t *testing.T, handler http.Handler) (int, health.Status, string) {
	t.Helper()
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, health.Path, nil))
	body := resp.Body.String()
	var status health.Status
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatal(err)
	}
	return resp.Code, status, body
}

// After an upgrade the server serves at once, and its health says it is
// upgrading pools — 503, with how many — until every pool it had is on its
// agent; then ready. While it says so the API serves: a pool reports through
// it.
func TestHealthReportsUpgradingPoolsUntilTheyAreUpgraded(t *testing.T) {
	pools := &fakePoolUpgrades{n: 2}
	h := newStartupHandler("starting services")
	h.setReady(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }), pools)

	code, status, _ := readHealth(t, h)
	if code != http.StatusServiceUnavailable || !status.UpgradingPools() || !status.Waiting() || status.Settled() || status.PoolsUpgrading != 2 {
		t.Fatalf("health = %d %+v, want 503 upgrading 2 pools", code, status)
	}
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/projects", nil))
	if resp.Code != http.StatusTeapot {
		t.Fatalf("API while upgrading pools = %d, want the router's answer", resp.Code)
	}

	pools.n = 0
	code, status, body := readHealth(t, h)
	if code != http.StatusOK || !status.Settled() || strings.Contains(body, "poolsUpgrading") {
		t.Fatalf("health = %d %s, want settled ready", code, body)
	}
}

// A pool that does not upgrade holds health at 503 only for the wait; then the
// server is ready, warning how many pools are still upgrading, until none is.
func TestHealthIsReadyWithAWarningOnceTheUpgradeWaitRunsOut(t *testing.T) {
	pools := &fakePoolUpgrades{n: 1}
	h := newStartupHandler("starting services")
	h.setReady(http.NotFoundHandler(), pools)
	h.mu.Lock()
	h.readyAt = time.Now().Add(-health.PoolUpgradeWait - time.Second)
	h.mu.Unlock()

	code, status, _ := readHealth(t, h)
	if code != http.StatusOK || status.Status != health.StatusReady || status.Settled() || status.PoolsUpgrading != 1 {
		t.Fatalf("health = %d %+v, want ready and not settled", code, status)
	}
	if len(status.Warnings) != 1 || !strings.Contains(status.Warnings[0], "1 pool not upgraded after 5m0s") {
		t.Fatalf("warnings = %q", status.Warnings)
	}

	pools.n = 0
	if code, status, _ = readHealth(t, h); code != http.StatusOK || !status.Settled() || len(status.Warnings) != 0 {
		t.Fatalf("health = %d %+v, want settled with no warning", code, status)
	}
}

// A pool whose upgrade waits on its last handover's drain is held back on
// purpose: once the wait runs out, health says so apart from a pool that is
// stuck.
func TestHealthSaysAPoolWaitsOnADrain(t *testing.T) {
	pools := &fakePoolUpgrades{n: 2, draining: 1}
	h := newStartupHandler("starting services")
	h.setReady(http.NotFoundHandler(), pools)
	h.mu.Lock()
	h.readyAt = time.Now().Add(-health.PoolUpgradeWait - time.Second)
	h.mu.Unlock()

	code, status, _ := readHealth(t, h)
	if code != http.StatusOK || status.PoolsUpgrading != 2 {
		t.Fatalf("health = %d %+v, want ready with 2 pools upgrading", code, status)
	}
	if len(status.Warnings) != 2 ||
		!strings.Contains(status.Warnings[0], "1 pool not upgraded after 5m0s") ||
		!strings.Contains(status.Warnings[1], "1 pool waiting for the last handover to drain") {
		t.Fatalf("warnings = %q, want one stuck and one draining", status.Warnings)
	}
}

// A pool whose upgrade failed is named beside its last error, while health
// waits on it and once the wait ran out; a pool still on its way is only
// counted, and no more than health.MaxPoolErrors are named.
func TestHealthCarriesTheLastErrorOfEachFailingPool(t *testing.T) {
	failing := []health.PoolError{
		{Pool: "a", Error: "one"}, {Pool: "b", Error: "two"}, {Pool: "c", Error: "three"},
		{Pool: "d", Error: "four"}, {Pool: "docker", Error: "dial unix /var/run/docker.sock: connect: no such file or directory"},
		{Pool: "f", Error: "six"},
	}
	pools := &fakePoolUpgrades{n: 7, errors: failing}
	h := newStartupHandler("starting services")
	h.setReady(http.NotFoundHandler(), pools)

	code, status, _ := readHealth(t, h)
	if code != http.StatusServiceUnavailable || status.PoolsUpgrading != 7 || !slices.Equal(status.PoolErrors, failing[:health.MaxPoolErrors]) {
		t.Fatalf("health = %d %+v, want 503 counting 7 and naming the first %d failing", code, status, health.MaxPoolErrors)
	}

	h.mu.Lock()
	h.readyAt = time.Now().Add(-health.PoolUpgradeWait - time.Second)
	h.mu.Unlock()
	pools.n, pools.errors = 1, failing[4:5]
	code, status, _ = readHealth(t, h)
	if code != http.StatusOK || !slices.Equal(status.PoolErrors, failing[4:5]) {
		t.Fatalf("health = %d %+v, want ready still naming the failing pool", code, status)
	}

	pools.n, pools.errors = 0, nil
	code, _, body := readHealth(t, h)
	if code != http.StatusOK || strings.Contains(body, "poolErrors") {
		t.Fatalf("health = %d %s, want settled with no pool errors", code, body)
	}
}
