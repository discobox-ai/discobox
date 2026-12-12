package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/client"
	idpkg "github.com/discobox-ai/x/id"
)

// runDriveCommand runs a top-level terminal command against a server that
// answers its nth request with replies[n] (the last one again past the end),
// and returns every request it was sent, what it printed, and what it said on
// stderr.
func runDriveCommand(t *testing.T, replies []string, args ...string) ([]terminalCall, string, string, error) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []terminalCall
	)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		call := terminalCall{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery}
		if data, _ := io.ReadAll(r.Body); len(data) > 0 {
			_ = json.Unmarshal(data, &call.body)
		}
		reply := replies[min(len(calls), len(replies)-1)]
		calls = append(calls, call)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	defer server.Close()
	out := new(strings.Builder)
	cmd := NewRootCommand()
	cmd.SetOut(out)
	stderr := new(strings.Builder)
	cmd.SetErr(stderr)
	cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1"}, args...))
	err := cmd.Execute()
	return calls, out.String(), stderr.String(), err
}

// send types its words as one text part, on the primary terminal unless -t
// names another, and prints nothing (ADR 26-11-04-204 §2).
func TestSendTypesTextAndPrintsNothing(t *testing.T) {
	sandboxID := testSandboxID(t)
	calls, out, _, err := runDriveCommand(t, []string{`{"resumeAfter":"2026-11-04T00:00:01.5Z"}`}, "send", sandboxID, "run the", "tests Enter")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if out != "" {
		t.Fatalf("send printed %q, want nothing", out)
	}
	if len(calls) != 1 || calls[0].path != "/projects/project-1/sandboxes/"+sandboxID+"/agent/execs/primary/input" {
		t.Fatalf("requests = %+v, want one input to the primary terminal", calls)
	}
	if parts := jsonOf(t, calls[0].body["input"]); parts != `[{"text":"run the tests Enter"}]` {
		t.Fatalf("input = %s, want every word as text", parts)
	}

	terminalID, err := idpkg.New("exec")
	if err != nil {
		t.Fatal(err)
	}
	calls, out, _, err = runDriveCommand(t, []string{`{"resumeAfter":"2026-11-04T00:00:01.5Z"}`}, "-o", "json", "send", sandboxID, "-t", terminalID, "hi")
	if err != nil {
		t.Fatalf("send -o json: %v", err)
	}
	if !strings.Contains(calls[0].path, "/execs/"+terminalID+"/input") || !strings.Contains(out, `"resumeAfter": "2026-11-04T00:00:01.5Z"`) {
		t.Fatalf("send -t TERMINAL -o json: request %s printed %q", calls[0].path, out)
	}
}

// send-key presses keys by their tmux names, and refuses a word that names no
// key rather than typing it.
func TestSendKeyPressesKeysAndRefusesText(t *testing.T) {
	sandboxID := testSandboxID(t)
	calls, out, _, err := runDriveCommand(t, []string{`{"resumeAfter":"2026-11-04T00:00:01Z"}`}, "send-key", sandboxID, "Escape", "BSpace", "Space", "C-c", "Enter")
	if err != nil {
		t.Fatalf("send-key: %v", err)
	}
	if out != "" {
		t.Fatalf("send-key printed %q, want nothing", out)
	}
	if parts := jsonOf(t, calls[0].body["input"]); parts != `[{"key":"Escape"},{"key":"Backspace"},{"key":"Space"},{"key":"C-c"},{"key":"Enter"}]` {
		t.Fatalf("input = %s", parts)
	}

	calls, _, _, err = runDriveCommand(t, []string{`{}`}, "send-key", sandboxID, "Enter", "Entr")
	if err == nil || !strings.Contains(err.Error(), `"Entr" names no key`) {
		t.Fatalf("send-key Entr: err = %v, want it refused as no key", err)
	}
	if len(calls) != 0 {
		t.Fatalf("send-key with a misspelled key sent %+v, want nothing sent", calls)
	}
}

// capture prints every row of the screen, blank ones included; --trim drops
// the blank rows below the last line written.
func TestCapturePrintsEveryRowUnlessTrimmed(t *testing.T) {
	sandboxID := testSandboxID(t)
	screen := `{"rows":4,"cols":20,"cursorRow":0,"cursorCol":0,"cursorVisible":true,"altScreen":false,"lines":["$ make test","","ok",""],"scrollback":["earlier"],"exited":false}`
	calls, out, _, err := runDriveCommand(t, []string{screen}, "capture", sandboxID, "--scrollback", "5")
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if calls[0].path != "/projects/project-1/sandboxes/"+sandboxID+"/agent/execs/primary/screen" || calls[0].query != "scrollback=5" {
		t.Fatalf("request = %+v", calls[0])
	}
	if out != "earlier\n$ make test\n\nok\n\n" {
		t.Fatalf("capture = %q, want every row", out)
	}
	_, out, _, err = runDriveCommand(t, []string{screen}, "capture", sandboxID, "--scrollback", "5", "--trim")
	if err != nil {
		t.Fatalf("capture --trim: %v", err)
	}
	if out != "earlier\n$ make test\n\nok\n" {
		t.Fatalf("capture --trim = %q, want the blank rows below the last line dropped", out)
	}
}

// A misspelled keyword is refused, naming the keyword it is close to, rather
// than waited on as a hook no harness emits until --for runs out.
func TestParseWaitUntilRefusesAMisspelledKeyword(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"exited", "exit"},
		{"blokced", "blocked"},
		{"idel", "idle"},
		{"idel=10s", "idle=10s"},
		{"Idle=10s", "idle=10s"},
		{"idle:10s", "idle=10s"},
		{"blokced:permission", "blocked:permission"},
		{"blocked=question", "blocked:question"},
		{"exited:now", "exit"},
	} {
		until, err := parseWaitUntil([]string{tc.value})
		if err == nil {
			t.Errorf("--until %s: accepted as hooks %q, want it refused as a misspelling of %q", tc.value, until.hooks, tc.want)
			continue
		}
		if !strings.Contains(err.Error(), `"`+tc.want+`"`) {
			t.Errorf("--until %s: err = %v, want it to suggest %q", tc.value, err, tc.want)
		}
	}
}

// capture on a discobox that is still starting says so: it has no screen yet,
// and the server's answer for a box that has posted nothing — start it with
// `discobox start` — is wrong for a box already starting.
func TestCaptureOnAStartingDiscoboxSaysItIsStarting(t *testing.T) {
	// A sandbox ID can contain the digits of the HTTP status.
	const sandboxID = "sbx_2se4vc7gwz6f409e"
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID):
			_, _ = w.Write([]byte(`{"id":"` + sandboxID + `","displayName":"box","projectId":"project-1","createdByUserId":"user-1","config":{"name":"box","image":""},` +
				`"runtime":{"state":"pending","runtimeState":"starting","displayState":"starting","desiredState":"present","generation":1,"observedGeneration":1},` +
				`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
		case strings.HasSuffix(r.URL.Path, "/execs/primary/screen"):
			// What the server answers from the inventory of a box that has
			// posted none yet.
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"discobox ` + sandboxID + ` is not running and has posted nothing to read. Reading it does not start it: start it with ` + "`discobox start " + sandboxID + "`" + `, and what it then posts is readable whether it is running or not"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unexpected ` + r.Method + ` ` + r.URL.Path + `"}`))
		}
	}))
	defer server.Close()
	out, errOut := new(strings.Builder), new(strings.Builder)
	cmd := NewRootCommand()
	cmd.SetOut(out)
	cmd.SetErr(errOut)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "capture", sandboxID})
	err := cmd.Execute()
	var exit client.ExitError
	if !errors.As(err, &exit) || exit.Code != 124 {
		t.Fatalf("capture on a starting discobox: err = %v, want exit 124", err)
	}
	if want := "discobox " + sandboxID + " is still starting\n"; errOut.String() != want {
		t.Fatalf("capture stderr = %q, want %q", errOut, want)
	}
}

// A refused capture reads the box: whichever way the refusal came, a box
// starting or being repaired is still starting (exit 124, not waited on), one
// that failed says why, and any other refusal stands as the server gave it.
func TestCaptureRefusedReadsTheDiscobox(t *testing.T) {
	sandboxID := testSandboxID(t)
	sandboxJSON := func(display, errorMessage string) string {
		extra := ""
		if errorMessage != "" {
			extra = `,"errorMessage":` + jsonString(errorMessage)
		}
		return `{"id":"` + sandboxID + `","displayName":"box","projectId":"project-1","createdByUserId":"user-1","config":{"name":"box","image":""},` +
			`"runtime":{"state":"pending","runtimeState":"stopped","displayState":"` + display + `","desiredState":"present","generation":1,"observedGeneration":1` + extra + `},` +
			`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
	}
	// plainNotFound refuses the screen as the pool does a box it has not
	// made: plain text, which the transport hands back as an error.
	serve := func(display, errorMessage string, plainNotFound bool) (*httptest.Server, *atomic.Int32) {
		screens := new(atomic.Int32)
		return httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID):
				_, _ = w.Write([]byte(sandboxJSON(display, errorMessage)))
			case strings.HasSuffix(r.URL.Path, "/execs/primary/screen"):
				screens.Add(1)
				if plainNotFound {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte("sandbox not found\n"))
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"discobox is not running and has posted nothing to read. Reading it does not start it: start it with ` + "`discobox start " + sandboxID + "`" + `"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"unexpected ` + r.Method + ` ` + r.URL.Path + `"}`))
			}
		})), screens
	}
	capture := func(serverURL string) (string, string, error) {
		out, errOut := new(strings.Builder), new(strings.Builder)
		cmd := NewRootCommand()
		cmd.SetOut(out)
		cmd.SetErr(errOut)
		cmd.SetArgs([]string{"--server", serverURL, "--project", "project-1", "capture", sandboxID})
		err := cmd.Execute()
		return out.String(), errOut.String(), err
	}

	for _, tc := range []struct {
		name          string
		display       string
		plainNotFound bool
		said          string
	}{
		{name: "starting, refused by the pool's plain 404", display: "starting", plainNotFound: true, said: "is still starting"},
		{name: "repairing", display: "repairing", said: "is still repairing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, screens := serve(tc.display, "", tc.plainNotFound)
			defer server.Close()
			out, errOut, err := capture(server.URL)
			var exit client.ExitError
			if !errors.As(err, &exit) || exit.Code != 124 {
				t.Fatalf("capture on a %s discobox: err = %v, want exit 124", tc.display, err)
			}
			if out != "" || !strings.Contains(errOut, tc.said) || strings.Contains(errOut, "not found") {
				t.Fatalf("capture printed %q and %q, want nothing and %q", out, errOut, tc.said)
			}
			if n := screens.Load(); n != 1 {
				t.Fatalf("capture read the screen %d times, want once: it does not wait", n)
			}
		})
	}

	t.Run("failed", func(t *testing.T) {
		server, _ := serve("error", "feature node: install failed\n\u001b]52;c;cHduZWQ=\u0007", true)
		defer server.Close()
		_, _, err := capture(server.URL)
		if err == nil || !strings.Contains(err.Error(), "discobox failed: feature node: install failed") || strings.ContainsAny(err.Error(), "\x1b\x07") {
			t.Fatalf("capture on a failed discobox: err = %q, want its failure, escaped", err)
		}
	})

	t.Run("stopped keeps the server's answer", func(t *testing.T) {
		server, _ := serve("stopped", "", false)
		defer server.Close()
		_, _, err := capture(server.URL)
		if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "discobox start") {
			t.Fatalf("capture on a stopped discobox with nothing posted: err = %v, want the server's refusal telling to start it", err)
		}
	})

	t.Run("no answer at all is not read as the box", func(t *testing.T) {
		server, _ := serve("starting", "", false)
		url := server.URL
		server.Close()
		_, _, err := capture(url)
		var exit client.ExitError
		if err == nil || errors.As(err, &exit) {
			t.Fatalf("capture with the server gone: err = %v, want the transport's failure", err)
		}
	})
}

// capture of a terminal whose program has exited prints its last screen as
// ever, and says on stderr that it is the last and takes no input: nothing
// else tells the caller that what it sends next goes nowhere.
func TestCaptureSaysWhenTheProgramHasExited(t *testing.T) {
	sandboxID := testSandboxID(t)
	live := `{"rows":1,"cols":20,"cursorRow":0,"cursorCol":0,"cursorVisible":true,"altScreen":false,"lines":["$ exit"],"scrollback":[],"exited":false}`
	_, out, stderr, err := runDriveCommand(t, []string{live}, "capture", sandboxID)
	if err != nil || out != "$ exit\n" || stderr != "" {
		t.Fatalf("capture of a live terminal = %q, stderr %q, %v; want the screen and nothing on stderr", out, stderr, err)
	}
	exited := strings.Replace(live, `"exited":false`, `"exited":true`, 1)
	_, out, stderr, err = runDriveCommand(t, []string{exited}, "capture", sandboxID)
	if err != nil || out != "$ exit\n" || stderr != terminalExitedNote+"\n" {
		t.Fatalf("capture of an exited terminal = %q, stderr %q, %v; want the screen and the note on stderr", out, stderr, err)
	}
}

func TestParseWaitUntil(t *testing.T) {
	for _, tc := range []struct {
		untils  []string
		program string
		hooks   string
		bare    string
		quiet   string
		exit    bool
		err     string
	}{
		{untils: []string{"done", "error"}, program: `[{"state":"done"},{"state":"error"}]`},
		{untils: []string{"blocked", "blocked:question"}, program: `[{"state":"blocked"},{"state":"blocked","kind":"question"},{"state":"error"}]`},
		{untils: []string{"blocked:needs-input", "blocked:blocked"}, program: `[{"state":"blocked","kind":"needs-input"},{"state":"blocked","kind":"blocked"},{"state":"error"}]`},
		{untils: []string{"idle"}, program: `[{"state":"idle"},{"state":"error"}]`, quiet: "5s"},
		{untils: []string{"idle=10s", "idle=3s"}, program: `[{"state":"idle"},{"state":"error"}]`, quiet: "3s"},
		{untils: []string{"exit", "Stop", "hook:idle", "session.idle"}, hooks: `["Stop","idle","session.idle"]`, bare: `["Stop","session.idle"]`, exit: true},
		{untils: []string{"finished"}, err: "was removed"},
		{untils: nil, err: "nothing to wait for"},
		{untils: []string{"blocked:questoin"}, err: "a blocked kind is permission, question, auth, needs-input, blocked"},
		{untils: []string{"idle=1.5s"}, err: "whole number of seconds"},
		{untils: []string{"idle=0s"}, err: "whole number of seconds"},
		{untils: []string{"hook:"}, err: "names no hook"},
		{untils: []string{"Exit"}, err: `did you mean "exit"? (hook:Exit for a hook of that name)`},
		{untils: []string{"hook:exited", "quit", "SessionEnd", "idleness", "Stop"}, hooks: `["exited","quit","SessionEnd","idleness","Stop"]`},
	} {
		until, err := parseWaitUntil(tc.untils)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: err = %v, want %q", tc.untils, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.untils, err)
			continue
		}
		if tc.program != "" && jsonOf(t, until.program) != tc.program {
			t.Errorf("%q: program = %s, want %s", tc.untils, jsonOf(t, until.program), tc.program)
		}
		if tc.hooks != "" && jsonOf(t, until.hooks) != tc.hooks {
			t.Errorf("%q: hooks = %s, want %s", tc.untils, jsonOf(t, until.hooks), tc.hooks)
		}
		if tc.bare != "" && jsonOf(t, until.bare) != tc.bare {
			t.Errorf("%q: bare hooks = %s, want %s", tc.untils, jsonOf(t, until.bare), tc.bare)
		}
		if tc.quiet != "" && until.quiet.String() != tc.quiet {
			t.Errorf("%q: quiet = %s, want %s", tc.untils, until.quiet, tc.quiet)
		}
		if until.exit != tc.exit {
			t.Errorf("%q: exit = %v, want %v", tc.untils, until.exit, tc.exit)
		}
	}
}

// With no --after, the first wait counts from the terminal's last input, and
// one that runs out its 60s is made again from where it left off until
// something holds: here the agent finishing (ADR 26-11-04-204 §§4-5).
func TestWaitCountsFromTheLastInputAndCallsAgainUntilSomethingHolds(t *testing.T) {
	sandboxID := testSandboxID(t)
	calls, out, _, err := runDriveCommand(t, []string{
		`{"reason":"timeout","resumeAfter":"2026-11-04T00:00:01.5Z"}`,
		`{"reason":"program","programStatus":{"state":"done","reportedAt":"2026-11-04T00:01:30Z"},"resumeAfter":"2026-11-04T00:01:30.25Z"}`,
	}, "wait", sandboxID, "--until", "done", "--until", "blocked")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if out != "done 2026-11-04T00:01:30.25Z\n" {
		t.Fatalf("wait printed %q, want what held and the resume point", out)
	}
	if len(calls) != 2 {
		t.Fatalf("wait made %d calls, want 2", len(calls))
	}
	first, second := calls[0].body, calls[1].body
	if until := first["until"].(map[string]any); until["fromLastInput"] != true || until["after"] != nil {
		t.Fatalf("first wait = %s, want it counting from the last input", jsonOf(t, first))
	}
	if first["timeoutSeconds"] != float64(60) {
		t.Fatalf("first wait timeout = %v, want the route's 60s", first["timeoutSeconds"])
	}
	if until := second["until"].(map[string]any); until["after"] != "2026-11-04T00:00:01.5Z" || until["fromLastInput"] != nil {
		t.Fatalf("second wait = %s, want it resuming where the first left off", jsonOf(t, second))
	}
	if states := jsonOf(t, first["until"].(map[string]any)["programStates"]); states != `[{"state":"done"},{"state":"blocked"},{"state":"error"}]` {
		t.Fatalf("program states = %s", states)
	}
}

// --after replaces the last input as the point the wait counts from, and the
// answer names what held as --until would write it.
func TestWaitAnswersInTheWordsItWasAsked(t *testing.T) {
	sandboxID := testSandboxID(t)
	for _, tc := range []struct{ reply, want string }{
		{`{"reason":"program","programStatus":{"state":"blocked","kind":"question","reportedAt":"2026-11-04T00:00:02Z"},"resumeAfter":"P"}`, "blocked:question P\n"},
		{`{"reason":"program","programStatus":{"state":"blocked","reportedAt":"2026-11-04T00:00:02Z"},"resumeAfter":"P"}`, "blocked P\n"},
		{`{"reason":"program","programStatus":{"state":"idle","reportedAt":"2026-11-04T00:00:02Z"},"resumeAfter":"P"}`, "idle P\n"},
		{`{"reason":"quiet","resumeAfter":"P"}`, "idle P\n"},
		{`{"reason":"exit","resumeAfter":"P"}`, "exit P\n"},
		{`{"reason":"hook","hook":{"id":"evt_2","terminalId":"exec_1","provider":"opencode","event":"session.idle","canonicalEvent":"Stop","payload":{},"createdAt":"2026-11-04T00:00:02Z"},"resumeAfter":"P"}`, "hook:Stop evt_2 P\n"},
		{`{"reason":"hook","hook":{"id":"evt_3","terminalId":"exec_1","provider":"x","event":"odd\u001b[2J","payload":{},"createdAt":"2026-11-04T00:00:02Z"},"resumeAfter":"P"}`, "hook:odd\\x1b[2J evt_3 P\n"},
	} {
		calls, out, _, err := runDriveCommand(t, []string{tc.reply}, "wait", sandboxID, "--until", "blocked", "--until", "idle", "--until", "error", "--until", "exit", "--until", "hook:Stop", "--after", "2026-11-04T00:00:01Z")
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
		if out != tc.want {
			t.Errorf("wait printed %q, want %q", out, tc.want)
		}
		if until := calls[0].body["until"].(map[string]any); until["after"] != "2026-11-04T00:00:01Z" || until["fromLastInput"] != nil {
			t.Fatalf("wait = %s, want it counting from --after", jsonOf(t, calls[0].body))
		}
	}
}

// An error the agent reports ends a wait on an agent state, says
// error, and exits 1 with what the agent said: here the primary runner's word
// that the harness exited at start (#1889).
func TestWaitEndsOnTheAgentsErrorAndExits1(t *testing.T) {
	sandboxID := testSandboxID(t)
	for _, until := range []string{"done", "blocked", "idle", "error"} {
		calls, out, _, err := runDriveCommand(t, []string{
			`{"reason":"program","programStatus":{"state":"error","app":"discobox","msg":"the harness exited with status 1\u001b[2J","reportedAt":"2026-11-04T00:00:02Z"},"resumeAfter":"P"}`,
		}, "wait", sandboxID, "--until", until)
		if err == nil || err.Error() != "the agent reported an error: the harness exited with status 1[2J" {
			t.Fatalf("wait --until %s: err = %v, want the agent's error, made displayable", until, err)
		}
		if out != "error P\n" {
			t.Fatalf("wait --until %s printed %q, want error and the resume point", until, out)
		}
		if states := jsonOf(t, calls[0].body["until"].(map[string]any)["programStates"]); !strings.Contains(states, `{"state":"error"}`) {
			t.Fatalf("wait --until %s asked for %s, want the agent's error among them", until, states)
		}
	}
}

// --for gives up when it has passed, says timeout, and exits 124. A call never
// asks for more than what is left of it.
func TestWaitForGivesUpAndExits124(t *testing.T) {
	sandboxID := testSandboxID(t)
	calls, out, _, err := runDriveCommand(t, []string{`{"reason":"timeout","resumeAfter":"2026-11-04T00:00:01Z"}`}, "wait", sandboxID, "--until", "done", "--for", "1s")
	var exit client.ExitError
	if !errors.As(err, &exit) || exit.Code != 124 {
		t.Fatalf("wait --for 1s: err = %v, want exit 124", err)
	}
	if out != "timeout 2026-11-04T00:00:01Z\n" {
		t.Fatalf("wait --for printed %q, want timeout and the resume point", out)
	}
	if calls[0].body["timeoutSeconds"] != float64(1) {
		t.Fatalf("wait --for 1s asked the route for %v seconds, want 1", calls[0].body["timeoutSeconds"])
	}

	if _, _, _, err := runDriveCommand(t, []string{`{}`}, "wait", sandboxID); err == nil || !strings.Contains(err.Error(), "nothing to wait for") {
		t.Fatalf("wait with no --until: err = %v, want it refused", err)
	}
}

// --for 0s checks once: one call, then timeout and the resume point, exit
// 124, as any --for that passes. Zero is not "no limit"; leaving --for out is.
func TestWaitForZeroChecksOnce(t *testing.T) {
	sandboxID := testSandboxID(t)
	done := make(chan struct{})
	var (
		calls []terminalCall
		out   string
		err   error
	)
	go func() {
		defer close(done)
		calls, out, _, err = runDriveCommand(t, []string{`{"reason":"timeout","resumeAfter":"2026-11-04T00:00:01Z"}`}, "wait", sandboxID, "--until", "blocked", "--for", "0s")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("wait --for 0s still waiting after 5s, want it to check once and give up")
	}
	var exit client.ExitError
	if !errors.As(err, &exit) || exit.Code != 124 {
		t.Fatalf("wait --for 0s: err = %v, want exit 124", err)
	}
	if out != "timeout 2026-11-04T00:00:01Z\n" {
		t.Fatalf("wait --for 0s printed %q, want timeout and the resume point", out)
	}
	if len(calls) != 1 {
		t.Fatalf("wait --for 0s made %d calls, want 1", len(calls))
	}
	if calls[0].body["timeoutSeconds"] != float64(1) {
		t.Fatalf("wait --for 0s asked the route for %v seconds, want its shortest, 1", calls[0].body["timeoutSeconds"])
	}
}

// wait on a discobox that is still starting waits for it to start, within
// --for, and then waits on its terminal; one whose start fails exits with why;
// one stopped is named, not started; one still starting when --for passes
// exits 124. The terminal's wait is an observe and refuses a discobox not yet
// running (ADR 26-10-12-711 §1), so the waiting for the start is the CLI's.
func TestWaitOnAStartingDiscoboxWaitsForItToStart(t *testing.T) {
	sandboxID := testSandboxID(t)
	sandboxJSON := func(state, display, errorMessage string, more ...string) string {
		extra, runtimeState := strings.Join(more, ""), display
		if display == "error" {
			runtimeState = "stopped" // runtimeState is the container's; a failed start left none running
		}
		if errorMessage != "" {
			extra += `,"errorMessage":` + jsonString(errorMessage)
		}
		return `{"id":"` + sandboxID + `","displayName":"box","projectId":"project-1","createdByUserId":"user-1","config":{"name":"box","image":""},` +
			`"runtime":{"state":"` + state + `","runtimeState":"` + runtimeState + `","displayState":"` + display + `","desiredState":"present","generation":1,"observedGeneration":1` + extra + `},` +
			`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
	}
	serve := func(started func(gets int) string) (*httptest.Server, *int) {
		var mu sync.Mutex
		gets, waits := 0, new(int)
		running := false
		return httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID):
				gets++
				body := started(gets)
				running = strings.Contains(body, `"displayState":"running"`)
				_, _ = w.Write([]byte(body))
			case strings.HasSuffix(r.URL.Path, "/execs/primary/wait"):
				*waits++
				if !running {
					// What the pool answers for a box it has not made yet:
					// plain text, which the transport hands back as an error.
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte("sandbox not found\n"))
					return
				}
				_, _ = w.Write([]byte(`{"reason":"program","programStatus":{"state":"done","reportedAt":"2026-11-04T00:01:30Z"},"resumeAfter":"P"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"unexpected ` + r.Method + ` ` + r.URL.Path + `"}`))
			}
		})), waits
	}
	run := func(serverURL string, args ...string) (string, string, error) {
		out, errOut := new(strings.Builder), new(strings.Builder)
		cmd := NewRootCommand()
		cmd.SetOut(out)
		cmd.SetErr(errOut)
		cmd.SetArgs(append([]string{"--server", serverURL, "--project", "project-1"}, args...))
		err := cmd.Execute()
		return out.String(), errOut.String(), err
	}

	t.Run("starts", func(t *testing.T) {
		server, waits := serve(func(gets int) string {
			if gets < 3 {
				return sandboxJSON("pending", "starting", "")
			}
			return sandboxJSON("ready", "running", "")
		})
		defer server.Close()
		out, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err != nil {
			t.Fatalf("wait on a starting discobox: %v, want it to wait for the start", err)
		}
		if out != "done P\n" {
			t.Fatalf("wait printed %q, want the agent's state once started", out)
		}
		if *waits != 2 {
			t.Fatalf("wait called the terminal %d times, want once refused and once after the start", *waits)
		}
	})

	t.Run("fails to start", func(t *testing.T) {
		server, _ := serve(func(gets int) string {
			if gets < 2 {
				return sandboxJSON("pending", "starting", "")
			}
			return sandboxJSON("failed", "error", "feature node: install failed")
		})
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err == nil || !strings.Contains(err.Error(), "feature node: install failed") {
			t.Fatalf("wait on a discobox that fails to start: err = %v, want the start's failure", err)
		}
	})

	t.Run("stopped", func(t *testing.T) {
		server, waits := serve(func(int) string { return sandboxJSON("ready", "stopped", "") })
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err == nil || !strings.Contains(err.Error(), "is stopped") || strings.Contains(err.Error(), "not found") {
			t.Fatalf("wait on a stopped discobox: err = %v, want it to say the box is stopped", err)
		}
		if *waits != 1 {
			t.Fatalf("wait called the terminal %d times on a stopped discobox, want once", *waits)
		}
	})

	t.Run("still starting when --for passes", func(t *testing.T) {
		server, _ := serve(func(int) string { return sandboxJSON("pending", "starting", "") })
		defer server.Close()
		out, errOut, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "1s")
		var exit client.ExitError
		if !errors.As(err, &exit) || exit.Code != 124 {
			t.Fatalf("wait --for 1s on a box that does not start: err = %v, want exit 124", err)
		}
		if out != "" || !strings.Contains(errOut, "still starting") {
			t.Fatalf("wait printed %q and %q, want nothing and that the box is still starting", out, errOut)
		}
	})

	t.Run("provisioning fails with no message of the server's", func(t *testing.T) {
		server, _ := serve(func(int) string {
			return sandboxJSON("ready", "error", "", `,"agentStatus":{"provision":{"ready":false,"error":"feature node: install failed"}}`)
		})
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err == nil || !strings.Contains(err.Error(), "discobox preparation failed: feature node: install failed") {
			t.Fatalf("wait on a discobox whose provisioning failed: err = %v, want the agent's reason", err)
		}
	})

	t.Run("a failure the box wrote is escaped", func(t *testing.T) {
		server, _ := serve(func(int) string { return sandboxJSON("failed", "error", "install failed\n\u001b]52;c;cHduZWQ=\u0007") })
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done")
		if err == nil || strings.ContainsAny(err.Error(), "\x1b\x07") || !strings.Contains(err.Error(), "install failed\n") {
			t.Fatalf("wait on a discobox that failed: err = %q, want its reason with the escape sequence escaped and its lines kept", err)
		}
	})

	// The agent starts the primary terminal once provisioning is ready, and
	// refuses it until then even though the discobox reads running.
	// refusals < 0 refuses every call; ended has the refusal say the terminal
	// ended, as the agent says of a restarted box's previous primary.
	primaryNotUp := func(refusals int, ended bool) (*httptest.Server, *int) {
		var mu sync.Mutex
		waits := new(int)
		return httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(sandboxJSON("ready", "running", "")))
				return
			}
			*waits++
			if refusals < 0 || *waits <= refusals {
				w.WriteHeader(http.StatusConflict)
				if ended {
					_, _ = w.Write([]byte(`{"error":"sandbox exec has ended"}`))
				} else {
					_, _ = w.Write([]byte(`{"error":"discobox primary terminal is not available; it may still be preparing; retry or attach to start it"}`))
				}
				return
			}
			_, _ = w.Write([]byte(`{"reason":"program","programStatus":{"state":"done","reportedAt":"2026-11-04T00:01:30Z"},"resumeAfter":"P"}`))
		})), waits
	}

	t.Run("running, with its terminal not up yet", func(t *testing.T) {
		server, waits := primaryNotUp(2, false)
		defer server.Close()
		out, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err != nil || out != "done P\n" || *waits != 3 {
			t.Fatalf("wait while the terminal comes up: out %q, err %v, %d calls; want it to wait the terminal out", out, err, *waits)
		}
	})

	t.Run("running, with its terminal never up", func(t *testing.T) {
		server, _ := primaryNotUp(-1, false)
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "2s")
		if err == nil || !strings.Contains(err.Error(), "primary terminal is not available") {
			t.Fatalf("wait on a terminal that never comes up: err = %v, want the refusal once --for passes", err)
		}
	})

	// A restarted box still lists its previous run's primary, ended, until it
	// launches the new one, and the agent answers that it has ended: the
	// refusal is waited out as for one not yet started.
	t.Run("restarted, with its previous terminal listed", func(t *testing.T) {
		server, waits := primaryNotUp(2, true)
		defer server.Close()
		out, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err != nil || out != "done P\n" || *waits != 3 {
			t.Fatalf("wait on a restarted box: out %q, err %v, %d calls; want it to wait for the new terminal", out, err, *waits)
		}
	})

	t.Run("running, with its terminal ended", func(t *testing.T) {
		server, waits := primaryNotUp(-1, true)
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "2s")
		if err == nil || !strings.Contains(err.Error(), "has ended") || *waits < 2 {
			t.Fatalf("wait on a terminal that ended: err = %v after %d calls, want the refusal once --for passes", err, *waits)
		}
	})

	t.Run("running leaves the refusal", func(t *testing.T) {
		var gets int
		server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				gets++
				_, _ = w.Write([]byte(sandboxJSON("ready", "running", "")))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"exec not found"}`))
		}))
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done")
		if err == nil || !strings.Contains(err.Error(), "exec not found") || gets != 1 {
			t.Fatalf("wait refused on a running discobox: err = %v after %d reads, want the refusal after one", err, gets)
		}
	})
}

func jsonString(value string) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// A hook named by a bare word is checked against the hooks the box's harness
// publishes, by its own name or its canonical one, before anything is waited
// on; hook:NAME and a harness that declares no list are not (ADR 26-12-01-879
// §3).
func TestWaitRefusesAHookTheHarnessDoesNotPublish(t *testing.T) {
	sandboxID := testSandboxID(t)
	sandboxOn := func(harness string) string {
		box := testSandboxJSON(sandboxID, "box", "2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z")
		return strings.TrimSuffix(box, "}") + `,"harnessConfig":` + harness + `}`
	}
	shell := sandboxOn(`{"id":"hc-1","projectId":"project-1","slug":"shell","name":"Shell","builtIn":true,"boundSecrets":0,"revision":1,"egress":{},"createdAt":"2026-12-01T00:00:00Z","updatedAt":"2026-12-01T00:00:00Z","hookEvents":[]}`)
	copilot := sandboxOn(`{"id":"hc-2","projectId":"project-1","slug":"copilot","name":"GitHub Copilot","builtIn":true,"boundSecrets":0,"revision":1,"egress":{},"createdAt":"2026-12-01T00:00:00Z","updatedAt":"2026-12-01T00:00:00Z","hookEvents":[{"name":"agentStop","canonicalName":"Stop"},{"name":"errorOccurred"}]}`)
	undeclared := sandboxOn(`{"id":"hc-3","projectId":"project-1","slug":"custom","name":"Custom","builtIn":false,"boundSecrets":0,"revision":1,"egress":{},"createdAt":"2026-12-01T00:00:00Z","updatedAt":"2026-12-01T00:00:00Z","hookEvents":null}`)
	const held = `{"reason":"hook","hook":{"id":"evt_1","terminalId":"exec_1","provider":"copilot","event":"agentStop","canonicalEvent":"Stop","payload":{},"createdAt":"2026-12-01T00:00:01Z"},"resumeAfter":"2026-12-01T00:00:01Z"}`
	sandboxPath := "/projects/project-1/sandboxes/" + sandboxID

	for _, tc := range []struct {
		name    string
		sandbox string
		until   string
		refused string
	}{
		{"shell publishes none", shell, "Stop", "publishes no hooks"},
		{"a word near nothing", copilot, "notarealstate", "it publishes agentStop, errorOccurred. Write hook:notarealstate"},
		{"by its own name", copilot, "agentStop", ""},
		{"by its canonical name", copilot, "Stop", ""},
		{"undeclared is not checked", undeclared, "notarealstate", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, _, _, err := runDriveCommand(t, []string{tc.sandbox, held}, "wait", sandboxID, "--until", tc.until)
			if len(calls) == 0 || calls[0].method != http.MethodGet || calls[0].path != sandboxPath {
				t.Fatalf("requests = %+v, want the discobox read first", calls)
			}
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("err = %v, want %q", err, tc.refused)
				}
				if len(calls) != 1 {
					t.Fatalf("requests = %+v, want no wait after the refusal", calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("wait: %v", err)
			}
			if len(calls) != 2 || !strings.HasSuffix(calls[1].path, "/execs/primary/wait") {
				t.Fatalf("requests = %+v, want the wait after the check", calls)
			}
		})
	}

	// hook:NAME is the way to wait on a hook something else publishes: no
	// check, so no read of the discobox.
	calls, _, _, err := runDriveCommand(t, []string{held}, "wait", sandboxID, "--until", "hook:my-script-done")
	if err != nil {
		t.Fatalf("wait hook:NAME: %v", err)
	}
	if len(calls) != 1 || !strings.HasSuffix(calls[0].path, "/execs/primary/wait") {
		t.Fatalf("requests = %+v, want the wait alone", calls)
	}
}

// wait rides out a pool that cannot be reached for a moment, as an attach does:
// while a pool's VM is replaced the discobox still reads running and the
// terminal's wait answers 502, and the wait is called again rather than
// exiting with the outage.
func TestWaitRidesOutAPoolThatCannotBeReachedForAMoment(t *testing.T) {
	sandboxID := testSandboxID(t)
	var mu sync.Mutex
	waits := 0
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID):
			_, _ = w.Write([]byte(`{"id":"` + sandboxID + `","displayName":"box","projectId":"project-1","createdByUserId":"user-1","config":{"name":"box","image":""},` +
				`"runtime":{"state":"ready","runtimeState":"running","displayState":"running","desiredState":"present","generation":1,"observedGeneration":1},` +
				`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
		case strings.HasSuffix(r.URL.Path, "/execs/primary/wait"):
			waits++
			if waits == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":"the discobox's pool could not be reached; try again once it is connected"}`))
				return
			}
			_, _ = w.Write([]byte(`{"reason":"program","programStatus":{"state":"done","reportedAt":"2026-11-04T00:01:30Z"},"resumeAfter":"P"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unexpected ` + r.Method + ` ` + r.URL.Path + `"}`))
		}
	}))
	defer server.Close()
	out := new(strings.Builder)
	cmd := NewRootCommand()
	cmd.SetOut(out)
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "wait", sandboxID, "--until", "done", "--for", "30s"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("wait through a pool outage: %v, want it to call the terminal again", err)
	}
	if out.String() != "done P\n" {
		t.Fatalf("wait printed %q, want the agent's state once the pool answers", out.String())
	}
}

// A pool outage that outlasts --for ends the wait as any wait that ran out
// does, exit 124; one during which the box comes to read stopped, because a
// restart of its pool's VM stopped it, ends the wait saying so; and a 502 or
// 503 the terminal's agent answers itself is no outage, and is answered at
// once (ADR 26-12-02-200 §§5–6).
func TestWaitOnAPoolOutage(t *testing.T) {
	sandboxID := testSandboxID(t)
	sandboxJSON := func(display, extra string) string {
		return `{"id":"` + sandboxID + `","displayName":"box","projectId":"project-1","createdByUserId":"user-1","config":{"name":"box","image":""},` +
			`"runtime":{"state":"ready","runtimeState":"` + display + `","displayState":"` + display + `","desiredState":"present","generation":1,"observedGeneration":1` + extra + `},` +
			`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
	}
	// serve answers the box's read with box(gets) and every terminal wait with
	// the refusal.
	serve := func(box func(gets int) string, status int, contentType, refusal string) (*httptest.Server, *atomic.Int32) {
		var mu sync.Mutex
		gets, waits := 0, new(atomic.Int32)
		return httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID) {
				gets++
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(box(gets)))
				return
			}
			waits.Add(1)
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(refusal))
		})), waits
	}
	run := func(serverURL string, args ...string) (string, string, error) {
		out, errOut := new(strings.Builder), new(strings.Builder)
		cmd := NewRootCommand()
		cmd.SetOut(out)
		cmd.SetErr(errOut)
		cmd.SetArgs(append([]string{"--server", serverURL, "--project", "project-1"}, args...))
		err := cmd.Execute()
		return out.String(), errOut.String(), err
	}
	const unreached = `{"error":"the discobox's pool could not be reached; try again once it is connected"}`

	t.Run("outlasts --for", func(t *testing.T) {
		server, waits := serve(func(int) string { return sandboxJSON("running", "") }, http.StatusBadGateway, "application/json", unreached)
		defer server.Close()
		out, errOut, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "2s")
		var exit client.ExitError
		if !errors.As(err, &exit) || exit.Code != 124 {
			t.Fatalf("wait --for 2s through an outage: err = %v, want exit 124", err)
		}
		if out != "" || strings.Count(errOut, "could not be reached; waiting") != 1 || !strings.Contains(errOut, "still could not be reached") {
			t.Fatalf("wait printed %q and %q, want the outage said once, then that it lasted", out, errOut)
		}
		if waits.Load() < 2 {
			t.Fatalf("wait called the terminal %d times, want it called again", waits.Load())
		}
	})

	t.Run("a hop's plain 503", func(t *testing.T) {
		server, waits := serve(func(int) string { return sandboxJSON("running", "") }, http.StatusServiceUnavailable, "text/plain; charset=utf-8", "the pool agent is starting\n")
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "2s")
		var exit client.ExitError
		if !errors.As(err, &exit) || exit.Code != 124 || waits.Load() < 2 {
			t.Fatalf("wait through a hop's 503: err = %v after %d calls, want it called again until --for", err, waits.Load())
		}
	})

	t.Run("the box is stopped by its pool's restart", func(t *testing.T) {
		restarted := `,"poolRestart":{"at":"2026-12-02T05:00:00Z","reason":"pool agent has not reported since 2026-12-02T04:55:00Z; the pool's VM did not answer: its Docker daemon did not answer within 15s"}`
		server, _ := serve(func(gets int) string {
			if gets < 3 {
				return sandboxJSON("running", "")
			}
			return sandboxJSON("stopped", restarted)
		}, http.StatusBadGateway, "application/json", unreached)
		defer server.Close()
		_, _, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err == nil || !strings.Contains(err.Error(), "is stopped; wait does not start it (its pool's VM was restarted at ") ||
			!strings.Contains(err.Error(), "its Docker daemon did not answer within 15s)") {
			t.Fatalf("wait on a box its pool's restart stopped: err = %v, want the restart said", err)
		}
	})

	// A box that reads stopped is refused at once, even while its pool reads
	// registering: that is every agent replacement, and a restart that
	// stopped the box is recorded before its new agent can report it.
	t.Run("a stopped box on a registering pool", func(t *testing.T) {
		box := sandboxJSON("stopped", "")
		box = box[:len(box)-1] + `,"pool":{"id":"pool-1","projectId":"project-1","name":"local","providerInstanceId":"provider-1","cpuVcpus":0,"memoryBytes":0,"storageBytes":0,` +
			`"ready":false,"schedulable":false,"degraded":false,"availableCpuVcpus":0,"availableMemoryBytes":0,"availableStorageBytes":0,` +
			`"desiredState":"present","state":"registering","generation":1,"observedGeneration":1,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}}`
		server, waits := serve(func(int) string { return box }, http.StatusConflict, "application/json", `{"error":"cannot wait sandbox: it is not running"}`)
		defer server.Close()
		_, errOut, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s")
		if err == nil || !strings.Contains(err.Error(), "is stopped; wait does not start it") || waits.Load() != 1 || strings.Contains(errOut, "waiting") {
			t.Fatalf("wait on a stopped box: err %v, %d calls, stderr %q; want it refused at once", err, waits.Load(), errOut)
		}
	})

	// Once the pool's agent has been silent a while, or its repair has begun,
	// the server refuses a call into the box with a 409 of its own, and the
	// box's pool reads not ready: that is ridden out too, until the pool is
	// back.
	t.Run("the server's 409 while its pool is not ready", func(t *testing.T) {
		var mu sync.Mutex
		waits := 0
		poolJSON := func(ready bool) string {
			r := "false"
			if ready {
				r = "true"
			}
			return `,"pool":{"id":"pool-1","projectId":"project-1","name":"local","providerInstanceId":"provider-1","cpuVcpus":0,"memoryBytes":0,"storageBytes":0,` +
				`"ready":` + r + `,"schedulable":` + r + `,"degraded":false,"availableCpuVcpus":0,"availableMemoryBytes":0,"availableStorageBytes":0,` +
				`"desiredState":"present","state":"registering","generation":1,"observedGeneration":1,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
		}
		server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID) {
				box := sandboxJSON("running", "")
				_, _ = w.Write([]byte(box[:len(box)-1] + poolJSON(waits >= 3) + "}"))
				return
			}
			waits++
			if waits < 3 {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"sandbox pool is not reachable: pool=pool-1 state=registering ready=false"}`))
				return
			}
			_, _ = w.Write([]byte(`{"reason":"program","programStatus":{"state":"done","reportedAt":"2026-11-04T00:01:30Z"},"resumeAfter":"P"}`))
		}))
		defer server.Close()
		out, errOut, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s", "--terminal", "t-2")
		if err != nil || out != "done P\n" || !strings.Contains(errOut, "could not be reached; waiting") {
			t.Fatalf("wait through the server's 409: out %q, stderr %q, err %v; want it waited out", out, errOut, err)
		}
	})

	// The pool's host is being replaced while its last heartbeat is still
	// fresh: the pool reads ready, and the server's driver refuses with the
	// same words as the gate.
	t.Run("the server's 409 while its pool still reads ready", func(t *testing.T) {
		calls := 0
		var mu sync.Mutex
		server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes/"+sandboxID) {
				_, _ = w.Write([]byte(sandboxJSON("running", "")))
				return
			}
			if calls++; calls < 3 {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"sandbox pool is not reachable: pool \"pool-1\": pool agent is not reachable: pool pool-1 has no host running"}`))
				return
			}
			_, _ = w.Write([]byte(`{"reason":"program","programStatus":{"state":"done","reportedAt":"2026-11-04T00:01:30Z"},"resumeAfter":"P"}`))
		}))
		defer server.Close()
		out, errOut, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s", "--terminal", "t-2")
		if err != nil || out != "done P\n" || strings.Count(errOut, "could not be reached; waiting") != 1 {
			t.Fatalf("wait through the driver's 409: out %q, stderr %q, err %v; want it waited out", out, errOut, err)
		}
	})

	t.Run("another 409 on a pool that reads ready", func(t *testing.T) {
		server, waits := serve(func(int) string { return sandboxJSON("running", "") }, http.StatusConflict, "application/json", `{"error":"terminal t-2 not found"}`)
		defer server.Close()
		_, errOut, err := run(server.URL, "wait", sandboxID, "--until", "done", "--for", "30s", "--terminal", "t-2")
		if err == nil || waits.Load() != 1 || strings.Contains(errOut, "waiting") {
			t.Fatalf("wait on a 409 that is an answer: err %v, %d calls, stderr %q; want it refused at once", err, waits.Load(), errOut)
		}
	})

	t.Run("the agent's own 503", func(t *testing.T) {
		server, waits := serve(func(int) string { return sandboxJSON("running", "") }, http.StatusServiceUnavailable, "application/json", `{"error":"this sandbox agent keeps no harness hook record"}`)
		defer server.Close()
		_, errOut, err := run(server.URL, "wait", sandboxID, "--until", "hook:Stop", "--for", "30s")
		if err == nil || !strings.Contains(err.Error(), "keeps no harness hook record") || waits.Load() != 1 || strings.Contains(errOut, "waiting") {
			t.Fatalf("wait refused by the agent: err = %v after %d calls (%q), want the refusal at once", err, waits.Load(), errOut)
		}
	})
}
