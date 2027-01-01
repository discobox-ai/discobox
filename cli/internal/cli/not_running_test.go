package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// notRunningServer refuses every read inside its discobox, which its own row
// gives the runtime state given.
func notRunningServer(t *testing.T, sandboxID, runtimeState string) *App {
	t.Helper()
	return conflictServer(t, sandboxID, runtimeState, "discobox "+sandboxID+" is not running")
}

// conflictServer refuses every read inside its discobox with a 409 that gives
// reason.
func conflictServer(t *testing.T, sandboxID, runtimeState, reason string) *App {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if strings.HasSuffix(r.URL.Path, sandboxID) {
			_, _ = w.Write([]byte(runTestSandboxJSON(sandboxID, runtimeState)))
			return
		}
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": reason})
	}))
	t.Cleanup(server.Close)
	return &App{serverURL: server.URL, autoStart: autoStartServerFalse}
}

func TestReadsOfADiscoboxThatIsNotRunning(t *testing.T) {
	const sandboxID = "sbx_9qk5n25t2hh2rv00"
	app := notRunningServer(t, sandboxID, "stopped")

	_, err := app.listSandboxExecs(t.Context(), "project-1", sandboxID, "")
	if !notRunning(err) || err.Error() != "request failed: 409 discobox "+sandboxID+" is not running" {
		t.Errorf("listing execs: %v", err)
	}
	if _, err := app.waitSandboxExecExit(t.Context(), "project-1", sandboxID, "ex_1"); err == nil || !strings.Contains(err.Error(), "stopped before exec ex_1 finished") {
		t.Errorf("waiting on an exec: %v", err)
	}
	if err := app.returnSandboxExecStatus(t.Context(), "project-1", sandboxID, "ex_1"); err == nil || !strings.Contains(err.Error(), "stopped before exec ex_1 reported a result") {
		t.Errorf("the outcome of an exec: %v", err)
	}
	if done, err := app.sandboxExecAttachDone(t.Context(), "project-1", sandboxID, primaryExecID); !done || err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("a broken attach: done = %v, err = %v; want it ended, naming the stop", done, err)
	}
	source := &apiDataSource{app: app, projectID: "project-1"}
	if _, err := source.Execs(t.Context(), sandboxID); !errors.Is(err, tui.ErrNotRunning) {
		t.Errorf("the console's execs: %v", err)
	}
	if _, err := source.Services(t.Context(), sandboxID); !errors.Is(err, tui.ErrNotRunning) {
		t.Errorf("the console's services: %v", err)
	}

	starting := notRunningServer(t, sandboxID, "starting")
	if done, _ := starting.sandboxExecAttachDone(t.Context(), "project-1", sandboxID, primaryExecID); done {
		t.Error("an attach to a discobox on its way up ended")
	}
}

// The server answers other reads with a 409 too, and the discobox may be running
// then, so its own reason is shown.
func TestAnotherConflictIsNotADiscoboxThatStopped(t *testing.T) {
	const sandboxID = "sbx_9qk5n25t2hh2rv00"
	for _, reason := range []string{
		"sandbox pool is not reachable: pool=pool_1 state=offline ready=false",
		"sandbox " + sandboxID + "'s guest init is unavailable. Run discobox admin box repair " + sandboxID,
		"sandbox pool is not assigned",
	} {
		t.Run(reason, func(t *testing.T) {
			app := conflictServer(t, sandboxID, "running", reason)
			source := &apiDataSource{app: app, projectID: "project-1"}
			_, waited := app.waitSandboxExecExit(t.Context(), "project-1", sandboxID, "ex_1")
			_, execs := source.Execs(t.Context(), sandboxID)
			_, services := source.Services(t.Context(), sandboxID)
			for what, err := range map[string]error{
				"waiting on an exec":      waited,
				"the outcome of an exec":  app.returnSandboxExecStatus(t.Context(), "project-1", sandboxID, "ex_1"),
				"the console's execs":     execs,
				"the console's services":  services,
				"the ports of a discobox": portsError(t, app, sandboxID),
			} {
				if err == nil || errors.Is(err, tui.ErrNotRunning) || !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "stopped") {
					t.Errorf("%s: %v; want the server's reason", what, err)
				}
			}
		})
	}
}

func portsError(t *testing.T, app *App, sandboxID string) error {
	t.Helper()
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	_, err = app.fetchSandboxPortTargets(t.Context(), client, "project-1", sandboxID)
	return err
}

// The ports are the discobox's answer now, and a server that still reports
// them in the discobox's row is not asked again.
func TestPortsAreReadFromTheRunningDiscobox(t *testing.T) {
	const sandboxID = "sbx_9qk5n25t2hh2rv00"
	for name, tc := range map[string]struct {
		runtimeState, agentStatus string
		status                    int
		want                      []int
		asked                     int
		fails                     bool
	}{
		"running":                       {"running", `{"sessions":[]}`, http.StatusOK, []int{8080}, 1, false},
		"running, nothing reported yet": {"running", "", http.StatusOK, []int{8080}, 1, false},
		"stopped":                       {"stopped", `{"sessions":[]}`, http.StatusOK, nil, 0, false},
		"stopping":                      {"running", `{"sessions":[]}`, http.StatusConflict, nil, 1, false},
		"not answering":                 {"running", `{"sessions":[]}`, http.StatusBadGateway, nil, 1, true},
		"an older server":               {"running", `{"ports":[{"port":3000,"protocol":"http","firstSeenAt":"2026-01-01T00:00:00Z","addresses":[]}]}`, http.StatusNotFound, []int{3000}, 0, false},
		"an older server, no report":    {"running", "", http.StatusNotFound, nil, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				if strings.HasSuffix(r.URL.Path, "/agent/status") {
					asked++
					if r.URL.RawQuery != "only=ports" {
						t.Errorf("query = %q", r.URL.RawQuery)
					}
					w.WriteHeader(tc.status)
					if tc.status == http.StatusConflict {
						_, _ = w.Write([]byte(`{"error":"discobox ` + sandboxID + ` is not running, and this request does not start it"}`))
						return
					}
					// A member this CLI does not know is no error.
					_, _ = w.Write([]byte(`{"ports":[{"port":8080,"protocol":"http","firstSeenAt":"2026-01-01T00:00:00Z","addresses":["0.0.0.0"]}],"sources":[],"added":1}`))
					return
				}
				var sandbox map[string]any
				if err := json.Unmarshal([]byte(runTestSandboxJSON(sandboxID, tc.runtimeState)), &sandbox); err != nil {
					t.Error(err)
				}
				if tc.agentStatus != "" {
					sandbox["runtime"].(map[string]any)["agentStatus"] = json.RawMessage(tc.agentStatus)
				}
				_ = json.NewEncoder(w).Encode(sandbox)
			}))
			defer server.Close()
			app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
			client, err := app.apiClient()
			if err != nil {
				t.Fatal(err)
			}
			targets, err := app.fetchSandboxPortTargets(t.Context(), client, "project-1", sandboxID)
			if (err != nil) != tc.fails {
				t.Fatalf("err = %v", err)
			}
			var ports []int
			for _, target := range targets {
				ports = append(ports, target.Port)
			}
			if len(ports) != len(tc.want) || len(ports) > 0 && ports[0] != tc.want[0] {
				t.Errorf("ports = %v, want %v", ports, tc.want)
			}
			if asked != tc.asked {
				t.Errorf("the discobox was asked %d times, want %d", asked, tc.asked)
			}
			row, ok, err := (&apiDataSource{app: app, client: client, projectID: "project-1"}).Detail(t.Context(), tui.ListFocus{ID: sandboxID})
			if err != nil || !ok || len(row.Ports) != len(tc.want) {
				t.Errorf("the console's row has ports %v, %v, %v; want %v", row.Ports, ok, err, tc.want)
			}
		})
	}
}

// A pool that is away for a while is said once, and what is forwarded stays.
func TestProxyKeepsItsPortsWhileThePoolCannotBeReached(t *testing.T) {
	const sandboxID = "sbx_9qk5n25t2hh2rv00"
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	away := `{"error":"sandbox pool is not reachable: pool=pool_1 state=active ready=false"}`
	registering := `{"error":"sandbox pool is not reachable: pool=pool_1 state=registering ready=false"}`
	answers := []string{"", away, away, away, registering, registering, "", away, away}
	asked := 0
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if !strings.HasSuffix(r.URL.Path, "/agent/status") {
			_, _ = w.Write([]byte(runTestSandboxJSON(sandboxID, "running")))
			return
		}
		// One loop asks, so the requests come one at a time.
		asked++
		if asked > len(answers) {
			stop()
			return
		}
		if refusal := answers[asked-1]; refusal != "" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(refusal))
			return
		}
		_, _ = w.Write([]byte(`{"ports":[{"port":48080,"protocol":"http","firstSeenAt":"2026-01-01T00:00:00Z","addresses":["0.0.0.0"]}]}`))
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	var status bytes.Buffer
	if err := app.runProxy(ctx, client, "project-1", sandboxID, proxyOptions{address: "127.0.0.1", interval: time.Millisecond}, nil, &status); err != nil {
		t.Fatal(err)
	}
	said := status.String()
	if !strings.Contains(said, "-> discobox 48080") || strings.Contains(said, "stopped listening") {
		t.Error("want the port forwarded, and never said to have stopped listening")
	}
	for line, want := range map[string]int{"state=active": 2, "state=registering": 1} {
		if got := strings.Count(said, line); got != want {
			t.Errorf("%q was said %d times, want %d", line, got, want)
		}
	}
	if t.Failed() {
		t.Log(said)
	}
}
