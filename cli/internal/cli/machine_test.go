package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// lockedBuffer is stdout written by the session's goroutines and read by the
// test while they run.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// machineEvents decodes every line of out, failing on one that is not an
// object: stdout carries events and nothing else.
func machineEvents(t *testing.T, out string) []map[string]any {
	t.Helper()
	var events []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		var event map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("stdout line %q is not a JSON object: %v", scanner.Text(), err)
		}
		events = append(events, event)
	}
	return events
}

var machineTestItems = []pickerItem{
	{id: "lend", title: "Lend", explanation: "why"},
	{id: "push", title: "Push", detail: "here"},
}

func TestMachineQuestionIsAnsweredByItsID(t *testing.T) {
	var out lockedBuffer
	session := newMachineSession(&out, strings.NewReader(`{"answer":"1","choice":"push"}`))
	got, err := session.ask(context.Background(), "Which?", machineTestItems, pickerOptions{kind: "git-credentials"})
	if err != nil || got != "push" {
		t.Fatalf("ask = %q, %v; want push", got, err)
	}
	events := machineEvents(t, out.String())
	if len(events) != 1 {
		t.Fatalf("events = %v, want one question", events)
	}
	want := `{"type":"question","id":"1","kind":"git-credentials","prompt":"Which?","choices":[{"id":"lend","label":"Lend","explanation":"why"},{"id":"push","label":"Push","detail":"here"}]}`
	if line := strings.TrimSpace(out.String()); line != want {
		t.Fatalf("question = %s\nwant       %s", line, want)
	}
}

func TestMachineQuestionNobodyAnswers(t *testing.T) {
	t.Run("takes its unanswered choice", func(t *testing.T) {
		var out lockedBuffer
		session := newMachineSession(&out, strings.NewReader(""))
		got, err := session.ask(context.Background(), "Copy?", machineTestItems, pickerOptions{kind: "copy-directory", unanswered: "lend"})
		if err != nil || got != "lend" {
			t.Fatalf("ask = %q, %v; want the unanswered choice", got, err)
		}
		if events := machineEvents(t, out.String()); events[0]["default"] != "lend" {
			t.Fatalf("question %v does not name its default", events[0])
		}
	})
	t.Run("fails naming the flag", func(t *testing.T) {
		session := newMachineSession(io.Discard, strings.NewReader(""))
		_, err := session.ask(context.Background(), "Which?", machineTestItems, pickerOptions{kind: "git-credentials", ambiguous: "choose --git-credentials"})
		var unanswered *noAnswerError
		if !errors.As(err, &unanswered) || err.Error() != "choose --git-credentials" {
			t.Fatalf("err = %v, want the ambiguous text as a noAnswerError", err)
		}
		// Every later question is unanswered too: stdin has ended.
		if _, err := session.ask(context.Background(), "Again?", machineTestItems, pickerOptions{kind: "harness", ambiguous: "pass -H"}); !errors.As(err, &unanswered) {
			t.Fatalf("second question err = %v, want unanswered", err)
		}
	})
	t.Run("a question without a kind is never sent", func(t *testing.T) {
		var out lockedBuffer
		session := newMachineSession(&out, strings.NewReader(`{"answer":"1","choice":"lend"}`))
		_, err := session.ask(context.Background(), "Which?", machineTestItems, pickerOptions{ambiguous: "pass it"})
		var unanswered *noAnswerError
		if !errors.As(err, &unanswered) || out.String() != "" {
			t.Fatalf("err = %v, stdout %q; want unanswered and nothing sent", err, out.String())
		}
	})
}

func TestMachineAnswerThatIsNotOneFailsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name, stdin, want string
	}{
		{"another question", `{"answer":"2","choice":"lend"}`, `question 1 is the one open`},
		{"a choice not offered", `{"answer":"1","choice":"maybe"}`, `"maybe" is not one of its choices`},
		{"not an answer", `{"choice":"lend"}`, `is not {"answer"`},
		{"an unknown field", `{"answer":"1","choice":"lend","why":"x"}`, `is not {"answer"`},
		{"not JSON", `lend`, `read an answer from stdin`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := newMachineSession(io.Discard, strings.NewReader(tc.stdin))
			_, err := session.ask(context.Background(), "Which?", machineTestItems, pickerOptions{kind: "git-credentials"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to say %q", err, tc.want)
			}
		})
	}
	t.Run("cancel", func(t *testing.T) {
		session := newMachineSession(io.Discard, strings.NewReader(`{"answer":"1","cancel":true}`))
		if _, err := session.ask(context.Background(), "Which?", machineTestItems, pickerOptions{kind: "git-credentials"}); !errors.Is(err, errPickCanceled) {
			t.Fatalf("err = %v, want canceled", err)
		}
	})
}

func TestMachineQuestionWaitsForItsAnswer(t *testing.T) {
	answers, write := io.Pipe()
	defer write.Close()
	session := newMachineSession(io.Discard, answers)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := session.ask(ctx, "Which?", machineTestItems, pickerOptions{kind: "git-credentials", unanswered: "lend"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("ask returned %v before any answer: there is no timeout", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the command's cancellation", err)
	}
}

func TestMachineQuestionSendsItsPromptAgainAsItChanges(t *testing.T) {
	answers, write := io.Pipe()
	var out lockedBuffer
	session := newMachineSession(&out, answers)
	var mu sync.Mutex
	prompt, final := "calculating…", false
	live := func() (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		return prompt, final
	}
	done := make(chan string, 1)
	go func() {
		got, _ := session.ask(context.Background(), "unused", machineTestItems, pickerOptions{kind: "copy-directory", live: live})
		done <- got
	}()
	waitForLines := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for strings.Count(out.String(), "\n") < n {
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %d events: %q", n, out.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitForLines(1)
	mu.Lock()
	prompt, final = "12 files", true
	mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(out.String(), "\n") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the final prompt was never sent: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Fprintln(write, `{"answer":"1","choice":"lend"}`)
	if got := <-done; got != "lend" {
		t.Fatalf("answer = %q", got)
	}
	events := machineEvents(t, out.String())
	if len(events) != 2 || events[0]["prompt"] != "calculating…" || events[1]["prompt"] != "12 files" || events[0]["id"] != events[1]["id"] {
		t.Fatalf("events = %v, want the question and then the same id with its final prompt", events)
	}
}

func TestMachineProgressIsSentOncePerStep(t *testing.T) {
	var out lockedBuffer
	session := newMachineSession(&out, strings.NewReader(""))
	for _, step := range []string{"creating", "creating", "waiting", "creating"} {
		session.progress(step)
	}
	var got []string
	for _, event := range machineEvents(t, out.String()) {
		got = append(got, event["message"].(string))
	}
	if strings.Join(got, ",") != "creating,waiting,creating" {
		t.Fatalf("progress = %v", got)
	}
}

func TestMachineErrorIsAProblem(t *testing.T) {
	server := &sandboxcreate.ProblemError{Status: 409, Type: "https://example.com/conflict", Title: "Conflict", Detail: "the pool is draining"}
	for _, tc := range []struct {
		name string
		err  error
		want machineProblem
	}{
		{"the server's", fmt.Errorf("create: %w", server), machineProblem{Type: "https://example.com/conflict", Title: "Conflict", Status: 409, Detail: "create: request failed: 409 Conflict: the pool is draining"}},
		{"the CLI's", errors.New("SOURCE \"x\": no such file"), machineProblem{Title: "Run failed", Detail: "SOURCE \"x\": no such file"}},
		{"unanswered", &noAnswerError{"pass SOURCE"}, machineProblem{Title: "Question not answered", Detail: "pass SOURCE"}},
		{"canceled", errPickCanceled, machineProblem{Title: "Canceled", Detail: "canceled"}},
		{"source not delivered", &createdSandboxError{sandboxID: "sbx_1", undelivered: true, message: "discobox sbx_1 is awaiting source", err: errors.New("push failed")}, machineProblem{Title: "Source not delivered", Detail: "discobox sbx_1 is awaiting source", Sandbox: "sbx_1"}},
		{"after the box was made", &createdSandboxError{sandboxID: "sbx_1", message: "sync SSH config: refused", err: errors.New("refused")}, machineProblem{Title: "Run failed", Detail: "sync SSH config: refused", Sandbox: "sbx_1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out lockedBuffer
			session := newMachineSession(&out, strings.NewReader(""))
			session.fail(tc.err)
			// Nothing follows the error.
			session.progress("late")
			var event struct {
				Type    string         `json:"type"`
				Problem machineProblem `json:"problem"`
			}
			if err := json.Unmarshal([]byte(out.String()), &event); err != nil {
				t.Fatalf("stdout %q: %v", out.String(), err)
			}
			if event.Type != "error" || event.Problem != tc.want {
				t.Fatalf("event = %+v\nwant problem %+v", event, tc.want)
			}
		})
	}
}

// TestRunMachineAsksTheHarness is a program driving `run --machine
// --from-json` through a project with no default harness: the request and the
// answer to the question it knows comes first are both on stdin, and stdout is
// the question, the create's progress and the box.
func TestRunMachineAsksTheHarness(t *testing.T) {
	for _, answered := range []bool{true, false} {
		name := "answered"
		if !answered {
			name = "stdin ends"
		}
		t.Run(name, func(t *testing.T) {
			serveSSH := preparePromptCreateSSHSync(t)
			const projectPath = "/projects/project-1"
			const project = `{"id":"project-1","name":"P","ownerUserId":"user-1","default":true,"defaultPoolId":"pool_default","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
			var setDefault, created bool
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == projectPath:
					_, _ = w.Write([]byte(project))
				case r.Method == http.MethodGet && r.URL.Path == projectPath+"/harness-configs":
					_, _ = w.Write([]byte(`{"harnessConfigs":[{"id":"hc_codex","projectId":"project-1","name":"Codex","slug":"codex","builtIn":true,"runCommand":[],"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}]}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api"+projectPath+"/harness-sign-in-states":
					_, _ = w.Write([]byte(`{"states":[{"harnessConfigId":"hc_codex","state":"signedOut","unmet":[{"variables":["OPENAI_API_KEY"]}],"clientSignIn":true,"maySignIn":true}]}`))
				case r.Method == http.MethodPut && r.URL.Path == projectPath+"/harness-configs/hc_codex/default":
					setDefault = true
					_, _ = w.Write([]byte(project))
				case r.Method == http.MethodPost && r.URL.Path == projectPath+"/sandboxes":
					created = true
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"id":"` + runJSONSandboxID + `","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`))
				default:
					if !serveSSH(w, r) {
						t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusBadRequest)
					}
				}
			}))
			defer server.Close()

			stdin := `{"noSource": true, "prompt": "fix it"}` + "\n"
			if answered {
				stdin += `{"answer": "1", "choice": "hc_codex"}` + "\n"
			}
			cmd := NewRootCommand()
			var out lockedBuffer
			var errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetIn(strings.NewReader(stdin))
			cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "--machine", "--from-json"})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := cmd.ExecuteContext(ctx)

			events := machineEvents(t, out.String())
			if len(events) < 2 || events[0]["type"] != "question" || events[0]["kind"] != "harness" || events[0]["id"] != "1" {
				t.Fatalf("events = %v, want the harness question first", events)
			}
			last := events[len(events)-1]
			if !answered {
				problem, _ := last["problem"].(map[string]any)
				if err == nil || last["type"] != "error" || problem["title"] != "Question not answered" || !strings.Contains(fmt.Sprint(problem["detail"]), "-H <harness>") {
					t.Fatalf("err = %v, last event %v; want the unanswered harness question as a problem", err, last)
				}
				if created {
					t.Fatal("created a box with its question unanswered")
				}
				return
			}
			if err != nil {
				t.Fatalf("run: %v\nstderr: %s", err, errOut.String())
			}
			if !setDefault || !created {
				t.Fatalf("setDefault=%v created=%v; the answer was not acted on", setDefault, created)
			}
			sandbox, _ := last["sandbox"].(map[string]any)
			if last["type"] != "result" || sandbox["id"] != runJSONSandboxID {
				t.Fatalf("last event = %v, want the box", last)
			}
			var steps []string
			for _, event := range events {
				if event["type"] == "progress" {
					steps = append(steps, fmt.Sprint(event["message"]))
				}
			}
			if !strings.Contains(strings.Join(steps, "|"), "creating the discobox") {
				t.Fatalf("progress = %v, want the create's steps", steps)
			}
		})
	}
}

func TestRunMachineRefusesWhatCannotTalkToAProgram(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--machine", "--raw", "--no-source", "x"},
		{"run", "--machine", "--no-source", "-"},
	} {
		cmd := NewRootCommand()
		var out lockedBuffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetArgs(append([]string{"--server", "http://127.0.0.1:1", "--project", "project-1"}, args...))
		err := cmd.Execute()
		events := machineEvents(t, out.String())
		if err == nil || len(events) != 1 || events[0]["type"] != "error" {
			t.Fatalf("%v: err = %v, events %v; want one error event", args, err, events)
		}
	}
}

// TestMachineEventsAreTerminalSafe holds the stream to what --from-json
// prints: a C1 control or a bidirectional override a repository wrote arrives
// as a \u escape, never raw, and decodes to the same text.
func TestMachineEventsAreTerminalSafe(t *testing.T) {
	var out lockedBuffer
	session := newMachineSession(&out, strings.NewReader(""))
	const hostile = "source x: \u009b31m\u202egnp.exe"
	session.note("warning", hostile)
	if err := session.result("sandbox", map[string]string{"name": hostile}); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(out.String(), "\u009b\u202e") {
		t.Fatalf("stdout carries raw controls: %q", out.String())
	}
	events := machineEvents(t, out.String())
	if events[0]["message"] != hostile || events[1]["sandbox"].(map[string]any)["name"] != hostile {
		t.Fatalf("events = %v, want the text back unchanged once decoded", events)
	}
}

// TestRunMachineFailingBeforeTheRunStillEndsInAnError is a --server that names
// nothing, refused by the root before run has a session.
func TestRunMachineFailingBeforeTheRunStillEndsInAnError(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, app := newRootCommand(true)
	var out lockedBuffer
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetIn(strings.NewReader(""))
	root.SetArgs([]string{"--server", "no-such-server", "run", "--machine", "--no-source", "x"})
	cmd, err := root.ExecuteC()
	if err == nil {
		t.Fatal("run with an unknown --server succeeded")
	}
	failMachineRun(app, cmd, err)
	events := machineEvents(t, out.String())
	if len(events) != 1 || events[0]["type"] != "error" {
		t.Fatalf("events = %v, want one error event", events)
	}
}

// TestRunMachineCarriesTheServersProblem is a create the server refuses: the
// error event carries the server's own status and type, not only its words.
func TestRunMachineCarriesTheServersProblem(t *testing.T) {
	serveSSH := preparePromptCreateSSHSync(t)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/sandboxes" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"type":"https://example.com/problems/draining","title":"Conflict","status":409,"detail":"the pool is draining"}`))
			return
		}
		if !serveSSH(w, r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cmd := NewRootCommand()
	var out lockedBuffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetIn(strings.NewReader(`{"noSource": true, "prompt": "fix it"}`))
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "--machine", "--from-json"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cmd.ExecuteContext(ctx); err == nil {
		t.Fatal("a refused create succeeded")
	}
	events := machineEvents(t, out.String())
	last := events[len(events)-1]
	problem, _ := last["problem"].(map[string]any)
	if last["type"] != "error" || problem["status"] != float64(409) || problem["type"] != "https://example.com/problems/draining" || problem["title"] != "Conflict" {
		t.Fatalf("last event = %v, want the server's problem", last)
	}
}
