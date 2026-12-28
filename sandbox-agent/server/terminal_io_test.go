package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/discobox/sandbox-agent/meta"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
	"github.com/discobox-ai/x/shorttmp"
)

// A wait on hook events answers with the first hook the caller named, recorded
// after the wait began or after the resume point it was given, and every
// answer carries a resume point from which nothing is missed (ADR 0137 §3).
func TestWaitAnswersWithTheNamedHook(t *testing.T) {
	st, term, wait := newTerminalWaitFixture(t, true)
	record := func(event string) agentstore.HarnessHookRecord {
		t.Helper()
		hook, err := st.RecordHarnessHook(context.Background(), agentstore.HarnessHookRecord{TerminalID: term.ID, Provider: "claude", Event: event})
		if err != nil {
			t.Fatalf("record hook: %v", err)
		}
		return hook
	}

	// Recorded while the wait is under way: a hook not named is passed over.
	go func() {
		time.Sleep(50 * time.Millisecond)
		record("Notification")
		record("Stop")
	}()
	code, got := wait(`{"until":{"hookEvents":["Stop"]},"timeoutSeconds":5}`)
	if code != http.StatusOK || got.Reason != "hook" || got.Hook.Event != "Stop" {
		t.Fatalf("wait = %d %+v, want the Stop hook", code, got)
	}
	stop := got.Hook.ID

	// A hook recorded between two waits is not missed by a caller who resumes
	// where the last one said to, and the hook it resumes after is not found
	// again.
	record("Stop")
	code, got = wait(`{"until":{"hookEvents":["Stop"],"after":"` + got.ResumeAfter + `"},"timeoutSeconds":5}`)
	if code != http.StatusOK || got.Reason != "hook" || got.Hook.ID == stop {
		t.Fatalf("wait after %s = %d %+v, want the later Stop hook", stop, code, got)
	}

	// A wait that times out resumes from where it began, so a hook recorded as
	// it returned is found by the next.
	code, timedOut := wait(`{"until":{"hookEvents":["Stop"],"after":"` + got.ResumeAfter + `"},"timeoutSeconds":1}`)
	if code != http.StatusOK || timedOut.Reason != "timeout" || timedOut.ResumeAfter != got.ResumeAfter {
		t.Fatalf("wait with nothing recorded = %d %+v, want timeout resuming from %s", code, timedOut, got.ResumeAfter)
	}
	late := record("Stop")
	code, got = wait(`{"until":{"hookEvents":["Stop"],"after":"` + timedOut.ResumeAfter + `"},"timeoutSeconds":5}`)
	if code != http.StatusOK || got.Hook.ID != late.ID {
		t.Fatalf("wait after a timeout = %d %+v, want the Stop recorded between the calls", code, got)
	}

	if code, _ := wait(`{"until":{"hookEvents":["Stop"],"after":"evt_1"},"timeoutSeconds":1}`); code != http.StatusBadRequest {
		t.Fatalf("wait after a hook ID = %d, want 400: after takes a resume point", code)
	}
	if code, _ := wait(`{"until":{},"timeoutSeconds":1}`); code != http.StatusBadRequest {
		t.Fatalf("wait for nothing = %d, want 400", code)
	}
	// A wait counts from one point: a resume point or the last input, never
	// both (ADR 26-11-04-204 §4).
	if code, _ := wait(`{"until":{"hookEvents":["Stop"],"after":"` + got.ResumeAfter + `","fromLastInput":true},"timeoutSeconds":1}`); code != http.StatusBadRequest {
		t.Fatalf("wait after a point and from the last input = %d, want 400", code)
	}
}

// A wait on a terminal whose program has exited answers exit, whatever it
// waited for and wherever it counts from: it will never go quiet, report or
// run a hook again. Here its shim is gone, as after the post-exit linger;
// during the linger the shim answers the same.
func TestWaitOnAnEndedTerminalAnswersExit(t *testing.T) {
	_, _, wait := newTerminalWaitFixture(t, false)
	for _, until := range []string{
		`{"exit":true}`,
		`{"quietSeconds":1}`,
		`{"programStates":[{"state":"idle"}]}`,
		`{"hookEvents":["Stop"]}`,
		`{"quietSeconds":1,"fromLastInput":true}`,
		`{"hookEvents":["Stop"],"fromLastInput":true}`,
	} {
		code, got := wait(`{"until":` + until + `,"timeoutSeconds":5}`)
		if code != http.StatusOK || got.Reason != "exit" {
			t.Errorf("wait until %s = %d %+v, want exit", until, code, got)
		}
	}
}

// terminalWaitResult is the part of a terminal wait's answer these tests read.
type terminalWaitResult struct {
	Reason      string `json:"reason"`
	ResumeAfter string `json:"resumeAfter"`
	Hook        struct {
		ID    string `json:"id"`
		Event string `json:"event"`
	} `json:"hook"`
}

// newTerminalWaitFixture is an agent router with one terminal made through it,
// and a call of that terminal's wait. Its shim is execstest's stand-in.
// Running, the shim holds every wait until it runs out: a program that runs on
// and has not gone quiet. Otherwise its program exited at once and its unit
// was stopped, so the shim is gone too, as after the post-exit linger.
func newTerminalWaitFixture(t *testing.T, running bool) (*agentstore.Store, execs.Exec, func(body string) (int, terminalWaitResult)) {
	t.Helper()
	publicKey, signToken := sandboxAgentTestSigner(t)
	st := openAgentStore(t)
	runner := execstest.NewUnits(t)
	if !running {
		exitCode := int64(0)
		runner.Exit = &exitCode
	}
	cfg := testConfigWithRunner(t, publicKey, runner)
	// The stand-in shim binds a Unix socket under the runtime directory, and a
	// test-named temp path outruns the socket path limit on some hosts.
	cfg.RuntimeDir = filepath.Join(shorttmp.Dir(t), "rt")
	cfg.Store = st
	cfg.ExecAuditRecorder = nil
	cfg.Resources.SampleInterval = time.Hour
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: cfg.WorkingRoot,
		RuntimeDir:  cfg.RuntimeDir,
		Units:       runner,
		Audit:       st,
		Env:         map[string]string{"PATH": "/usr/bin"},
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	service, err := terminal.NewService(terminal.ServiceConfig{
		Execs:       execManager,
		Harness:     cfg.Harness,
		WorkingRoot: cfg.WorkingRoot,
		RuntimeDir:  cfg.RuntimeDir,
		Units:       runner,
		Installer:   cfg.Installer,
	})
	if err != nil {
		t.Fatalf("new terminal service: %v", err)
	}
	term, err := service.Create(context.Background(), testCaller, terminal.CreateRequest{})
	if err != nil {
		t.Fatalf("create terminal: %v", err)
	}
	if term, err = execManager.Start(context.Background(), testCaller, term.ID); err != nil {
		t.Fatalf("start terminal: %v", err)
	}
	if !running {
		if err := runner.Stop(context.Background(), term.Unit); err != nil {
			t.Fatalf("stop terminal unit: %v", err)
		}
	}
	wait := func(body string) (int, terminalWaitResult) {
		t.Helper()
		resp := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/execs/"+term.ID+"/wait", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
		router.ServeHTTP(resp, req)
		var out terminalWaitResult
		_ = json.Unmarshal(resp.Body.Bytes(), &out)
		return resp.Code, out
	}
	return st, term, wait
}

// A wait on the primary terminal of a box tagged as waiting ends on blocked
// once the program has ended its turn, counted from the later of its report
// and the tag; a working program, an untagged box, or a status that began
// before the wait counts from, does not end it, and nor does a request the
// derived status does not match. The tag's kind is answered only to a wait
// that named it (ADR 26-12-04-064 §3).
func TestWaitingMatch(t *testing.T) {
	reported := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	before, after := reported.Add(-time.Minute), reported.Add(time.Minute)
	blocked := []shimruntime.ProgramMatch{{State: programstatus.Blocked}}
	needsInput := []shimruntime.ProgramMatch{{State: programstatus.Blocked, Kind: programstatus.NeedsInput}}
	question := []shimruntime.ProgramMatch{{State: programstatus.Blocked, Kind: programstatus.Question}}
	tagged := map[string]string{"needs-input": ""}
	for name, tc := range map[string]struct {
		program  []shimruntime.ProgramMatch
		state    programstatus.State
		tags     map[string]string
		taggedAt time.Time
		since    time.Time
		ends     bool
		kind     programstatus.Kind
	}{
		"blocked, idle and tagged":            {blocked, programstatus.Idle, tagged, before, before, true, ""},
		"blocked:needs-input, done":           {needsInput, programstatus.Done, tagged, before, before, true, programstatus.NeedsInput},
		"blocked and blocked:needs-input":     {append(blocked, needsInput...), programstatus.Idle, tagged, before, before, true, programstatus.NeedsInput},
		"blocked:blocked tag":                 {[]shimruntime.ProgramMatch{{State: programstatus.Blocked, Kind: programstatus.TaggedBlocked}}, programstatus.Idle, map[string]string{"blocked": ""}, before, before, true, programstatus.TaggedBlocked},
		"tagged after the wait began":         {blocked, programstatus.Idle, tagged, after, reported, true, ""},
		"reported and tagged before since":    {blocked, programstatus.Idle, tagged, before, reported, false, ""},
		"working":                             {blocked, programstatus.Working, tagged, after, before, false, ""},
		"untagged":                            {blocked, programstatus.Idle, nil, after, before, false, ""},
		"another kind asked for":              {question, programstatus.Idle, tagged, after, before, false, ""},
		"the program's own blocked is shim's": {blocked, programstatus.Blocked, tagged, after, before, false, ""},
	} {
		got := waitingMatch(tc.program, programstatus.Status{State: tc.state, ReportedAt: reported}, tc.tags, tc.taggedAt, tc.since)
		switch {
		case !tc.ends && got != nil:
			t.Errorf("%s: waitingMatch = %+v, want none", name, got)
		case tc.ends && (got == nil || got.State != programstatus.Blocked || got.Kind != tc.kind):
			t.Errorf("%s: waitingMatch = %+v, want blocked with kind %q", name, got, tc.kind)
		}
	}
}

// The shim answers a waiting box's idle report the moment its program ends
// its turn, which is the moment the box becomes blocked: a wait naming both
// finished and blocked is answered blocked for it, and one naming only
// finished keeps the program's idle (ADR 26-12-04-064 §3).
func TestWaitingStatusJudgesTheShimsAnswer(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, sandboxmeta.RelativePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"tags": {"needs-input": ""}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &handler{meta: meta.New(home, meta.Owner{})}
	since := time.Now().UTC().Add(-time.Hour)
	idle := &programstatus.Status{State: programstatus.Idle, ReportedAt: time.Now().UTC()}
	finishedOrBlocked := []shimruntime.ProgramMatch{{State: programstatus.Idle}, {State: programstatus.Done}, {State: programstatus.Blocked, Kind: programstatus.NeedsInput}}
	got := h.waitingStatus(context.Background(), "exec-1", finishedOrBlocked, since, idle)
	if got == nil || got.State != programstatus.Blocked || got.Kind != programstatus.NeedsInput {
		t.Fatalf("waitingStatus = %+v, want blocked:needs-input in place of the shim's idle", got)
	}
	if got := h.waitingStatus(context.Background(), "exec-1", []shimruntime.ProgramMatch{{State: programstatus.Idle}}, since, idle); got != nil {
		t.Fatalf("waitingStatus = %+v for a wait naming only idle, want none", got)
	}
}

// runTestShim is the agent's exec-shim entry point without the transcript
// store, as execs' own tests run it.
func runTestShim(args []string) int {
	parsed, err := execs.ParseShimArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if parsed.Lifetime != nil {
		if err := execs.HoldLifetime(*parsed.Lifetime); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execs.RunShim(ctx, parsed.Config); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// A harness that ends at start, before anyone waits on it, is what the
// default wait finds: a terminal never sent input counts from the start of
// its run, so the runner's report of the exit, made before the wait, ends it
// (#1889). Counting from the call instead, the wait would hold until its
// timeout on a harness that will never report again.
func TestWaitFromLastInputFindsAHarnessThatEndedBeforeIt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the primary runner is Linux's")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	runner, err := filepath.Abs("../features/core/discobox-primary-run")
	if err != nil {
		t.Fatal(err)
	}
	// The agent the runner calls, reporting as its `runner report 1` does,
	// which primaryrun's own tests hold to.
	bin := t.TempDir()
	report := programstatus.Record{State: programstatus.Error, Progress: -1, App: "discobox", Msg: "the harness exited with status 1"}.Sequence()
	reportPath := filepath.Join(bin, "report")
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := "#!/bin/sh\n[ \"$2 $3\" != \"report 1\" ] || cat " + execs.QuoteShellArg(reportPath) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "discobox-sandbox-agent"), []byte(agent), 0o755); err != nil {
		t.Fatal(err)
	}
	publicKey, signToken := sandboxAgentTestSigner(t)
	// Short: a shim's socket lives here, and a test machine's temp directory
	// can be past a socket path's limit.
	runtimeDir := shorttmp.Dir(t)
	units := execs.NewSupervisor(filepath.Join(runtimeDir, "supervisor"))
	cfg := testConfigWithRunner(t, publicKey, units)
	cfg.RuntimeDir = runtimeDir
	cfg.ExecAuditRecorder = nil
	cfg.Resources.SampleInterval = time.Hour
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	// The test config's working root is a sandbox's, which a test machine
	// need not have: the exec runs in a directory of the test's own.
	workdir := t.TempDir()
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: workdir,
		RuntimeDir:  runtimeDir,
		Units:       units,
		Env:         map[string]string{"PATH": os.Getenv("PATH")},
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	created, err := manager.Create(ctx, testCaller, execs.CreateRequest{
		Shell:   true,
		Workdir: workdir,
		// The login shell's profile resets PATH, so the agent is put on it
		// here.
		StartupCommand: []string{"env", "PATH=" + bin + ":/usr/bin:/bin", runner},
		Env: map[string]string{
			"DISCOBOX_HARNESS_COMMAND": execs.QuoteShellArg("sh") + " -c " + execs.QuoteShellArg("echo 'error: unknown option' >&2; exit 1"),
			"DISCOBOX_HARNESS_GATE":    workdir,
		},
		TTY:  true,
		Rows: 10,
		Cols: 80,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = units.Stop(context.Background(), created.Unit) })
	if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	// The harness has ended and said so before the wait is made.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if status, err := manager.ProgramStatus(ctx, created.ID); err == nil && status != nil && status.State == "error" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the runner never reported the harness's exit")
		}
		time.Sleep(50 * time.Millisecond)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/execs/"+created.ID+"/wait",
		strings.NewReader(`{"until":{"programStates":[{"state":"idle"},{"state":"done"},{"state":"error"}],"fromLastInput":true},"timeoutSeconds":3}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(resp, req)
	var got struct {
		Reason        string `json:"reason"`
		ProgramStatus struct {
			State string `json:"state"`
			Msg   string `json:"msg"`
		} `json:"programStatus"`
	}
	_ = json.Unmarshal(resp.Body.Bytes(), &got)
	if resp.Code != http.StatusOK || got.Reason != "program" || got.ProgramStatus.State != "error" || got.ProgramStatus.Msg != "the harness exited with status 1" {
		t.Fatalf("wait = %d %s, want the harness's exit, reported before the wait", resp.Code, resp.Body.String())
	}
}

// A terminal call's failure reaches the caller as the status it means:
// input no terminal could take is the caller's to fix (400), a terminal not
// up yet or already ended is a conflict to ask again about (409), and only
// what the agent cannot account for is a bad gateway.
func TestTerminalErrorStatus(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: part 0 is empty", shimruntime.ErrInvalidInput), http.StatusBadRequest},
		{execs.ErrNotUp, http.StatusConflict},
		{fmt.Errorf("start: %w", execs.ErrNotUp), http.StatusConflict},
		{execs.ErrSessionGone, http.StatusConflict},
		{execs.ErrNotFound, http.StatusNotFound},
		{errors.New("rex-server: connection reset"), http.StatusBadGateway},
	} {
		var status statusError
		if !errors.As(terminalError(tc.err), &status) || status.StatusCode() != tc.want {
			t.Errorf("terminalError(%v) = %v, want status %d", tc.err, terminalError(tc.err), tc.want)
		}
	}
}

// An attach, or a one-shot, that could not connect says why in its status.
func TestAttachErrorStatus(t *testing.T) {
	h := &handler{}
	for _, tc := range []struct {
		err  error
		want int
	}{
		{execs.ErrNotFound, http.StatusNotFound},
		{errors.New("shim went away"), http.StatusInternalServerError},
	} {
		recorder := httptest.NewRecorder()
		h.writeAttachError(context.Background(), recorder, "ex_1", tc.err)
		if recorder.Code != tc.want {
			t.Errorf("%v: status %d, want %d", tc.err, recorder.Code, tc.want)
		}
	}
}
