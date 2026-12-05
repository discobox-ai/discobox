package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/autostop"
)

const autostopConfirmPath = "/api/projects/project-1/sandboxes/sandbox-1/autostop/confirm"

func serveAutostopConfirm(t *testing.T, router http.Handler, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, autostopConfirmPath, bytes.NewBufferString(`{"reason":"sleep"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

// Confirming a power-down consumes the sandbox's sleep requests, so it is the
// pool's alone: signed with its own key, under a scope of its own that no
// wildcard grants and that reaches nothing else (ADR 26-10-16-337 §5).
func TestAutostopConfirmIsThePoolsAlone(t *testing.T) {
	router, token, poolToken := runtimeConfigRouterWithPool(t)
	refused := func(code int) bool { return code == http.StatusForbidden || code == http.StatusUnauthorized }
	// This router runs no policy, so an authorized confirmation is refused
	// with 409: no sleep is pending.
	if resp := serveAutostopConfirm(t, router, poolToken("worker-1", ScopeAutostopConfirm)); resp.Code != http.StatusConflict {
		t.Fatalf("confirm with the pool's token = %d %s, want 409", resp.Code, resp.Body.String())
	}
	for name, tok := range map[string]string{
		"a control-plane wildcard":        token("*"),
		"the pool's runtime-config scope": poolToken("worker-1", ScopeRuntimeConfig),
		"another pool":                    poolToken("worker-2", ScopeAutostopConfirm),
		"a second scope":                  poolToken("worker-1", ScopeAutostopConfirm, ScopeRuntimeConfig),
	} {
		if resp := serveAutostopConfirm(t, router, tok); !refused(resp.Code) {
			t.Errorf("confirm with %s = %d, want refused", name, resp.Code)
		}
	}
	escaped := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/autostop/%63onfirm", bytes.NewBufferString(`{"reason":"sleep"}`))
	escaped.Header.Set("Content-Type", "application/json")
	escaped.Header.Set("Authorization", "Bearer "+token("*"))
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, escaped)
	if !refused(resp.Code) {
		t.Errorf("confirm at an escaped path with a wildcard = %d, want refused", resp.Code)
	}
	if resp := serveRuntimeConfig(t, router, http.MethodPut, poolToken("worker-1", ScopeAutostopConfirm), plainRuntimeConfig(1, "s")); !refused(resp.Code) {
		t.Fatalf("runtime config with the autostop scope = %d, want refused", resp.Code)
	}
}

// The resumed and woken routes move the sandbox's wakes, so they are the
// pool's alone on the same scope as the confirmation (ADR 26-10-16-420 §4,
// ADR 26-12-05-903 §3). A resumed call may name the wake or carry no body.
func TestAutostopResumedAndWokenAreThePoolsAlone(t *testing.T) {
	router, token, poolToken := runtimeConfigRouterWithPool(t)
	for _, call := range []struct{ route, body string }{
		{"resumed", ""},
		{"resumed", `{"wakeAt":"2026-12-05T12:00:00Z"}`},
		{"woken", `{"wakeAt":"2026-12-05T12:00:00Z"}`},
	} {
		serve := func(tok string) *httptest.ResponseRecorder {
			var body io.Reader
			if call.body != "" {
				body = strings.NewReader(call.body)
			}
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/autostop/"+call.route, body)
			if call.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			return resp
		}
		if resp := serve(poolToken("worker-1", ScopeAutostopConfirm)); resp.Code != http.StatusOK {
			t.Fatalf("%s %s with the pool's token = %d %s, want 200", call.route, call.body, resp.Code, resp.Body.String())
		}
		for name, tok := range map[string]string{
			"a control-plane wildcard":        token("*"),
			"the pool's runtime-config scope": poolToken("worker-1", ScopeRuntimeConfig),
			"another pool":                    poolToken("worker-2", ScopeAutostopConfirm),
		} {
			if resp := serve(tok); resp.Code != http.StatusForbidden && resp.Code != http.StatusUnauthorized {
				t.Errorf("%s with %s = %d, want refused", call.route, name, resp.Code)
			}
		}
	}
}

// Router construction and confirmation must use the supplied paths rather
// than the host's power marker and sleep requests.
func TestAutostopConfirmUsesConfiguredPaths(t *testing.T) {
	var marker, sleepDir string
	router, _, poolToken := runtimeConfigRouterWithPoolConfig(t, func(cfg *Config) {
		marker = cfg.Autostop.ControlPlaneMarker
		sleepDir = cfg.Autostop.SleepDir
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("router did not clear configured power marker: %v", err)
	}
	token := poolToken("worker-1", ScopeAutostopConfirm)
	if resp := serveAutostopConfirm(t, router, token); resp.Code != http.StatusConflict {
		t.Fatalf("without sleep request = %d, want 409", resp.Code)
	}
	if err := os.MkdirAll(sleepDir, 0o700); err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(sleepDir, "agent")
	if err := os.WriteFile(request, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-3 * time.Minute)
	if err := os.Chtimes(request, past, past); err != nil {
		t.Fatal(err)
	}
	if resp := serveAutostopConfirm(t, router, token); resp.Code != http.StatusOK {
		t.Fatalf("with sleep request = %d %s, want 200", resp.Code, resp.Body.String())
	}
	if _, err := os.Stat(request); !os.IsNotExist(err) {
		t.Fatalf("confirmation did not consume configured sleep request: %v", err)
	}
	if resp := serveAutostopConfirm(t, router, token); resp.Code != http.StatusConflict {
		t.Fatalf("after consumption = %d, want 409", resp.Code)
	}
}

// The pool may ask to confirm an exit: the route takes the reason, and a
// sandbox whose primary has not exited refuses it as it refuses a stale idle
// (ADR 26-11-16-372 §3).
func TestAutostopConfirmTakesExit(t *testing.T) {
	router, _, poolToken := runtimeConfigRouterWithPool(t)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, autostopConfirmPath, bytes.NewBufferString(`{"reason":"exit"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+poolToken("worker-1", ScopeAutostopConfirm))
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	if resp.Code != http.StatusConflict {
		t.Fatalf("confirm exit with no exited primary = %d %s, want 409", resp.Code, resp.Body.String())
	}
}

// The exit travels only once the control plane holds the power, beside idle
// (ADR 26-11-16-372 §2).
func TestAutostopStatusReportsTheExitOnlyUnderTheControlPlane(t *testing.T) {
	exited := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	state := autostop.State{PrimaryExitedAt: exited}
	if got := sandboxAgentAutostopStatus(state); got.PrimaryExitedAt.Set {
		t.Fatalf("primaryExitedAt = %v without the control plane, want absent", got.PrimaryExitedAt)
	}
	state.ControlPlanePower = true
	if got, ok := sandboxAgentAutostopStatus(state).PrimaryExitedAt.Get(); !ok || !got.Equal(exited) {
		t.Fatalf("primaryExitedAt = %v, %v, want %v", got, ok, exited)
	}
	if got := sandboxAgentAutostopStatus(autostop.State{ControlPlanePower: true}); got.PrimaryExitedAt.Set {
		t.Fatalf("primaryExitedAt = %v with no exit, want absent", got.PrimaryExitedAt)
	}
}

// The pool may ask to confirm blocked, and a sandbox not waiting on a person
// refuses it (ADR 26-12-02-054 §2); blocked travels only once the control
// plane holds the power, beside idle.
func TestAutostopConfirmTakesBlockedAndTheStatusReportsIt(t *testing.T) {
	router, _, poolToken := runtimeConfigRouterWithPool(t)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, autostopConfirmPath, bytes.NewBufferString(`{"reason":"blocked"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+poolToken("worker-1", ScopeAutostopConfirm))
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	if resp.Code != http.StatusConflict {
		t.Fatalf("confirm blocked while not waiting = %d %s, want 409", resp.Code, resp.Body.String())
	}
	state := autostop.State{Idle: true, Blocked: true}
	if got := sandboxAgentAutostopStatus(state); got.Blocked.Set {
		t.Fatalf("blocked = %v without the control plane, want absent", got.Blocked)
	}
	state.ControlPlanePower = true
	if got, ok := sandboxAgentAutostopStatus(state).Blocked.Get(); !ok || !got {
		t.Fatalf("blocked = %v, %v, want true", got, ok)
	}
}
