package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

const diagnoseDocument = `{"id":"01NEW","sandboxId":"sbx_diagnose000000000000000","at":"2026-12-21T10:02:10.5Z","first":true,"serverVersion":"v1.2.3",
"operation":{"id":"01OP","kind":"start","trigger":"instruction","began":"2026-12-21T10:00:00Z","ended":"2026-12-21T10:02:10Z","outcome":"stalled","step":"starting-container","message":"no progress\nfor 2m"},
"steps":{"steps":[{"name":"placing-bundles","began":"2026-12-21T10:00:00Z","ended":"2026-12-21T10:00:09Z"},
 {"name":"starting-container","began":"2026-12-21T10:00:09Z","window":"silence","windowSeconds":120,"ceilingSeconds":600,"signals":[{"name":"console","value":"812","movedAt":"2026-12-21T10:00:10Z"}]},
 {"name":"forged\n\nOPERATION\n  outcome\tsucceeded\u202e","began":"2026-12-21T10:00:09Z"}]},
"pool":{"powerLock":{"held":true,"holder":"start","operationId":"01OP","began":"2026-12-21T10:00:00Z","waiting":2},"abandonedCalls":[{"operation":"stop","began":"2026-12-21T09:00:00Z"}],"rootLost":true,"started":true,"frozen":false,"pins":["platform@sha256:1","claude@sha256:2"]},
"provider":{"id":"ctr_1","status":"exited","exitCode":137,"oomKilled":true,"logTail":"last\twords\u001b]52;c;cHduZWQ=\u0007\n"},
"guest":{"journal":"line one\nline two\u001b[2J\n","error":"systemctl list-jobs did not answer within 30s","truncated":true}}`

func diagnoseServer(t *testing.T, summaries string) *App {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		const base = "/api/projects/project-1/sandboxes/sbx_diagnose000000000000000/diagnostics"
		switch r.URL.Path {
		case "/projects/project-1/sandboxes":
			_, _ = w.Write([]byte(`{"sandboxes":[{"id":"sbx_diagnose000000000000000","projectId":"project-1","createdByUserId":"user-1","poolId":"pool-1","displayName":"box","config":{"name":"box","image":""},"runtime":{"state":"ready","desiredState":"present","generation":1,"observedGeneration":1},"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}]}`))
		case base:
			_, _ = w.Write([]byte(`{"diagnostics":[` + summaries + `]}`))
		case base + "/01NEW", base + "/01OLD":
			_, _ = w.Write([]byte(strings.ReplaceAll(diagnoseDocument, "01NEW", strings.TrimPrefix(r.URL.Path, base+"/"))))
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"title":"Not Found","status":404,"detail":"sandbox diagnostic not found"}`))
		}
	}))
	t.Cleanup(server.Close)
	return &App{serverURL: server.URL, projectID: "project-1"}
}

const diagnoseSummaries = `{"id":"01NEW","operationId":"01OP","operation":"start","outcome":"stalled","step":"starting-container","at":"2026-12-21T10:02:10Z","receivedAt":"2026-12-21T10:02:11Z","first":true},
{"id":"01OLD","operationId":"01OP2","operation":"stop","outcome":"failed","at":"2026-12-20T10:02:10Z","receivedAt":"2026-12-20T10:02:11Z","first":false}`

func runDiagnose(t *testing.T, app *App, args ...string) (string, error) {
	t.Helper()
	cmd := app.newSandboxDiagnoseCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SetArgs(append([]string{"sbx_diagnose000000000000000"}, args...))
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

// The latest snapshot is printed to be read, with nothing of it acting on the
// terminal: its journal is whatever the discobox wrote.
func TestDiagnosePrintsTheLatestSnapshot(t *testing.T) {
	out, err := runDiagnose(t, diagnoseServer(t, diagnoseSummaries))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"DIAGNOSTIC 01NEW\n",
		"2026-12-21T10:02:10.5Z, the first of a run of failures",
		"after 2m10s",
		"    no progress\n    for 2m\n",
		"placing-bundles", "took 9s",
		"not ended after 2m1s, bound 2m of silence and 10m in all; console 812 at 2026-12-21T10:00:10Z",
		"held by this operation since 2026-12-21T10:00:00Z, 2 waiting",
		"stop, begun 2026-12-21T09:00:00Z",
		"platform@sha256:1, claude@sha256:2",
		"root lost",
		"137", `    last    words\x1b]52;c;cHduZWQ=\a`,
		`    line two\x1b[2J`,
		"systemctl list-jobs did not answer within 30s",
		"text was dropped",
		`forged\n\nOPERATION\n  outcome\tsucceeded\u202e`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.ContainsAny(out, "\x1b\x07\u202e") {
		t.Errorf("an escape sequence was printed raw: %q", out)
	}
}

func TestDiagnoseListsPicksAndPrintsJSON(t *testing.T) {
	app := diagnoseServer(t, diagnoseSummaries)
	out, err := runDiagnose(t, app, "--list")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err != nil || len(lines) != 3 || !strings.HasPrefix(lines[1], "01NEW  start") || !strings.Contains(lines[1], "stalled") || !strings.Contains(lines[1], "yes") || !strings.HasPrefix(lines[2], "01OLD  stop") {
		t.Fatalf("--list = %v:\n%s", err, out)
	}
	if out, err := runDiagnose(t, app, "--id", "01OLD"); err != nil || !strings.HasPrefix(out, "DIAGNOSTIC 01OLD\n") {
		t.Fatalf("--id = %v:\n%s", err, out)
	}
	if out, err := runDiagnose(t, app, "--id", "01GONE"); err == nil || !strings.Contains(err.Error(), "sandbox diagnostic not found") {
		t.Fatalf("--id of one that is gone = %v:\n%s", err, out)
	}
	if out, err := runDiagnose(t, app, "--id", "01OLD", "--list"); err == nil {
		t.Fatalf("--id with --list printed:\n%s", out)
	}
	app.output = "json"
	if out, err := runDiagnose(t, app); err != nil || !strings.Contains(out, `"journal": "line one\nline two\u001b[2J\n"`) {
		t.Fatalf("-o json = %v:\n%s", err, out)
	}
}

func TestDiagnoseOfADiscoboxWithNoSnapshotSaysSo(t *testing.T) {
	app := diagnoseServer(t, "")
	if _, err := runDiagnose(t, app); err == nil || !strings.Contains(err.Error(), "has no diagnostic snapshot") {
		t.Fatalf("err = %v", err)
	}
	if out, err := runDiagnose(t, app, "--list"); err != nil || strings.Count(out, "\n") != 1 {
		t.Fatalf("--list = %v:\n%s", err, out)
	}
}

// An event names the discobox's latest snapshot, and -o json carries the
// reference as the server sends it.
func TestAnEventNamesTheLatestDiagnostic(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	data := sandboxEventData{SandboxID: "sbx_a", State: "ready", RuntimeState: "stopped",
		LastDiagnostic: &sandboxEventDiagnostic{ID: "01NEW", At: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), Operation: "start", Outcome: "failed"}}
	for output, want := range map[string]string{
		"":     "power=stopped  diagnostic=01NEW",
		"json": `"lastDiagnostic":{"id":"01NEW","at":"2026-12-21T10:00:00Z","operation":"start","outcome":"failed"}`,
	} {
		out.Reset()
		if err := (&App{output: output}).writeSandboxEvent(cmd, sandboxEvent{Event: "sandbox.updated", Data: data}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), want) {
			t.Errorf("printed %q, want %q", out.String(), want)
		}
	}
}
