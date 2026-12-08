package terminal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/x/shorttmp"
)

func openAgentStore(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return st
}

// relaunchedEvents is each exec.relaunched event's details, oldest first.
func relaunchedEvents(t *testing.T, st *store.Store, execID string) []map[string]any {
	t.Helper()
	events, err := st.ListEvents(context.Background(), store.ExecEventFilter{ExecID: execID, Type: "exec.relaunched", Limit: 10})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []map[string]any
	for _, event := range events {
		out = append(out, event.Details)
	}
	return out
}

// restartUses is each exec.relaunched event's restartUse, "" for none,
// sorted.
func restartUses(t *testing.T, st *store.Store, execID string) []string {
	t.Helper()
	var uses []string
	for _, event := range relaunchedEvents(t, st, execID) {
		use, _ := event["restartUse"].(string)
		uses = append(uses, use)
	}
	slices.Sort(uses)
	return uses
}

// resumeRecord is a record as a program of this test's user reports it.
func resumeRecord(scope, cwd string, argv ...string) *execs.RestartCommand {
	return &execs.RestartCommand{Argv: argv, Cwd: cwd, UID: int64(os.Getuid()), Scope: scope}
}

// assertResumes checks that the terminal's last start resumes want: it runs
// discobox-resume, with the record in its environment.
func assertResumes(t *testing.T, svc *Service, units *shimUnits, id string, want *execs.RestartCommand) {
	t.Helper()
	if got := harnessArgv(units.starts[len(units.starts)-1].StartupCommand); !slices.Equal(got, []string{ResumeCommand}) {
		t.Fatalf("startup command = %q, want %q", got, ResumeCommand)
	}
	exec, ok := svc.Get(id)
	if !ok {
		t.Fatalf("terminal %s is gone", id)
	}
	var resume Resume
	if err := json.Unmarshal([]byte(exec.Env[ResumeEnv]), &resume); err != nil {
		t.Fatalf("%s = %q: %v", ResumeEnv, exec.Env[ResumeEnv], err)
	}
	if !slices.Equal(resume.Argv, want.Argv) || resume.Cwd != want.Cwd {
		t.Fatalf("resumes %+v, want %+v", resume, want)
	}
	if exec.Restart != nil {
		t.Fatalf("resume record after the resume = %+v, want it consumed", exec.Restart)
	}
}

// A primary whose program reported a resume record keeps its id and its
// record when it is stopped and started, and when the sandbox agent restarts
// in between, which is what a box or server restart does to it
// (ADR 26-12-04-219, ADR 0038). Started again, it resumes the record, not the
// harness's relaunch command and the prompt, and consumes it: the resumed
// program reports anew, and a start without a new report falls back to the
// relaunch command.
func TestPrimaryResumesItsReportedProgram(t *testing.T) {
	ctx := context.Background()
	harness := config.Harness{
		ID:              "claude-code",
		Command:         []string{"discobox-harness-run"},
		RelaunchCommand: []string{"discobox-harness-run", "--resume"},
	}
	dir := shorttmp.Dir(t)
	dbPath := filepath.Join(dir, "agent.db")
	units := &shimUnits{}
	t.Cleanup(units.Close)

	st := openAgentStore(t, dbPath)
	fx := newReviveServiceAt(t, dir, harness, units, st)
	if err := fx.svc.EnsurePrimary(ctx, []string{"fix the tests"}); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	primary, ok := fx.svc.CurrentPrimary()
	if !ok {
		t.Fatal("no primary after first ensure")
	}
	reported := resumeRecord(harness.ID, dir, "discobox-harness-run", "--resume-session", "6a1f")
	if err := st.SetExecRestartCommand(ctx, primary.ID, reported, "registered"); err != nil {
		t.Fatalf("report: %v", err)
	}
	if got, _ := fx.svc.Get(primary.ID); got.Restart == nil || !slices.Equal(got.Restart.Argv, reported.Argv) {
		t.Fatalf("terminal's resume record = %+v, want %+v", got.Restart, reported)
	}

	// Stopped and started within the agent's life.
	markExited(t, fx.svc, primary.ID)
	if err := fx.svc.EnsurePrimary(ctx, []string{"fix the tests"}); err != nil {
		t.Fatalf("ensure after stop: %v", err)
	}
	assertResumes(t, fx.svc, units, primary.ID, reported)

	// The resumed program reports again; stopped, then the agent restarts
	// over the same store and runtime.
	if err := st.SetExecRestartCommand(ctx, primary.ID, reported, "registered"); err != nil {
		t.Fatalf("report again: %v", err)
	}
	markExited(t, fx.svc, primary.ID)
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	st = openAgentStore(t, dbPath)
	t.Cleanup(func() { _ = st.Close() })
	fx = newReviveServiceAt(t, dir, harness, units, st)
	if again, _ := fx.svc.CurrentPrimary(); again.Restart == nil {
		t.Fatal("resume record after agent restart = none, want it kept")
	}
	if err := fx.svc.EnsurePrimary(ctx, []string{"fix the tests"}); err != nil {
		t.Fatalf("ensure after agent restart: %v", err)
	}
	again, ok := fx.svc.CurrentPrimary()
	if !ok || again.ID != primary.ID {
		t.Fatalf("primary after agent restart = %q, want the same identity %q", again.ID, primary.ID)
	}
	assertResumes(t, fx.svc, units, primary.ID, reported)
	if list := fx.svc.List(); len(list) != 1 {
		t.Fatalf("list = %d terminals, want one identity", len(list))
	}

	// Nothing reported since: the next start runs the harness's relaunch
	// command.
	markExited(t, fx.svc, primary.ID)
	if err := fx.svc.EnsurePrimary(ctx, []string{"fix the tests"}); err != nil {
		t.Fatalf("ensure with no record: %v", err)
	}
	if got, want := harnessArgv(units.starts[len(units.starts)-1].StartupCommand), []string{"discobox-harness-run", "--resume"}; !slices.Equal(got, want) {
		t.Fatalf("startup command with no record = %q, want %q", got, want)
	}

	// The trail says what each relaunch did with a record.
	// Events of one second share a timestamp, so their order is not checked.
	if got, want := restartUses(t, st, primary.ID), []string{"", RestartResumed, RestartResumed}; !slices.Equal(got, want) {
		t.Fatalf("relaunches' restartUse = %q, want %q", got, want)
	}
}

// A shell terminal types nothing when it revives, unless a program run in it
// reported itself: then it resumes that program.
func TestShellTerminalResumesTheProgramThatReported(t *testing.T) {
	ctx := context.Background()
	dir := shorttmp.Dir(t)
	units := &shimUnits{}
	t.Cleanup(units.Close)
	st := openAgentStore(t, filepath.Join(dir, "agent.db"))
	t.Cleanup(func() { _ = st.Close() })
	fx := newReviveServiceAt(t, dir, config.Harness{ID: ShellHarnessID}, units, st)
	created, err := fx.svc.Create(ctx, CreateRequest{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	reported := resumeRecord(ShellHarnessID, "", "htop", "-d", "10")
	if err := st.SetExecRestartCommand(ctx, created.ID, reported, "registered"); err != nil {
		t.Fatalf("report: %v", err)
	}
	markExited(t, fx.svc, created.ID)
	if _, err := fx.svc.Revive(ctx, created.ID); err != nil {
		t.Fatalf("revive: %v", err)
	}
	assertResumes(t, fx.svc, units, created.ID, reported)
}

// A record the terminal cannot resume as reported is discarded, and the
// terminal starts as it would with none: one reported by a program of another
// user, and one whose directory is gone.
func TestUnresumableRecordIsDiscarded(t *testing.T) {
	ctx := context.Background()
	dir := shorttmp.Dir(t)
	units := &shimUnits{}
	t.Cleanup(units.Close)
	st := openAgentStore(t, filepath.Join(dir, "agent.db"))
	t.Cleanup(func() { _ = st.Close() })
	fx := newReviveServiceAt(t, dir, config.Harness{ID: ShellHarnessID}, units, st)
	created, err := fx.svc.Create(ctx, CreateRequest{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	otherUser := resumeRecord(ShellHarnessID, "", "htop")
	otherUser.UID++
	gone := resumeRecord(ShellHarnessID, filepath.Join(dir, "gone"), "htop")
	for _, record := range []*execs.RestartCommand{otherUser, gone} {
		if err := st.SetExecRestartCommand(ctx, created.ID, record, "registered"); err != nil {
			t.Fatalf("report: %v", err)
		}
		markExited(t, fx.svc, created.ID)
		if _, err := fx.svc.Revive(ctx, created.ID); err != nil {
			t.Fatalf("revive: %v", err)
		}
		if got := units.starts[len(units.starts)-1].StartupCommand; len(got) != 0 {
			t.Fatalf("startup command for %+v = %q, want none", record, got)
		}
		if got, _ := fx.svc.Get(created.ID); got.Restart != nil {
			t.Fatalf("record %+v kept, want it discarded", got.Restart)
		}
	}
	if got, want := restartUses(t, st, created.ID), []string{RestartCwdGone, RestartUserChanged}; !slices.Equal(got, want) {
		t.Fatalf("relaunches' restartUse = %q, want %q", got, want)
	}
}

// A record is its harness's: once the sandbox runs another harness, a revive
// runs that harness's relaunch command, not a command the harness it left
// behind reported, which the new one's launcher may not know
// (ADR 26-10-24-650 §4). The record is kept, and counts again under the
// harness that made it.
func TestRecordFromAnotherHarnessIsNotResumed(t *testing.T) {
	ctx := context.Background()
	dir := shorttmp.Dir(t)
	dbPath := filepath.Join(dir, "agent.db")
	units := &shimUnits{}
	t.Cleanup(units.Close)
	claude := config.Harness{ID: "claude-code", Command: []string{"discobox-harness-run"}, RelaunchCommand: []string{"discobox-harness-run", "--resume"}}
	codex := config.Harness{ID: "codex", Command: []string{"discobox-harness-run"}, RelaunchCommand: []string{"discobox-harness-run", "--resume"}}

	st := openAgentStore(t, dbPath)
	t.Cleanup(func() { _ = st.Close() })
	fx := newReviveServiceAt(t, dir, claude, units, st)
	if err := fx.svc.EnsurePrimary(ctx, nil); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	primary, _ := fx.svc.CurrentPrimary()
	if primary.RestartScope != claude.ID {
		t.Fatalf("run's restart scope = %q, want its harness %q", primary.RestartScope, claude.ID)
	}
	reported := resumeRecord(claude.ID, "", "discobox-harness-run", "--resume-session", "6a1f")
	if err := st.SetExecRestartCommand(ctx, primary.ID, reported, "registered"); err != nil {
		t.Fatalf("report: %v", err)
	}
	markExited(t, fx.svc, primary.ID)

	// The box is switched to Codex while stopped.
	fx = newReviveServiceAt(t, dir, codex, units, st)
	if err := fx.svc.EnsurePrimary(ctx, nil); err != nil {
		t.Fatalf("ensure under codex: %v", err)
	}
	if got, want := harnessArgv(units.starts[len(units.starts)-1].StartupCommand), []string{"discobox-harness-run", "--resume"}; !slices.Equal(got, want) {
		t.Fatalf("startup command under codex = %q, want its relaunch %q", got, want)
	}
	again, _ := fx.svc.CurrentPrimary()
	if again.RestartScope != codex.ID {
		t.Fatalf("revived run's restart scope = %q, want %q", again.RestartScope, codex.ID)
	}
	// What is shown is what a start runs: nothing, under Codex.
	if got := fx.svc.RestartCommand(again); got != nil {
		t.Fatalf("resume record shown under codex = %+v, want none", got)
	}

	// And back to Claude Code: its record counts again.
	markExited(t, fx.svc, primary.ID)
	fx = newReviveServiceAt(t, dir, claude, units, st)
	back, _ := fx.svc.CurrentPrimary()
	if got := fx.svc.RestartCommand(back); got == nil || !slices.Equal(got.Argv, reported.Argv) {
		t.Fatalf("resume record shown back under claude-code = %+v, want %+v", got, reported)
	}
	if err := fx.svc.EnsurePrimary(ctx, nil); err != nil {
		t.Fatalf("ensure back under claude-code: %v", err)
	}
	assertResumes(t, fx.svc, units, primary.ID, reported)
}
