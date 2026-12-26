package discovm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adrg/xdg"
	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

// isolateStateRoot points the host's disco-vm state root at a directory of
// the test's own.
func isolateStateRoot(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	xdg.Reload()
	t.Cleanup(xdg.Reload)
}

// fakeConfig is a provider on disco-vm's fake driver, whose guest agent is
// this test binary, which TestMain lets play one.
func fakeConfig(t *testing.T) settings {
	t.Helper()
	return settings{name: "fake"}
}

func fakeInstance(t *testing.T) *model.SandboxProviderInstance {
	t.Helper()
	config, err := json.Marshal(fakeConfig(t).Config)
	if err != nil {
		t.Fatal(err)
	}
	return &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "fake", Config: config}
}

// openRuntime is newRuntime for the provider instance prov_test, closed when
// the test ends as the server closes it.
// boxdSettings is a boxd provider's settings with the region the driver
// requires and no key.
var boxdSettings = settings{name: "boxd", driverConfig: json.RawMessage(`{"region":"fra"}`)}

func openRuntime(t *testing.T, cfg settings) *Runtime {
	t.Helper()
	r, err := newRuntime(cfg, "prov_test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// newFakePool is a runtime on the fake driver that hosts its pools in
// machines booted from a base, as a remote driver's are, through
// poolTestDriver, which it returns.
func newFakePool(t *testing.T, base string) (*Runtime, *poolTestDriver) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake guest's console and log are POSIX shell commands")
	}
	isolateStateRoot(t)
	cfg := fakeConfig(t)
	cfg.Base = base
	r := openRuntime(t, cfg)
	driver := &poolTestDriver{Driver: r.engine.Driver}
	e, err := engine.Open(driver, r.engine.Pool)
	if err != nil {
		t.Fatal(err)
	}
	r.engine = e
	r.host = fakePoolMachine(e, base)
	return r, driver
}

// A pool hosted in a machine: the runtime creates and removes the pool,
// opens its logs, and opens its console. Logs, console and removal go through
// the pool provider the server's factory wraps a runtime in
// (poolruntime.New), around this one.
func TestFakePoolMachineLifecycle(t *testing.T) {
	r, _ := newFakePool(t, "")
	ctx := context.Background()
	instance := fakeInstance(t)
	provider := poolruntime.New(r, Definition("fake"), nil, nil, nil, nil)
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })

	begun := 0
	begin := func(context.Context) error { begun++; return nil }
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), begin); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	inst, err := r.host.(*poolMachine).instance(ctx, pool)
	if err != nil {
		t.Fatalf("no machine named for the pool: %v", err)
	}
	if state := r.engine.State(ctx, inst); state != engine.Running {
		t.Fatalf("pool machine is %s, want running", state)
	}
	if inst.From != "" {
		t.Fatalf("pool machine %+v, want one made fresh from the driver's base", inst)
	}
	if begun != 1 || pool.State != model.PoolStateRegistering || pool.Ready || pool.Schedulable {
		t.Fatalf("after create: begun=%d state=%q ready=%v schedulable=%v, want 1 registering false false", begun, pool.State, pool.Ready, pool.Schedulable)
	}
	if recorded := recordOf(t, pool); recorded.Instance != inst.ID {
		t.Fatalf("RuntimeState = %s, want instance %s", pool.RuntimeState, inst.ID)
	}

	logs, err := provider.OpenLogs(ctx, instance, pool, sandbox.PoolLogOptions{Tail: 2})
	if err != nil {
		t.Fatalf("OpenLogs() error = %v", err)
	}
	text, err := io.ReadAll(logs)
	_ = logs.Close()
	if err != nil || string(text) != "4\n5\n" || logs.Source != "fake machine log" {
		t.Fatalf("OpenLogs() read %q from %q (%v), want the last two lines of the machine's log", text, logs.Source, err)
	}

	if _, err := provider.OpenConsole(ctx, instance, pool, sandbox.ConsoleOptions{}); err == nil {
		t.Fatal("OpenConsole() with no command and no terminal opened one")
	}
	console, err := provider.OpenConsole(ctx, instance, pool, sandbox.ConsoleOptions{Command: []string{"sh", "-c", "echo console-$((40+2)); exit 3"}})
	if err != nil {
		t.Fatalf("OpenConsole() error = %v", err)
	}
	defer console.Close()
	if text := readToEnd(t, console); !strings.Contains(text, "console-42") {
		t.Fatalf("console printed %q, want console-42", text)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if code, err := console.Wait(waitCtx); err != nil || code != 3 {
		t.Fatalf("console Wait() = %d, %v, want the command's exit 3", code, err)
	}

	if err := provider.RemovePool(ctx, nil, nil, instance, pool); err != nil {
		t.Fatalf("RemovePool() error = %v", err)
	}
	if _, err := r.host.(*poolMachine).instance(ctx, pool); !errors.Is(err, errNoPoolMachine) {
		t.Fatalf("pool machine still exists after RemovePool: %v", err)
	}
	if pool.RuntimeState != nil {
		t.Fatalf("RuntimeState = %s after RemovePool, want none", pool.RuntimeState)
	}
	// Removing a pool whose machine is gone is already done.
	if err := provider.RemovePool(ctx, nil, nil, instance, pool); err != nil {
		t.Fatalf("second RemovePool() error = %v", err)
	}
}

// Command argv runs through the login environment and keeps streams separate.
func TestPoolConsoleCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, _ := newFakePool(t, "fake")
	pool := &model.Pool{ID: "pool-command", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	console, err := r.OpenConsole(ctx, nil, pool, sandbox.ConsoleOptions{Command: []string{"sh", "-c", `cat; printf '%s' "$1" >&2; exit 37`, "sh", "literal ; $HOME"}})
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	if _, err := io.WriteString(console, "input\n"); err != nil {
		t.Fatal(err)
	}
	if err := console.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	stderr := make(chan string, 1)
	go func() { b, _ := io.ReadAll(console.Stderr()); stderr <- string(b) }()
	out, err := io.ReadAll(console)
	if err != nil || string(out) != "input\n" {
		t.Fatalf("stdout=%q err=%v", out, err)
	}
	if got := <-stderr; got != "literal ; $HOME" {
		t.Fatalf("stderr=%q", got)
	}
	if code, err := console.Wait(ctx); err != nil || code != 37 {
		t.Fatalf("Wait=%d %v", code, err)
	}
}

// A terminal runs the agent's console helper in the machine, at the size
// asked, with the command after it; a machine with no agent ends the exec
// with 127 and writes nothing, which the console route reads as no agent.
func TestPoolConsoleTerminalRunsTheAgentsHelper(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, _ := newFakePool(t, "fake")
	pool := &model.Pool{ID: "pool-terminal", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	host := r.host.(*poolMachine)

	// The fake guest runs on this machine, so a stand-in agent here is the
	// machine's: it prints the arguments it was run with.
	agent := filepath.Join(t.TempDir(), "discobox-sandbox-agent")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\nprintf '%s|' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	host.agent = agent
	console, err := r.OpenConsole(ctx, nil, pool, sandbox.ConsoleOptions{Terminal: true, Rows: 40, Cols: 120, Command: []string{"top", "-b"}})
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	if out := readToEnd(t, console); out != "--console-pty|--rows|40|--cols|120|--|top|-b|" {
		t.Fatalf("the helper ran with %q", out)
	}
	if code, err := console.Wait(ctx); err != nil || code != 0 {
		t.Fatalf("Wait=%d %v", code, err)
	}

	host.agent = filepath.Join(t.TempDir(), "missing")
	console, err = r.OpenConsole(ctx, nil, pool, sandbox.ConsoleOptions{Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	if out := readToEnd(t, console); out != "" {
		t.Fatalf("a machine with no agent wrote %q", out)
	}
	if code, err := console.Wait(ctx); err != nil || code != 127 {
		t.Fatalf("Wait=%d %v, want 127 for no agent", code, err)
	}
}

// killableProcess is a machine.Process whose Close is a kill that answers
// killErr, and that, as archil's client does, ends the process's stream
// whether the kill worked or not.
type killableProcess struct {
	ended   chan struct{}
	once    sync.Once
	killErr error
	// exited is a command that ended on its own just as the kill went out:
	// Wait reads its exit 0.
	exited bool
	// signaled is the guest's exit frame for the killed command read before
	// the session closed: Wait reads the -1 disco-vm's agent sends for a
	// process a signal ended, with no error.
	signaled bool
}

func (p *killableProcess) Write(b []byte) (int, error) { return len(b), nil }
func (p *killableProcess) CloseStdin() error           { return nil }
func (p *killableProcess) Wait(io.Writer, io.Writer) (int, error) {
	<-p.ended
	if p.exited {
		return 0, nil
	}
	if p.signaled {
		return -1, nil
	}
	return -1, errors.New("the process's connection closed")
}
func (p *killableProcess) Close() error {
	p.once.Do(func() { close(p.ended) })
	return p.killErr
}

// A signal reports the command killed only when the kill worked. One that
// failed may have left a root command running on the pool host, and says so
// rather than reporting 130; but a command that exited on its own as the kill
// went out keeps its own exit, whatever the kill answered. The guest's exit
// frame for a process a signal ended (-1, no error) is the kill's ending too:
// 130 when the kill worked, and an error that says the command ended when it
// did not.
func TestGuestProcessSignalReportsAFailedKill(t *testing.T) {
	failed := errors.New("archil: kill timed out")
	for name, tc := range map[string]struct {
		killErr  error
		exited   bool
		signaled bool
		wantCode int
		wantErr  error
		// wantSays is what a failed kill's error says of the command.
		wantSays string
	}{
		"killed":                  {wantCode: 130},
		"kill failed":             {killErr: failed, wantCode: -1, wantErr: failed, wantSays: "may still be running"},
		"exited as kill went out": {killErr: failed, exited: true, wantCode: 0},
		"killed, exit read first": {signaled: true, wantCode: 130},
		"kill failed, exit read":  {killErr: failed, signaled: true, wantCode: -1, wantErr: failed, wantSays: "ended on a signal"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newGuestProcess(&killableProcess{ended: make(chan struct{}), killErr: tc.killErr, exited: tc.exited, signaled: tc.signaled}, true)
			defer p.Close()
			if err := p.Signal(t.Context(), "INT"); !errors.Is(err, tc.killErr) {
				t.Fatalf("Signal() = %v, want %v", err, tc.killErr)
			}
			code, err := p.Wait(t.Context())
			if code != tc.wantCode || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Fatalf("Wait() = %d, %v, want %d, %v", code, err, tc.wantCode, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), tc.wantSays) {
				t.Fatalf("Wait() error %q does not say %q", err, tc.wantSays)
			}
		})
	}
}

// disco-vm's exec delivers no signal, so a console command is ended by the
// signals that end one, with the status a shell gives a process killed by it,
// and any other signal is refused.
func TestPoolConsoleCommandEndsOnInterrupt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, _ := newFakePool(t, "fake")
	pool := &model.Pool{ID: "pool-signal", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	console, err := r.OpenConsole(ctx, nil, pool, sandbox.ConsoleOptions{Command: []string{"sh", "-c", "echo started; exec sleep 60"}})
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	go func() { _, _ = io.Copy(io.Discard, console.Stderr()) }()
	started := make([]byte, len("started\n"))
	if _, err := io.ReadFull(console, started); err != nil {
		t.Fatal(err)
	}
	if err := console.Signal(ctx, "TSTP"); err == nil {
		t.Fatal("Signal(TSTP) was taken; the machine cannot deliver it")
	}
	if err := console.Signal(ctx, "INT"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(console); err != nil {
		t.Fatalf("output after the interrupt: %v, want its end", err)
	}
	if code, err := console.Wait(ctx); err != nil || code != 130 {
		t.Fatalf("Wait() = %d, %v, want 130", code, err)
	}
}

// A pool machine is made fresh from the base the provider names, which is
// the driver's own configuration (disco-vm ADR 26-11-03-606), and its
// bootstrap names the same base for its sandboxes' machines.
func TestFakePoolMachineBootsTheConfiguredBase(t *testing.T) {
	ctx := context.Background()
	r, driver := newFakePool(t, "fake-other")
	pool := &model.Pool{ID: "pool-10", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	if _, err := r.host.(*poolMachine).instance(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if bases := fakeBasesMade(t); len(bases) != 1 || bases[0] != "fake-other" {
		t.Fatalf("machines made from bases %v, want the configured one", bases)
	}
	if driver.applied[0].MachineBase != "fake-other" {
		t.Fatalf("bootstrap's machine base = %q, want the configured %q", driver.applied[0].MachineBase, "fake-other")
	}
}

// fakeBasesMade is the base of every machine the fake driver made fresh in
// the test's state root, from the marker it leaves at a machine's root.
func fakeBasesMade(t *testing.T) []string {
	t.Helper()
	var bases []string
	root, err := os.OpenRoot(stateRoot("fake"))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != ".disco-vm-install" {
			return err
		}
		data, err := fs.ReadFile(root.FS(), path)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(data)) {
			if base, ok := strings.CutPrefix(strings.TrimSpace(line), "base="); ok {
				bases = append(bases, base)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bases
}

// No driver builds an image: a remote driver's pool machine and sandboxes
// boot from the driver's base, and a local driver has no image defined. Each
// says which, before reading anything.
func TestBuildGuestImageIsUnsupported(t *testing.T) {
	isolateStateRoot(t)
	r := openRuntime(t, boxdSettings)
	if isLocal(r.engine.Driver) {
		t.Fatal("boxd is a local driver")
	}
	for _, opts := range []sandbox.GuestImageBuildOptions{{}, {SourceDir: t.TempDir(), RestartHost: true}} {
		_, err := r.BuildGuestImage(context.Background(), nil, &model.Pool{ID: "pool-12"}, opts)
		if !errors.Is(err, sandbox.ErrGuestImageBuildUnsupported) || !strings.Contains(err.Error(), "driver's base") {
			t.Fatalf("BuildGuestImage(%+v) on boxd = %v, want ErrGuestImageBuildUnsupported naming the base", opts, err)
		}
	}
	local := openRuntime(t, fakeConfig(t))
	_, err := local.BuildGuestImage(context.Background(), nil, &model.Pool{ID: "pool-12"}, sandbox.GuestImageBuildOptions{SourceDir: t.TempDir()})
	if !errors.Is(err, sandbox.ErrGuestImageBuildUnsupported) || !strings.Contains(err.Error(), "no VM image is defined for the fake driver") {
		t.Fatalf("BuildGuestImage() on a local driver = %v, want ErrGuestImageBuildUnsupported", err)
	}
}

// The console and the log are read from inside the machine, so a pool with no
// machine says so rather than hanging.
func TestFakePoolWithoutAMachineHasNoConsoleOrLog(t *testing.T) {
	isolateStateRoot(t)
	r := openRuntime(t, fakeConfig(t))
	r.host = fakePoolMachine(r.engine, "")
	pool := &model.Pool{ID: "pool-3"}
	if _, err := r.OpenConsole(context.Background(), nil, pool, sandbox.ConsoleOptions{Command: []string{"true"}}); !errors.Is(err, errNoPoolMachine) {
		t.Fatalf("OpenConsole() error = %v, want not found", err)
	}
	if _, err := r.OpenLogs(context.Background(), nil, pool, sandbox.PoolLogOptions{}); !errors.Is(err, errNoPoolMachine) {
		t.Fatalf("OpenLogs() error = %v, want not found", err)
	}
	// The agent of a pool whose machine is gone is waited for, not refused:
	// the pool's reconcile creates the machine again (#893).
	if _, err := r.AcquirePoolAgentClient(context.Background(), pool); !errors.Is(err, errNoPoolMachine) || !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("AcquirePoolAgentClient() error = %v, want no machine and not reachable", err)
	}
}

// A host pool agent (vz's shape) has no console to open, and its log is the
// file the supervised agent writes.
func TestHostAgentRefusesAConsoleAndReadsTheAgentLog(t *testing.T) {
	h := &hostAgent{root: t.TempDir()}
	pool := &model.Pool{ID: "pool-4"}
	ctx := context.Background()
	if _, err := h.openConsole(ctx, pool, sandbox.ConsoleOptions{}); !errors.Is(err, sandbox.ErrPoolConsoleUnsupported) {
		t.Fatalf("openConsole() error = %v, want ErrPoolConsoleUnsupported", err)
	}
	if err := h.ensurePoolHost(ctx, pool, nil, nil); !errors.Is(err, errHostAgentNotStaged) {
		t.Fatalf("ensurePoolHost() error = %v, want not staged yet", err)
	}
	if err := os.MkdirAll(h.poolDir(pool.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.poolDir(pool.ID), "pool-agent.log"), []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs, err := h.openLogs(ctx, pool, sandbox.PoolLogOptions{Tail: 1})
	if err != nil {
		t.Fatalf("openLogs() error = %v", err)
	}
	text, _ := io.ReadAll(logs)
	_ = logs.Close()
	if string(text) != "three\n" {
		t.Fatalf("openLogs() read %q, want the last line", text)
	}
	if err := h.removePoolHost(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.poolDir(pool.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pool directory survived removal: %v", err)
	}
}

// Each linked driver but the fake one is a provider type of its own name;
// docker, libkrun and vz are built-in types, and never linked (ADR
// 26-11-11-080 §1).
func TestTypesAreTheLinkedDrivers(t *testing.T) {
	want := []string{"archil", "boxd"}
	if runtime.GOOS == "windows" {
		want = append(want, "hcs")
	}
	if got := Types(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Types() = %v, want %v", got, want)
	}
	for _, name := range []string{"docker", "libkrun", "vz"} {
		if _, err := machine.DefinitionOf(name); err == nil {
			t.Errorf("the %s driver is linked, and its name is a built-in provider type", name)
		}
	}
}

// The server reads no driver's environment: boxd's endpoints set there reach
// no driver it makes, which the provider's own fields alone configure (ADR
// 26-11-11-080 §2).
func TestTheServerReadsNoDriverEnvironment(t *testing.T) {
	isolateStateRoot(t)
	t.Setenv(boxd.AddrEnv, "boxd.example.com:9443")
	t.Setenv(boxd.TokenURLEnv, "http://app.example.com/token")
	t.Setenv(boxd.RegionEnv, "nyc")
	cfg, err := driverConfig("boxd", "prov-test", stateRoot("boxd"), nil, nil)
	if err != nil || cfg.DriverConfig != nil {
		t.Fatalf("boxd's configuration = %s, %v; want none from the environment", cfg.DriverConfig, err)
	}
	if err := validate("boxd", json.RawMessage(`{"driver":{"apiKey":"k","region":"fra"}}`), false); err != nil {
		t.Fatalf("a boxd provider under a refused environment value = %v, want accepted", err)
	}
}

// A pool names the OS its driver boots, as disco-vm reports it: linux on
// boxd, which refuses darwin, and darwin on a driver that reports it, which is
// vz's report, without a vz in this build (ADR 26-11-11-963 §1).
func TestValidatePoolOSIsWhatTheDriverBoots(t *testing.T) {
	if err := PoolOSValidator("boxd")(json.RawMessage(`{"driver":{"region":"fra"}}`), "linux"); err != nil {
		t.Fatalf("a linux pool on boxd: %v", err)
	}
	if err := PoolOSValidator("boxd")(json.RawMessage(`{"driver":{"region":"fra"}}`), "darwin"); err == nil || !strings.Contains(err.Error(), "does not boot darwin") {
		t.Fatalf("a darwin pool on boxd = %v, want refused", err)
	}
	// archil has no networks, but fences each machine at its provider's
	// edge, so its pools are carried (ADR 26-11-16-619 §1).
	if err := PoolOSValidator("archil")(json.RawMessage(`{"driver":{"apiKey":"key-k","region":"aws-us-east-1"}}`), "linux"); err != nil {
		t.Fatalf("a linux pool on archil = %v, want it carried at its edge", err)
	}
	vz := machine.Capabilities{GuestOS: []machine.OS{machine.Darwin, machine.Linux}}
	for _, os := range []string{"linux", "darwin"} {
		if err := bootsOS("vz", vz, os); err != nil {
			t.Fatalf("a %s pool on a driver that boots darwin and linux: %v", os, err)
		}
	}
}

// The factory the server registers builds a pool-backed provider over the
// runtime, whose shims are this binary.
func TestFactoryBuildsAPoolProvider(t *testing.T) {
	isolateStateRoot(t)
	provider, err := FactoryWithPoolManager("fake", nil, nil, nil, nil, func() sandbox.EndpointPolicy { return sandbox.EndpointPolicy{} })(context.Background(), fakeInstance(t))
	if err != nil {
		t.Fatalf("factory error = %v", err)
	}
	defer provider.Close()
	if _, ok := provider.(*poolruntime.Provider); !ok {
		t.Fatalf("factory built %T, want *poolruntime.Provider", provider)
	}
	if provider.Definition().Name != "fake" {
		t.Fatalf("Definition().Name = %q", provider.Definition().Name)
	}
	isolateStateRoot(t)
	cfg, err := driverConfig("fake", localPool, stateRoot("fake"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	if want := shimCommand(exe, stateRoot("fake"), "fake", localPool); strings.Join(cfg.ShimCommand, " ") != strings.Join(want, " ") {
		t.Fatalf("ShimCommand = %q, want %q", cfg.ShimCommand, want)
	}
	if cfg.Pool != localPool || cfg.Dir != stateRoot("fake") {
		t.Fatalf("driver config scope %q dir %q, want %q in the state root", cfg.Pool, cfg.Dir, localPool)
	}
}

// Where a pool's agent runs follows from what the driver is, not from its
// name: a remote driver's pool is a machine, a local one's is a host agent in
// the driver's own state directory.
func TestPoolHostFollowsTheDriversKind(t *testing.T) {
	driver, err := boxd.New(machine.Config{Pool: "prov-test", DriverConfig: json.RawMessage(`{"region":"fra"}`)})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := engine.Open(driver, "prov-test")
	if err != nil {
		t.Fatal(err)
	}
	if host, ok := newPoolHost(remote, settings{}, nil, nil).(*poolMachine); !ok {
		t.Fatalf("a remote driver's pool host is %T, want a pool machine", newPoolHost(remote, settings{}, nil, nil))
	} else if host.shell[0] != "/bin/bash" || host.logs(sandbox.PoolLogOptions{})[0] != "journalctl" {
		t.Fatalf("a pool machine's console %q and log %q are not the Linux machine's", host.shell, host.logs(sandbox.PoolLogOptions{}))
	}
	isolateStateRoot(t)
	local := openRuntime(t, fakeConfig(t))
	if host, ok := local.host.(*hostAgent); !ok {
		t.Fatalf("a local driver's pool host is %T, want a host agent", local.host)
	} else if host.root != stateRoot("fake") {
		t.Fatalf("host agent root = %q, want the driver's state root %q", host.root, stateRoot("fake"))
	}
}

// A remote driver's engine is the provider instance's own disco-vm scope,
// spelled from its ID, so two servers or two providers on one account do not
// take each other's machines for their own. A local driver's is one for every
// provider, so the host's running-guest cap is counted over all of them.
func TestEngineProjectIsTheProvidersOnARemoteDriver(t *testing.T) {
	scope, err := remotePool("prov_0123456789abcdef")
	if err != nil || scope != "prov-0123456789abcdef" {
		t.Fatalf("remotePool(prov_…) = %q, %v, want prov-0123456789abcdef", scope, err)
	}
	if _, _, err := openDriver(settings{name: "boxd"}, "Not A Project!", nil, nil); err == nil {
		t.Fatal("openDriver accepted an ID outside disco-vm's scope rule")
	}
	isolateStateRoot(t)
	remote := openRuntime(t, boxdSettings)
	if remote.engine.Pool != "prov-test" {
		t.Fatalf("boxd engine scope = %q, want the provider's", remote.engine.Pool)
	}
	local := openRuntime(t, fakeConfig(t))
	if _, scope, err := openDriver(fakeConfig(t), "Not A Project!", nil, nil); err != nil || scope != localPool || local.engine.Pool != localPool {
		t.Fatalf("a local driver's scope = %q, %v (engine %q), want %q for every provider", scope, err, local.engine.Pool, localPool)
	}
}

// Only a service that cannot be reached is waited on; a credential the driver
// is missing or refused is an error the pool shows.
func TestUnreachableIsATransportFailureOnly(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{fmt.Errorf("boxd: %w", context.DeadlineExceeded), true},
		{fmt.Errorf("boxd: api: %w", grpcstatus.Error(codes.Unavailable, "no route")), true},
		{fmt.Errorf("boxd: api: %w", grpcstatus.Error(codes.Unauthenticated, "bad key")), false},
		{errors.New("boxd: no credentials: set BOXD_API_KEY"), false},
		{fmt.Errorf("archil: list sandboxes: %w", machine.ErrUnavailable), true},
		{fmt.Errorf("archil: %w", &url.Error{Op: "Get", URL: "https://archil/api", Err: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "archil", IsNotFound: true}}}), false},
		{fmt.Errorf("archil: %w", &url.Error{Op: "Get", URL: "https://archil/api", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}), false},
	} {
		if got := unreachable(tc.err); got != tc.want {
			t.Errorf("unreachable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// archil's REST API not serving for now (a 502, 503 or 504 from Archil or its
// gateway), or not answering at all, is waited on; any other answer, a 500
// or a 429 included, is Archil's and the pool shows it.
func TestArchilsUnavailableAnswersAreUnreachable(t *testing.T) {
	isolateStateRoot(t)
	for _, tc := range []struct {
		status int
		want   bool
	}{
		{http.StatusBadGateway, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusGatewayTimeout, true},
		{http.StatusInternalServerError, false},
		{http.StatusTooManyRequests, false},
		{http.StatusUnauthorized, false},
		{0, true}, // the service gone: its connection refused
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, `{"success":false,"error":"down"}`)
		}))
		if tc.status == 0 {
			srv.Close()
		}
		config, err := json.Marshal(map[string]string{"baseUrl": srv.URL, "region": "aws-us-east-1"})
		if err != nil {
			t.Fatal(err)
		}
		r := openRuntime(t, settings{name: "archil", driverConfig: config, key: "key-k"})
		_, err = r.engine.List(t.Context())
		if err == nil || errors.Is(notReachable(err), sandbox.ErrPoolNotReachable) != tc.want {
			t.Errorf("archil answering %d: %v, want not reachable %v", tc.status, err, tc.want)
		}
		srv.Close()
	}
}

// The provider the server's factory builds for a local driver refuses a
// console, as a host pool agent has no host to open one on.
func TestFactoryProviderOnALocalDriverRefusesAConsole(t *testing.T) {
	isolateStateRoot(t)
	built, err := FactoryWithPoolManager("fake", nil, nil, nil, nil, func() sandbox.EndpointPolicy { return sandbox.EndpointPolicy{} })(context.Background(), fakeInstance(t))
	if err != nil {
		t.Fatalf("factory error = %v", err)
	}
	t.Cleanup(func() { _ = built.Close() })
	provider, ok := built.(sandbox.PoolRuntime)
	if !ok {
		t.Fatalf("factory built %T, which is no sandbox.PoolRuntime", built)
	}
	instance := fakeInstance(t)
	if _, err := provider.OpenConsole(context.Background(), instance, &model.Pool{ID: "pool-7"}, sandbox.ConsoleOptions{}); !errors.Is(err, sandbox.ErrPoolConsoleUnsupported) {
		t.Fatalf("OpenConsole() error = %v, want ErrPoolConsoleUnsupported", err)
	}
	if err := provider.RemovePool(context.Background(), nil, nil, instance, &model.Pool{ID: "pool-7"}); err != nil {
		t.Fatalf("RemovePool() of a pool with nothing staged = %v", err)
	}
}

// readToEnd reads a console until its shell ends, as the server's console
// handler does before it asks for the exit code. A guest process hands its
// output over an unbuffered pipe and records its exit only once all of it is
// read, so a reader that stopped at the first match and then waited would
// hang whenever the shell's last output came in a later write.
func readToEnd(t *testing.T, r io.Reader) string {
	t.Helper()
	read := make(chan string, 1)
	go func() {
		text, _ := io.ReadAll(r)
		read <- string(text)
	}()
	select {
	case text := <-read:
		return text
	case <-time.After(30 * time.Second):
		t.Fatal("console did not end")
		return ""
	}
}

// A held driver is told by what disco-vm reports, never by its name (ADR
// 26-11-11-963 §1), and only its pool machine is fenced (§6).
func TestHeldIsWhatTheDriverReports(t *testing.T) {
	for name, tc := range map[string]struct {
		caps machine.Capabilities
		held bool
	}{
		"libkrun":  {machine.Capabilities{Ports: true, Keys: machine.KeyCapabilities{Mode: machine.KeysNone}}, true},
		"boxd":     {machine.Capabilities{Bare: machine.BareStrip, Networks: true, Keys: machine.KeyCapabilities{Mode: machine.KeysIssue}}, false},
		"fake":     {machine.Capabilities{Ports: true, Keys: machine.KeyCapabilities{Mode: machine.KeysIssue}}, false},
		"no ports": {machine.Capabilities{Keys: machine.KeyCapabilities{Mode: machine.KeysNone}}, false},
	} {
		if got := held(tc.caps); got != tc.held {
			t.Errorf("%s: held is %v, want %v", name, got, tc.held)
		}
	}
}
