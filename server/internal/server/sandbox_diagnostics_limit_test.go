package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/server/internal/handlers"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A snapshot over 64 KiB is refused with 413 and the type that has its pool
// drop it, whether or not the request says how long it is, and one under it
// is read whole (ADR 26-12-12-243 §3).
func TestAnOversizeDiagnosticIsRefusedForGood(t *testing.T) {
	stubs := newRouterTestServices()
	api, err := handlers.NewServer(services.Services{Pools: stubs, Sandboxes: stubs})
	if err != nil {
		t.Fatal(err)
	}
	handler := boundInventoryReports(api)
	document := func(bytes int) string {
		prefix := `{"id":"01ARYZ6S410000000000000000","sandboxId":"s","at":"2026-12-21T00:00:00Z","first":true,` +
			`"operation":{"id":"o","kind":"start","began":"2026-12-21T00:00:00Z","ended":"2026-12-21T00:00:00Z","outcome":"failed"},"guest":{"journal":"`
		return prefix + strings.Repeat("x", bytes-len(prefix)-3) + `"}}`
	}
	for name, test := range map[string]struct {
		size    int
		chunked bool
		status  int
	}{
		"the largest":           {sandboxdiagnostic.MaxDocumentBytes, false, http.StatusNoContent},
		"one byte over":         {sandboxdiagnostic.MaxDocumentBytes + 1, false, http.StatusRequestEntityTooLarge},
		"over, length not said": {4 * sandboxdiagnostic.MaxDocumentBytes, true, http.StatusRequestEntityTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/pool-agent/pool-1/sandbox-diagnostics", strings.NewReader(document(test.size)))
			req.Header.Set("Content-Type", "application/json")
			if test.chunked {
				req.ContentLength = -1
			}
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", resp.Code, test.status, resp.Body)
			}
			if test.status == http.StatusNoContent {
				return
			}
			var problem struct{ Type string }
			if err := json.Unmarshal(resp.Body.Bytes(), &problem); err != nil || problem.Type != sandboxdiagnostic.ErrorTypeTooLarge {
				t.Fatalf("problem = %s (%v), want type %s", resp.Body, err, sandboxdiagnostic.ErrorTypeTooLarge)
			}
		})
	}
}
