package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A terminal created through the API takes a prompt and no arguments (ADR
// 26-12-01-209 §2): the prompt is a file of the terminal's own, named in its
// environment and never typed, and deleting the terminal through the API
// removes it. A prompt is refused beside a command or a shell.
func TestATerminalsPromptIsAFileTheAPIDeleteRemoves(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	runner := &sandboxAgentFakeRunner{}
	cfg := testConfigWithRunner(t, publicKey, runner)
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		resp := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), method, "/api/projects/project-1/sandboxes/sandbox-1/execs"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecWrite))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(resp, req)
		return resp
	}

	for _, body := range []string{
		`{"command":["true"],"prompt":"fix it"}`,
		`{"shell":true,"prompt":"fix it"}`,
	} {
		if resp := do(http.MethodPost, "", body); resp.Code != http.StatusBadRequest {
			t.Fatalf("POST %s = %d, want 400: %s", body, resp.Code, resp.Body.String())
		}
	}

	resp := do(http.MethodPost, "", `{"prompt":"-n review the diff"}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("POST terminal = %d: %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Exec struct {
			ID             string   `json:"id"`
			StartupCommand []string `json:"startupCommand"`
		} `json:"exec"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil || body.Exec.ID == "" {
		t.Fatalf("POST terminal body %s: %v", resp.Body.String(), err)
	}
	created := body.Exec
	if strings.Contains(strings.Join(created.StartupCommand, " "), "review") {
		t.Fatalf("startupCommand = %q, want the prompt off the typed line", created.StartupCommand)
	}
	path := filepath.Join(filepath.Dir(cfg.RuntimeDir), "prompts", created.ID)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "-n review the diff" {
		t.Fatalf("prompt file = %q, %v", data, err)
	}

	if resp := do(http.MethodDelete, "/"+created.ID, ""); resp.Code/100 != 2 {
		t.Fatalf("DELETE terminal = %d: %s", resp.Code, resp.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("prompt file after delete: %v, want it removed", err)
	}
}
