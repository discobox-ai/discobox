package terminal

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/x/shorttmp"
)

// dyingUnits is a unit manager whose chosen starts leave a unit that is gone
// before its shim listens, as one that exits 127 in the dynamic loader is.
// Every other start runs.
type dyingUnits struct {
	*shimUnits
	// dies says whether the start with this number, from 1, is such a one.
	dies     func(start int) bool
	starts   int
	commands [][]string
	dead     sync.Map
}

func newDyingUnits(t *testing.T, dies func(int) bool) *dyingUnits {
	t.Helper()
	units := &dyingUnits{shimUnits: &shimUnits{}, dies: dies}
	t.Cleanup(units.Close)
	return units
}

func dieOnStart(starts ...int) func(int) bool {
	return func(start int) bool { return slices.Contains(starts, start) }
}

func (u *dyingUnits) Start(ctx context.Context, req execs.StartRequest) (execs.StartResult, error) {
	u.starts++
	u.commands = append(u.commands, req.StartupCommand)
	if u.dies(u.starts) {
		u.dead.Store(req.Unit, true)
		u.envs = append(u.envs, execstest.StartEnv(req))
		return execs.StartResult{Unit: req.Unit}, nil
	}
	u.dead.Delete(req.Unit)
	return u.shimUnits.Start(ctx, req)
}

func (u *dyingUnits) Status(ctx context.Context, unit string) (execs.UnitStatus, error) {
	if _, dead := u.dead.Load(unit); dead {
		return execs.UnitStatus{Unit: unit, Loaded: true, Status: execs.StatusFailed}, nil
	}
	return u.shimUnits.Status(ctx, unit)
}

var codexHarness = config.Harness{ID: "codex", Command: []string{"codex"}, RelaunchCommand: []string{"codex", "resume"}}

func newRetryService(t *testing.T, units *dyingUnits, state PrimaryStateStore, awaitRun func(context.Context) error) *Service {
	t.Helper()
	dir := shorttmp.Dir(t)
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Env:         map[string]string{"PATH": "/usr/bin"},
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	installer := newBlockingInstaller()
	close(installer.release)
	svc, err := NewService(ServiceConfig{
		Execs:             manager,
		WorkingRoot:       dir,
		RuntimeDir:        filepath.Join(dir, "rt"),
		Harness:           codexHarness,
		Units:             units,
		Installer:         installer,
		PrimaryState:      state,
		AwaitProvisionRun: awaitRun,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

// typed reports whether a launch typed the relaunch command, and fails one
// that typed no harness at all. Linux types the runner, with a flag to resume;
// elsewhere the harness's own command is typed.
func typed(t *testing.T, command []string) (resumed bool) {
	t.Helper()
	want := Runner
	if runtime.GOOS != "linux" {
		want = "codex"
	}
	if len(command) == 0 || command[0] != want {
		t.Fatalf("launch typed %q, want %s", command, want)
	}
	return slices.Contains(command, ResumeFlag) || slices.Contains(command, "resume")
}

func TestBootRelaunchesAPrimaryWhoseShimNeverListened(t *testing.T) {
	units := newDyingUnits(t, dieOnStart(1))
	svc := newRetryService(t, units, &countingPrimaryState{}, nil)

	if err := svc.EnsurePrimary(context.Background(), nil); err != nil {
		t.Fatalf("boot's launch gave up after %d start(s): %v", units.starts, err)
	}
	// It has no session, so both launches type the run command.
	if len(units.commands) != 2 || typed(t, units.commands[0]) || typed(t, units.commands[1]) {
		t.Fatalf("launches = %q, want the run command twice", units.commands)
	}
}

// A unit whose shim never listens, however often it is started, is tried three
// times, the last once the whole provisioning run is over.
func TestBootGivesUpOnAPrimaryThatNeverRuns(t *testing.T) {
	units := newDyingUnits(t, func(int) bool { return true })
	var startsWhenProvisioned int
	svc := newRetryService(t, units, &countingPrimaryState{}, func(context.Context) error {
		startsWhenProvisioned = units.starts
		return errors.New("a feature failed")
	})

	if err := svc.EnsurePrimary(context.Background(), nil); err == nil {
		t.Fatal("boot reported a primary that never ran as launched")
	}
	if units.starts != 3 || startsWhenProvisioned != 2 {
		t.Fatalf("starts = %d, %d of them before provisioning ended; want 3 and 2", units.starts, startsWhenProvisioned)
	}
}

// A primary that ran before and whose relaunch dies keeps its session: the
// retry types the relaunch command and still carries the boot's wakes. That
// holds when the launch mark was never written, since the record says it ran.
func TestBootRetryOfARelaunchKeepsTheSessionAndTheWakes(t *testing.T) {
	for name, marked := range map[string]bool{"marked": true, "unmarked": false} {
		t.Run(name, func(t *testing.T) {
			units := newDyingUnits(t, dieOnStart(2))
			state := &countingPrimaryState{}
			svc := newRetryService(t, units, state, nil)
			if err := svc.EnsurePrimary(context.Background(), []string{"say hello"}); err != nil {
				t.Fatalf("first launch: %v", err)
			}
			primary, ok := svc.CurrentPrimary(context.Background())
			if !ok {
				t.Fatal("no primary")
			}
			markExited(t, svc, primary.ID)
			state.launched = marked
			svc.wake, svc.wakeTaken = "/wake/due", false

			if err := svc.EnsurePrimary(context.Background(), []string{"say hello"}); err != nil {
				t.Fatalf("relaunch: %v", err)
			}

			if len(units.commands) != 3 || !typed(t, units.commands[1]) || !typed(t, units.commands[2]) {
				t.Fatalf("launches = %q, want the relaunch command after the first", units.commands)
			}
			for _, env := range units.envs[1:] {
				if env[WakeEnv] != "/wake/due" {
					t.Errorf("%s = %q, want the wake on the relaunch and its retry", WakeEnv, env[WakeEnv])
				}
			}
		})
	}
}

// A terminal that has never run, started again by its client, runs as a first
// launch does, with its prompt and what its create request set, however often
// the launch failed before.
func TestReviveOfATerminalThatNeverRanRunsItsPrompt(t *testing.T) {
	units := newDyingUnits(t, dieOnStart(1, 2))
	svc := newRetryService(t, units, &countingPrimaryState{}, nil)
	ctx := context.Background()
	created, err := svc.Create(ctx, testCaller, CreateRequest{Prompt: "say hello", Env: map[string]string{"ASKED": "yes"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc.Start(ctx, testCaller, created); err == nil {
		t.Fatal("a start whose shim died succeeded")
	}
	if _, err := svc.Revive(ctx, testCaller, created.ID); err == nil {
		t.Fatal("a revive whose shim died succeeded")
	}

	if _, err := svc.Revive(ctx, testCaller, created.ID); err != nil {
		t.Fatalf("revive: %v", err)
	}

	for i, command := range units.commands {
		if typed(t, command) {
			t.Errorf("launch %d typed %q, want the run command", i+1, command)
		}
	}
	env := units.envs[len(units.envs)-1]
	if env["ASKED"] != "yes" || env[PromptFileEnv] == "" {
		t.Errorf("env = ASKED=%q %s=%q, want both", env["ASKED"], PromptFileEnv, env[PromptFileEnv])
	}
}

// A client's own start of the primary marks it launched, as the boot's does.
func TestAClientStartMarksThePrimaryLaunched(t *testing.T) {
	units := newDyingUnits(t, dieOnStart())
	state := &countingPrimaryState{}
	svc := newRetryService(t, units, state, nil)
	ctx := context.Background()
	created, err := svc.Create(ctx, testCaller, CreateRequest{primary: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := svc.Start(ctx, testCaller, created); err != nil {
		t.Fatalf("start: %v", err)
	}

	if !state.launched {
		t.Fatal("the primary ran and was not marked launched")
	}
}

// A primary stopped before it ran has no session either: a client's next start
// runs it with the run command.
func TestAPrimaryStoppedBeforeItRanRunsAsNew(t *testing.T) {
	units := newDyingUnits(t, dieOnStart())
	state := &countingPrimaryState{}
	svc := newRetryService(t, units, state, nil)
	ctx := context.Background()
	created, err := svc.Create(ctx, testCaller, CreateRequest{primary: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc.execs.Stop(ctx, testCaller, created.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}

	if _, err := svc.Revive(ctx, testCaller, created.ID); err != nil {
		t.Fatalf("revive: %v", err)
	}

	if typed(t, units.commands[len(units.commands)-1]) {
		t.Fatalf("launches = %q, want the run command", units.commands)
	}
}

type unwritableLaunchState struct{ countingPrimaryState }

func (s *unwritableLaunchState) MarkPrimaryTerminalLaunched(context.Context) error {
	return errors.New("database is locked")
}

// A client starts the running primary on every attach, so a launch mark that
// cannot be written fails neither the launch nor the attach.
func TestAFailedLaunchMarkDoesNotFailAStart(t *testing.T) {
	units := newDyingUnits(t, dieOnStart())
	svc := newRetryService(t, units, &unwritableLaunchState{}, nil)
	ctx := context.Background()
	if err := svc.EnsurePrimary(ctx, nil); err != nil {
		t.Fatalf("launch: %v", err)
	}
	primary, ok := svc.CurrentPrimary(ctx)
	if !ok {
		t.Fatal("no primary")
	}

	started, err := svc.Start(ctx, testCaller, primary)

	if err != nil || started.Status != execs.StatusRunning {
		t.Fatalf("start of the running primary = %s, %v", started.Status, err)
	}
}

// The mark is written once, however often the running primary is started.
func TestTheLaunchMarkIsWrittenOnce(t *testing.T) {
	units := newDyingUnits(t, dieOnStart())
	state := &countingPrimaryState{}
	svc := newRetryService(t, units, state, nil)
	ctx := context.Background()
	if err := svc.EnsurePrimary(ctx, nil); err != nil {
		t.Fatalf("launch: %v", err)
	}
	primary, ok := svc.CurrentPrimary(ctx)
	if !ok {
		t.Fatal("no primary")
	}

	for range 3 {
		if _, err := svc.Start(ctx, testCaller, primary); err != nil {
			t.Fatalf("start: %v", err)
		}
	}

	if state.marks != 1 {
		t.Fatalf("marks = %d, want 1", state.marks)
	}
}
