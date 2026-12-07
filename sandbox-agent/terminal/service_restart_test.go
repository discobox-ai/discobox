package terminal

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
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

// relaunchedEvents returns the details of the exec.relaunched events.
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

// A primary whose program registered a restart command keeps its id and its
// registration when it is stopped and started, and when the sandbox agent
// restarts in between, which is what a box or server restart does to it
// (ADR 26-12-04-219, ADR 0038). Started again, it runs exactly the
// registered command, not the harness's relaunch command and the prompt;
// cleared, it falls back to the relaunch command.
func TestPrimaryRestartsWithItsRegisteredCommand(t *testing.T) {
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
	registered := []string{"discobox-harness-run", "--resume-session", "6a1f"}
	if err := st.SetExecRestartCommand(ctx, primary.ID, harness.ID, registered); err != nil {
		t.Fatalf("register: %v", err)
	}
	if got, _ := fx.svc.Get(primary.ID); !slices.Equal(got.RestartCommand, registered) {
		t.Fatalf("terminal's restart command = %q, want %q", got.RestartCommand, registered)
	}

	// Stopped and started within the agent's life.
	markExited(t, fx.svc, primary.ID)
	if err := fx.svc.EnsurePrimary(ctx, []string{"fix the tests"}); err != nil {
		t.Fatalf("ensure after stop: %v", err)
	}
	if got := harnessArgv(units.starts[len(units.starts)-1].StartupCommand); !slices.Equal(got, registered) {
		t.Fatalf("startup command after stop = %q, want the registered %q", got, registered)
	}

	// Stopped, then the agent restarts over the same store and runtime.
	markExited(t, fx.svc, primary.ID)
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	st = openAgentStore(t, dbPath)
	t.Cleanup(func() { _ = st.Close() })
	fx = newReviveServiceAt(t, dir, harness, units, st)
	if err := fx.svc.EnsurePrimary(ctx, []string{"fix the tests"}); err != nil {
		t.Fatalf("ensure after agent restart: %v", err)
	}
	again, ok := fx.svc.CurrentPrimary()
	if !ok || again.ID != primary.ID {
		t.Fatalf("primary after agent restart = %q, want the same identity %q", again.ID, primary.ID)
	}
	if !slices.Equal(again.RestartCommand, registered) {
		t.Fatalf("restart command after agent restart = %q, want %q", again.RestartCommand, registered)
	}
	if got := harnessArgv(units.starts[len(units.starts)-1].StartupCommand); !slices.Equal(got, registered) {
		t.Fatalf("startup command after agent restart = %q, want the registered %q", got, registered)
	}
	if list := fx.svc.List(); len(list) != 1 {
		t.Fatalf("list = %d terminals, want one identity", len(list))
	}

	// Cleared, the next start falls back to the harness's relaunch command.
	if err := st.SetExecRestartCommand(ctx, primary.ID, harness.ID, nil); err != nil {
		t.Fatalf("clear: %v", err)
	}
	markExited(t, fx.svc, primary.ID)
	if err := fx.svc.EnsurePrimary(ctx, []string{"fix the tests"}); err != nil {
		t.Fatalf("ensure after clear: %v", err)
	}
	if got, want := harnessArgv(units.starts[len(units.starts)-1].StartupCommand), []string{"discobox-harness-run", "--resume"}; !slices.Equal(got, want) {
		t.Fatalf("startup command after clear = %q, want %q", got, want)
	}

	// The trail says which each relaunch ran.
	events := relaunchedEvents(t, st, primary.ID)
	if len(events) != 3 {
		t.Fatalf("relaunched events = %d, want 3", len(events))
	}
	registeredCount := 0
	for _, event := range events {
		registered, ok := event["registered"].(bool)
		if !ok {
			t.Fatalf("relaunch missing registered flag: %v", event)
		}
		if registered {
			registeredCount++
		}
	}
	if registeredCount != 2 {
		t.Fatalf("registered relaunches = %d, want 2 of 3", registeredCount)
	}
}

// A shell terminal types nothing when it revives, unless a program typed into
// it registered itself: then it restarts that program.
func TestShellTerminalRestartsTheProgramThatRegistered(t *testing.T) {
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
	registered := []string{"htop", "-d", "10"}
	if err := st.SetExecRestartCommand(ctx, created.ID, ShellHarnessID, registered); err != nil {
		t.Fatalf("register: %v", err)
	}
	markExited(t, fx.svc, created.ID)
	if _, err := fx.svc.Revive(ctx, created.ID); err != nil {
		t.Fatalf("revive: %v", err)
	}
	if got := units.starts[len(units.starts)-1]; !slices.Equal(got.StartupCommand, registered) {
		t.Fatalf("startup command = %q, want %q", got.StartupCommand, registered)
	}
}

// A registration is its harness's: once the sandbox runs another harness, a
// revive types that harness's relaunch command, not a command the harness it
// left behind registered, which the new one's launcher may not know
// (ADR 26-10-24-650 §4). The registration is kept, and counts again under
// the harness that made it.
func TestRegistrationFromAnotherHarnessIsNotTyped(t *testing.T) {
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
	registered := []string{"discobox-harness-run", "--resume-session", "6a1f"}
	if err := st.SetExecRestartCommand(ctx, primary.ID, claude.ID, registered); err != nil {
		t.Fatalf("register: %v", err)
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
		t.Fatalf("restart command shown under codex = %q, want none", got)
	}

	// And back to Claude Code: its registration counts again.
	markExited(t, fx.svc, primary.ID)
	fx = newReviveServiceAt(t, dir, claude, units, st)
	if err := fx.svc.EnsurePrimary(ctx, nil); err != nil {
		t.Fatalf("ensure back under claude-code: %v", err)
	}
	if got := harnessArgv(units.starts[len(units.starts)-1].StartupCommand); !slices.Equal(got, registered) {
		t.Fatalf("startup command back under claude-code = %q, want %q", got, registered)
	}
	back, _ := fx.svc.CurrentPrimary()
	if got := fx.svc.RestartCommand(back); !slices.Equal(got, registered) {
		t.Fatalf("restart command shown back under claude-code = %q, want %q", got, registered)
	}
}
