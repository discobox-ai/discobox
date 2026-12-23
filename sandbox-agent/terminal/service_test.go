package terminal

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/x/shorttmp"
)

// newHarnesslessService builds a terminal service with no resolved harness, so
// harness resolution falls back to the shell.
func newHarnesslessService(t *testing.T) *Service {
	t.Helper()
	dir := shorttmp.Dir(t)
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Env:         map[string]string{"PATH": "/usr/bin"},
		Units:       &fakeUnits{},
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	svc, err := NewService(ServiceConfig{
		Execs:       execManager,
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Units:       &fakeUnits{},
		Installer:   &noopInstaller{},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

// Every sandbox gets a default terminal, so a sandbox with no harness configured
// resolves to a shell rather than to nothing at all: clients (run) always have a
// terminal to attach to.
func TestTerminalFallsBackToShellWhenNoHarnessConfigured(t *testing.T) {
	svc := newHarnesslessService(t)
	terminal, err := svc.Create(context.Background(), testCaller, CreateRequest{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if HarnessID(terminal) != ShellHarnessID {
		t.Fatalf("harnessId = %q, want %q (metadata=%v)", HarnessID(terminal), ShellHarnessID, terminal.Metadata)
	}
	if len(terminal.Command) != 2 || !strings.HasSuffix(terminal.Command[0], "sh") || terminal.Command[1] != "-l" {
		t.Fatalf("command = %v, want a login shell", terminal.Command)
	}
	if !terminal.TTY {
		t.Fatal("shell terminal must allocate a TTY")
	}
	if len(terminal.StartupCommand) != 0 {
		t.Fatalf("shell fallback terminal must not type in a startup command, got %v", terminal.StartupCommand)
	}
}

type fakeUnits struct {
	starts []execs.StartRequest
	// envs is each start's environment, as its shim reads it.
	envs []map[string]string
}

func (f *fakeUnits) Start(_ context.Context, req execs.StartRequest) (execs.StartResult, error) {
	f.starts = append(f.starts, req)
	f.envs = append(f.envs, execstest.StartEnv(req))
	return execs.StartResult{Unit: req.Unit}, nil
}
func (f *fakeUnits) Stop(context.Context, string) error { return nil }

// Status reports an absent unit the way systemd does: no error, unloaded. An
// error here would mean "could not ask", which no longer demotes an exec to
// lost, so spelling absence as an error would make this fake answer something
// production never answers.
func (f *fakeUnits) Status(_ context.Context, unit string) (execs.UnitStatus, error) {
	return execs.UnitStatus{Unit: unit, Loaded: false, Status: execs.StatusExited}, nil
}
func (f *fakeUnits) List(context.Context) ([]execs.UnitStatus, error) { return nil, nil }

// Watch reports no unit changes: these tests drive the manager directly rather
// than through the watcher.
func (f *fakeUnits) Keep(context.Context, execs.KeepRequest) error       { return nil }
func (f *fakeUnits) Adopt(context.Context, execs.AdoptRequest) error     { return nil }
func (f *fakeUnits) Release(context.Context, string) error               { return nil }
func (f *fakeUnits) Contain(context.Context, execs.ContainRequest) error { return nil }

func (f *fakeUnits) Watch(ctx context.Context) (<-chan string, error) {
	ch := make(chan string)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

type noopInstaller struct {
	// mu guards calls, which concurrent launches may make.
	mu    sync.Mutex
	calls []config.Harness
}

func (n *noopInstaller) EnsureInstalled(_ context.Context, harness config.Harness, _ string, _ map[string]string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, harness)
	return nil
}

func (n *noopInstaller) RestoreSecretFiles(context.Context, config.Harness, map[string]string) ([]string, error) {
	return nil, nil
}

func newTestService(t *testing.T, installer Installer) (*Service, *fakeUnits) {
	t.Helper()
	dir := shorttmp.Dir(t)
	units := &fakeUnits{}
	env := map[string]string{"PATH": "/usr/bin"}
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Env:         env,
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	svc, err := NewService(ServiceConfig{
		Execs:       execManager,
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Harness:     config.Harness{ID: "codex", Command: []string{"codex"}},
		Units:       units,
		Installer:   installer,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, units
}

// A terminal is an exec created in harness mode: it runs as the resolved login
// shell (TTY, real job control) with the harness command typed in as
// StartupCommand, tagged harnessId in metadata, after the installer runs for
// that harness.
func TestServiceCreateResolvesAgentAndTagsMetadata(t *testing.T) {
	installer := &noopInstaller{}
	svc, units := newTestService(t, installer)

	ex, err := svc.Create(context.Background(), testCaller, CreateRequest{Prompt: "hello"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if HarnessID(ex) != "codex" {
		t.Fatalf("harnessId = %q, want codex (metadata=%v)", HarnessID(ex), ex.Metadata)
	}
	if !ex.TTY {
		t.Fatalf("terminal exec must allocate a TTY")
	}
	if len(ex.Command) != 2 || !strings.HasSuffix(ex.Command[0], "sh") || ex.Command[1] != "-l" {
		t.Fatalf("command = %v, want a login shell (the harness runs as its typed-in startup command)", ex.Command)
	}
	// The prompt is a file the environment names, never typed
	// (ADR 26-12-01-209).
	if want := []string{"codex"}; !slices.Equal(harnessArgv(ex.StartupCommand, ex.Env), want) {
		t.Fatalf("startupCommand = %v, want %v", ex.StartupCommand, want)
	}
	if ex.Env[PromptFileEnv] == "" {
		t.Fatalf("env = %v, want %s", ex.Env, PromptFileEnv)
	}
	if len(units.starts) != 1 {
		t.Fatalf("expected one unit start, got %d", len(units.starts))
	}
	if len(installer.calls) != 1 || installer.calls[0].ID != "codex" {
		t.Fatalf("installer calls = %v", installer.calls)
	}
	if env := units.envs[0]["DISCOBOX_TERMINAL_ID"]; env != ex.ID {
		t.Fatalf("DISCOBOX_TERMINAL_ID = %q, want exec id %q", env, ex.ID)
	}
}

// hookInstaller runs a callback while "installing", so tests can observe the
// terminal state the mapper projects as the installing phase.
type hookInstaller struct {
	during func(ctx context.Context)
	err    error
}

func (h hookInstaller) EnsureInstalled(ctx context.Context, _ config.Harness, _ string, _ map[string]string) error {
	if h.during != nil {
		h.during(ctx)
	}
	return h.err
}

func (h hookInstaller) RestoreSecretFiles(context.Context, config.Harness, map[string]string) ([]string, error) {
	return nil, nil
}

// While the install command runs, the terminal record already exists and is
// marked installing, so callers can surface the phase instead of seeing nothing.
func TestServiceCreateMarksInstallingDuringInstall(t *testing.T) {
	var idDuringInstall string
	var installingDuringInstall bool
	installer := hookInstaller{during: func(context.Context) {}}
	svc, _ := newTestService(t, nil)
	// Rewire the service installer to one that can inspect svc mid-install.
	installer.during = func(context.Context) {
		execsDuring := svc.List(context.Background())
		if len(execsDuring) == 1 {
			idDuringInstall = execsDuring[0].ID
			installingDuringInstall = svc.IsInstalling(idDuringInstall)
		}
	}
	svc.installer = installer

	ex, err := svc.Create(context.Background(), testCaller, CreateRequest{primary: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if idDuringInstall != ex.ID {
		t.Fatalf("record id during install = %q, want created exec %q", idDuringInstall, ex.ID)
	}
	if !installingDuringInstall {
		t.Fatalf("exec should be marked installing while its install command runs")
	}
	if svc.IsInstalling(ex.ID) {
		t.Fatalf("exec should no longer be installing after Create returns")
	}
}

// A failing install command leaves no half-installed terminal behind.
func TestServiceCreateInstallFailureRemovesRecord(t *testing.T) {
	svc, _ := newTestService(t, hookInstaller{err: errors.New("install boom")})
	if _, err := svc.Create(context.Background(), testCaller, CreateRequest{primary: true}); err == nil {
		t.Fatalf("expected install failure error")
	}
	if execsAfter := svc.List(context.Background()); len(execsAfter) != 0 {
		t.Fatalf("failed install must remove the terminal record, got %d execs", len(execsAfter))
	}
}

// An explicit unknown harness is rejected; a known one is honored.
func TestServiceCreateExplicitAgent(t *testing.T) {
	svc, _ := newTestService(t, &noopInstaller{})
	if _, err := svc.Create(context.Background(), testCaller, CreateRequest{HarnessID: "missing"}); err == nil {
		t.Fatalf("expected error for unknown harness")
	}
	if _, err := svc.Create(context.Background(), testCaller, CreateRequest{HarnessID: "codex"}); err != nil {
		t.Fatalf("known harness create: %v", err)
	}
}

func TestPrimaryCreateRequest(t *testing.T) {
	harness := config.Harness{ID: "codex", Command: []string{"codex"}, RelaunchCommand: []string{"codex", "resume"}}
	// First start: the prompt, no relaunch command, and nothing typed after
	// the command (ADR 26-12-01-209 §2).
	first := primaryCreateRequest(harness, "codex", []string{"do a thing"}, false)
	if !first.primary || first.resume || first.Prompt != "do a thing" {
		t.Fatalf("first start = %#v", first)
	}
	// Subsequent start: the relaunch command replaces the run command, and the
	// prompt is still carried (ADR 0086 §4). A harness that resumes a session
	// ignores it; a sandbox whose first launch failed has no session to resume,
	// and its user would otherwise arrive at a terminal that has forgotten what
	// it was for.
	resume := primaryCreateRequest(harness, "codex", []string{"do a thing"}, true)
	if !resume.resume || resume.Prompt != "do a thing" {
		t.Fatalf("resume = %#v", resume)
	}
	// The shell fallback never takes the prompt, on any start.
	shell := primaryCreateRequest(config.Harness{ID: ShellHarnessID, Command: []string{"/bin/sh", "-l"}}, ShellHarnessID, []string{"p"}, false)
	if shell.resume || shell.Prompt != "" {
		t.Fatalf("shell = %#v", shell)
	}
}

// A revived terminal runs its resume command and nothing after it: its prompt
// is in the file PromptFileEnv names (ADR 26-12-01-209 §2).
func TestReviveStartupCommandTypesNoPrompt(t *testing.T) {
	svc, _ := newTestService(t, &noopInstaller{})
	revive := func(harness config.Harness, id string) []string {
		t.Helper()
		startup, env, err := svc.startupCommand(harness, id, false, true)
		if err != nil {
			t.Fatal(err)
		}
		return harnessArgv(startup, env)
	}
	harness := config.Harness{ID: "codex", Command: []string{"codex"}, RelaunchCommand: []string{"codex", "resume"}}
	if got, want := revive(harness, "codex"), []string{"codex", "resume"}; !slices.Equal(got, want) {
		t.Fatalf("revive = %v, want %v", got, want)
	}
	// With no relaunch command, the bare command.
	if got, want := revive(config.Harness{ID: "codex", Command: []string{"codex"}}, "codex"), []string{"codex"}; !slices.Equal(got, want) {
		t.Fatalf("revive without relaunch = %v, want %v", got, want)
	}
	// The shell types nothing: it is the terminal.
	if got := revive(harness, ShellHarnessID); got != nil {
		t.Fatalf("shell revive = %v, want nothing typed", got)
	}
}

// A harness terminal is typed into a login shell, so it has the shell's job
// control.
func TestAHarnessRunsInsideALoginShell(t *testing.T) {
	svc, _ := newTestService(t, &noopInstaller{})

	created, err := svc.Create(context.Background(), testCaller, CreateRequest{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if !slices.Equal(harnessArgv(created.StartupCommand, created.Env), []string{"codex"}) {
		t.Fatalf("startup command = %v, want the harness typed into the shell", created.StartupCommand)
	}
}

// A registered shell has a generated config ID, unlike the fallback's literal
// shell ID. Its empty command is the contract for a single login shell.
func TestRegisteredShellHasNoStartupCommand(t *testing.T) {
	svc, _ := newTestService(t, &noopInstaller{})
	svc.harness = config.Harness{ID: "registered-shell"}
	if _, err := svc.Create(context.Background(), testCaller, CreateRequest{Prompt: "not a shell command"}); err == nil {
		t.Fatal("a shell terminal took a prompt")
	}
	ex, err := svc.Create(context.Background(), testCaller, CreateRequest{primary: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(ex.StartupCommand) != 0 {
		t.Fatalf("registered shell startup = %q", ex.StartupCommand)
	}
	if HarnessID(ex) != "registered-shell" {
		t.Fatalf("harness identity = %q", HarnessID(ex))
	}
	req := primaryCreateRequest(svc.harness, svc.harness.ID, []string{"not a shell command"}, false)
	if req.Prompt != "" {
		t.Fatalf("shell received prompt: %q", req.Prompt)
	}
}
