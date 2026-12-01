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

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
	"github.com/discobox-ai/x/shorttmp"
)

// A wait on hook events answers with the first hook the caller named, recorded
// after the wait began or after the resume point it was given, and every
// answer carries a resume point from which nothing is missed (ADR 0137 §3).
func TestWaitAnswersWithTheNamedHook(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	st := openAgentStore(t)
	runner := &sandboxAgentFakeRunner{}
	cfg := testConfigWithRunner(t, publicKey, runner)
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
	term, err := service.Create(context.Background(), terminal.CreateRequest{})
	if err != nil {
		t.Fatalf("create terminal: %v", err)
	}
	record := func(event string) agentstore.HarnessHookRecord {
		t.Helper()
		hook, err := st.RecordHarnessHook(context.Background(), agentstore.HarnessHookRecord{TerminalID: term.ID, Provider: "claude", Event: event})
		if err != nil {
			t.Fatalf("record hook: %v", err)
		}
		return hook
	}
	type result struct {
		Reason      string `json:"reason"`
		ResumeAfter string `json:"resumeAfter"`
		Hook        struct {
			ID    string `json:"id"`
			Event string `json:"event"`
		} `json:"hook"`
	}
	wait := func(body string) (int, result) {
		t.Helper()
		resp := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/execs/"+term.ID+"/wait", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
		router.ServeHTTP(resp, req)
		var out result
		_ = json.Unmarshal(resp.Body.Bytes(), &out)
		return resp.Code, out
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

// primaryRunCommand makes this test binary the primary runner
// (`discobox-primary-run`), as the agent's binary is under that name.
const primaryRunCommand = "primary-run"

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
	self, err := os.Executable()
	if err != nil {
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
	created, err := manager.Create(ctx, execs.CreateRequest{
		Shell:          true,
		Workdir:        workdir,
		StartupCommand: []string{self, primaryRunCommand, workdir, "sh", "-c", "echo 'error: unknown option' >&2; exit 1"},
		TTY:            true,
		Rows:           10,
		Cols:           80,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = units.Stop(context.Background(), created.Unit) })
	if _, err := manager.Start(ctx, created.ID); err != nil {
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
