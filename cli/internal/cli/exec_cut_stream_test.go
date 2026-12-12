package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/coder/websocket"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// A non-TTY exec whose attach stream ends before the command's exit frame,
// while the exec record still says running, has not finished: exec must not
// report it as a success.
func TestExecStreamCutWhileCommandRunsIsNotASuccess(t *testing.T) {
	const sandboxID = "sbx_23x11jnw03w11nf2"
	const execPath = "/projects/project-1/sandboxes/" + sandboxID + "/agent/execs"
	const running = `{"id":"ex_1","status":"running","command":["tick"],"workdir":"","tty":false,"createdAt":"2026-01-01T00:00:00Z"}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == execPath:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"exec":` + running + `}`))
		case r.Method == http.MethodGet && r.URL.Path == execPath+"/ex_1/attach":
			socket, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept attach: %v", err)
				return
			}
			conn := websocket.NetConn(context.Background(), socket, websocket.MessageBinary)
			_ = frame.Write(conn, frame.Stdout, []byte("tick 1\n"))
			// The stream is cut: the agent carrying it went away, and no exit
			// frame was sent.
			_ = socket.Close(websocket.StatusNormalClosure, "")
		case r.Method == http.MethodPost && r.URL.Path == execPath+"/ex_1/start":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(running))
		case r.Method == http.MethodGet && r.URL.Path == execPath+"/ex_1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(running))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	var stdout bytes.Buffer
	cmd := NewRootCommand()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "exec", sandboxID, "--", "tick"})

	err := cmd.Execute()
	if got := stdout.String(); got != "tick 1\n" {
		t.Fatalf("stdout = %q, want %q", got, "tick 1\n")
	}
	if err == nil {
		t.Fatal("exec returned success while the exec is still running and its stream was cut")
	}
}

// The error for a cut stream says what the exec's record says: still running,
// ended after the cut (so the output printed is short of it), or last posted
// by a discobox that has since stopped. It names where the rest of the output
// is, and the box's own words in it reach the terminal escaped.
func TestExecStreamCutNamesWhatTheExecDidAfter(t *testing.T) {
	const sandboxID = "sbx_23x11jnw03w11nf2"
	const execPath = "/projects/project-1/sandboxes/" + sandboxID + "/agent/execs"
	record := func(id, fields string) string {
		return `{"id":` + strconv.Quote(id) + `,"command":["tick"],"workdir":"","tty":false,"createdAt":"2026-01-01T00:00:00Z",` + fields + `}`
	}
	for _, tc := range []struct {
		name, execID, fields string
		want, refuse         []string
	}{
		{
			name: "running", execID: "ex_1", fields: `"status":"running"`,
			want: []string{"exec ex_1 has not finished: it is running", "\"discobox admin exec logs " + sandboxID + " ex_1\" prints its output"},
		},
		{
			name: "exited", execID: "ex_1", fields: `"status":"exited","exitCode":0`,
			want: []string{"exec ex_1 is exited with exit code 0, so the output above is incomplete"},
		},
		{
			name: "stored", execID: "ex_1", fields: `"status":"running","observedAt":"2026-01-01T00:00:00Z"`,
			want:   []string{"discobox " + sandboxID + " stopped before exec ex_1 reported a result"},
			refuse: []string{"has not finished"},
		},
		{
			name: "box words", execID: "ex_1", fields: `"status":"exited","exitCode":3,"error":"\u001b]52;c;aGk=\u0007"`,
			want:   []string{`exec ex_1 is exited with exit code 3: \x1b]52;c;aGk=\a`},
			refuse: []string{"\x1b", "\a"},
		},
		{
			name: "unplain id", execID: "ex$HOME", fields: `"status":"running"`,
			want:   []string{"its output is in its logs"},
			refuse: []string{"discobox admin exec logs"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running := record(tc.execID, `"status":"running"`)
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == execPath:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"exec":` + running + `}`))
				case r.Method == http.MethodGet && r.URL.Path == execPath+"/"+tc.execID+"/attach":
					socket, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Errorf("accept attach: %v", err)
						return
					}
					conn := websocket.NetConn(context.Background(), socket, websocket.MessageBinary)
					_ = frame.Write(conn, frame.Stdout, []byte("tick 1\n"))
					_ = socket.Close(websocket.StatusNormalClosure, "")
				case r.Method == http.MethodPost && r.URL.Path == execPath+"/"+tc.execID+"/start":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(running))
				case r.Method == http.MethodGet && r.URL.Path == execPath+"/"+tc.execID:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(record(tc.execID, tc.fields)))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			cmd := NewRootCommand()
			cmd.SetIn(strings.NewReader(""))
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "exec", sandboxID, "--", "tick"})

			err := cmd.Execute()
			if err == nil {
				t.Fatal("exec returned success for a cut stream")
			}
			for _, want := range append([]string{"the stream ended without an exit status"}, tc.want...) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to contain %q", err, want)
				}
			}
			for _, refuse := range tc.refuse {
				if strings.Contains(err.Error(), refuse) {
					t.Errorf("error = %q, want it not to contain %q", err, refuse)
				}
			}
		})
	}
}

// An exec is a success only when its record says it exited 0. One still going
// is not, though nothing failed: a caller here has seen its stream end without
// the exit (a TTY exec's Error frame, say), and the command is still running.
func TestSandboxExecOutcomeRefusesAnUnfinishedExec(t *testing.T) {
	for _, tc := range []struct {
		exec apimodel.SandboxExec
		want string
	}{
		{apimodel.SandboxExec{ID: "ex_1", Status: apiclientgen.SandboxExecStatusExited, ExitCode: apiclientgen.NewOptInt64(0)}, ""},
		{apimodel.SandboxExec{ID: "ex_1", Status: apiclientgen.SandboxExecStatusExited, ExitCode: apiclientgen.NewOptInt64(2)}, "process exited with code 2"},
		{apimodel.SandboxExec{ID: "ex_1", Status: apiclientgen.SandboxExecStatusRunning}, "exec ex_1 has not finished: it is running"},
		{apimodel.SandboxExec{ID: "ex_1", Status: apiclientgen.SandboxExecStatusStarting}, "exec ex_1 has not finished: it is starting"},
		{apimodel.SandboxExec{ID: "ex_1", Status: apiclientgen.SandboxExecStatusLost, Error: apiclientgen.NewOptString("unit vanished")}, "exec ex_1 lost: unit vanished"},
		{apimodel.SandboxExec{ID: "ex_1", Status: "\x1b]0;owned\a"}, `exec ex_1 has not finished: it is \x1b]0;owned\a`},
	} {
		err := sandboxExecOutcome("sbx_1", &tc.exec)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%s: outcome = %v, want %q", tc.exec.Status, err, tc.want)
		}
	}
}
