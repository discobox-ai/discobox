package execs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/nestedbridge"
	"github.com/discobox-ai/discobox/sandbox-agent/runuser"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
	"github.com/discobox-ai/x/shorttmp"
)

func TestManagerMergesConfigEnvWithRequestOverrides(t *testing.T) {
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         map[string]string{"BASE": "sandbox", "OVERRIDE": "sandbox"},
		Units:       runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	if _, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"echo", "ok"},
		Env:     map[string]string{"OVERRIDE": "exec", "LOCAL": "exec"},
	}); err != nil {
		t.Fatalf("create exec: %v", err)
	}

	env := runner.envs[0]
	if env["BASE"] != "sandbox" || env["OVERRIDE"] != "exec" || env["LOCAL"] != "exec" {
		t.Fatalf("env = %#v, want config env with request override", env)
	}
	if env["TERM"] != defaultTerm {
		t.Fatalf("TERM = %q, want %q", env["TERM"], defaultTerm)
	}
}

// pool-agent cannot know a sandbox's own directly-connected networks (Docker
// allocates them), so it leaves sandboxconfig.LocalSubnetsToken in NO_PROXY
// for sandbox-agent to resolve. Every exec must see the real list, not the
// literal placeholder, and resolved fresh -- not once at manager construction
// -- since the nested-Docker bridge and any user-created networks only appear
// after the sandbox has booted.
func TestManagerResolvesLocalSubnetsTokenPerExec(t *testing.T) {
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         map[string]string{"NO_PROXY": "127.0.0.1,localhost,::1," + sandboxconfig.LocalSubnetsToken},
		Units:       runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	if _, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"echo", "ok"}}); err != nil {
		t.Fatalf("create exec: %v", err)
	}

	noProxy := runner.envs[0]["NO_PROXY"]
	if strings.Contains(noProxy, sandboxconfig.LocalSubnetsToken) {
		t.Fatalf("token left unresolved: %q", noProxy)
	}
	if !strings.Contains(noProxy, "127.0.0.1") {
		t.Fatalf("literal exemptions were lost: %q", noProxy)
	}
	for _, cidr := range nestedbridge.LocalSubnets() {
		if !strings.Contains(noProxy, cidr) {
			t.Fatalf("local subnet %s missing from %q", cidr, noProxy)
		}
	}
}

func TestManagerPreservesExecTermOverrides(t *testing.T) {
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         map[string]string{"TERM": "screen-256color"},
		Units:       runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	if _, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"echo", "ok"},
		Env:     map[string]string{"TERM": "vt100"},
	}); err != nil {
		t.Fatalf("create exec: %v", err)
	}

	if got := runner.envs[0]["TERM"]; got != "vt100" {
		t.Fatalf("TERM = %q, want exec override", got)
	}
}

// A create that named a directory inside the source starts execs there, and
// the source root — where its declarations are read — stays the source's own
// directory (ADR 26-10-15-664 §3). A start directory the checkout does not
// hold falls back to the source root rather than failing every exec. Without
// one the two are the same.
func TestManagerStartsInTheSourcesStartDirectory(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	uid, gid := int64(1000), int64(1001)
	user := &User{Name: "darren", UID: &uid, GID: &gid, HomeDirectory: "/home/darren"}
	root := filepath.ToSlash(t.TempDir())
	start := root + "/cmd/tool"
	if err := os.MkdirAll(start, 0o755); err != nil {
		t.Fatal(err)
	}
	newManager := func(defaultWorkdir, sourceRoot string) *Manager {
		t.Helper()
		manager, err := NewManagerWithConfig(ManagerConfig{
			WorkingRoot:    "/workspace",
			DefaultWorkdir: defaultWorkdir,
			SourceRoot:     sourceRoot,
			DefaultUser:    user,
			RuntimeDir:     t.TempDir(),
			Env:            testEffectiveEnv(),
			Units:          &fakeUnitManager{},
		})
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}
		return manager
	}

	manager := newManager(start, root)
	if got, err := manager.DefaultWorkdir(); err != nil || got != start {
		t.Fatalf("default workdir = %q, %v; want the start directory", got, err)
	}
	if got, err := manager.SourceRoot(); err != nil || got != root {
		t.Fatalf("source root = %q, %v; want the source's directory", got, err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"pwd"}})
	if err != nil || created.Workdir != start {
		t.Fatalf("exec workdir = %q, %v; want the start directory", created.Workdir, err)
	}

	missing := newManager(root+"/gone", root)
	if got, err := missing.DefaultWorkdir(); err != nil || got != root {
		t.Fatalf("default workdir with the start directory gone = %q, %v; want the source root", got, err)
	}

	plain := newManager(root, "")
	if got, err := plain.SourceRoot(); err != nil || got != root {
		t.Fatalf("source root with no start directory = %q, %v; want the default", got, err)
	}
}

func TestManagerDefaultsExecFromSandboxConfig(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	runner := &fakeUnitManager{}
	uid := int64(1000)
	gid := int64(1001)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot:    "/workspace",
		DefaultWorkdir: "project",
		DefaultUser: &User{
			Name:          "darren",
			UID:           &uid,
			GID:           &gid,
			HomeDirectory: "/home/darren",
		},
		RuntimeDir: t.TempDir(),
		Env:        testEffectiveEnv(),
		Units:      runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"pwd"},
	})
	if err != nil {
		t.Fatalf("create exec: %v", err)
	}

	// A workdir is a guest path, so it stays slash-separated on every host.
	const wantWorkdir = "/workspace/project"
	if created.Workdir != wantWorkdir {
		t.Fatalf("workdir = %q, want %q", created.Workdir, wantWorkdir)
	}
	if created.User == nil || created.User.Name != "darren" || created.User.UID == nil || *created.User.UID != uid || created.User.GID == nil || *created.User.GID != gid {
		t.Fatalf("user = %#v, want sandbox default user", created.User)
	}
	if runner.starts[0].Workdir != wantWorkdir {
		t.Fatalf("start workdir = %q, want %q", runner.starts[0].Workdir, wantWorkdir)
	}
	if runner.starts[0].User == nil || runner.starts[0].User.Name != "darren" {
		t.Fatalf("start user = %#v, want darren", runner.starts[0].User)
	}
	if runner.envs[0]["HOME"] != "/home/darren" || runner.envs[0]["USER"] != "darren" || runner.envs[0]["LOGNAME"] != "darren" {
		t.Fatalf("start env = %#v, want default user env", runner.envs[0])
	}
	if runner.envs[0]["NPM_CONFIG_PREFIX"] != "/home/darren/.npm-global" {
		t.Fatalf("NPM_CONFIG_PREFIX = %q, want user prefix", runner.envs[0]["NPM_CONFIG_PREFIX"])
	}
	// The guest image declares PATH as one colon-separated string, so the
	// separator here is the guest's, not the host's os.PathListSeparator.
	if got := runner.envs[0]["PATH"]; !strings.HasPrefix(got, "/home/darren/.npm-global/bin:") {
		t.Fatalf("PATH = %q, want npm prefix bin first", got)
	}
	if strings.Contains(runner.envs[0]["PATH"], "/root/") {
		t.Fatalf("PATH = %q, should not include root home paths", runner.envs[0]["PATH"])
	}
}

func TestManagerPreservesExecNPMAndPathOverrides(t *testing.T) {
	// The default user names no gid, so resolution completes it from the
	// account database -- the fixture's, where dev is uid 1000 with gid 2000,
	// never the machine's own. That is /etc/passwd in the guest; on Windows the
	// same lookup goes to the account SIDs, where dev with uid 1000 is nobody.
	// A darwin or Windows sandbox has one account and no uid to name.
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedDatabase())
	runner := &fakeUnitManager{}
	uid := int64(1000)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		DefaultUser: &User{
			Name:          "dev",
			UID:           &uid,
			HomeDirectory: "/home/dev",
		},
		RuntimeDir: t.TempDir(),
		Env: map[string]string{
			"NPM_CONFIG_PREFIX": "/custom/npm",
			"PATH":              "/custom/bin",
		},
		Units: runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	if _, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"echo", "ok"},
	}); err != nil {
		t.Fatalf("create exec: %v", err)
	}

	if got := runner.envs[0]["NPM_CONFIG_PREFIX"]; got != "/custom/npm" {
		t.Fatalf("NPM_CONFIG_PREFIX = %q, want override", got)
	}
	if got := runner.envs[0]["PATH"]; got != "/custom/bin" {
		t.Fatalf("PATH = %q, want override", got)
	}
}

// testEffectiveEnv mirrors what pool-agent's sandboxconfig.Effective call
// already produces before sandbox-agent ever sees it: image env defaults
// merged in with %HOME% expanded against the resolved sandbox user.
func testEffectiveEnv() map[string]string {
	return map[string]string{
		"NPM_CONFIG_PREFIX": "/home/darren/.npm-global",
		"PATH":              "/home/darren/.npm-global/bin:/home/darren/.cargo/bin:/home/darren/go/bin:/home/darren/.nix-profile/bin:/home/darren/.local/bin:/nix/var/nix/profiles/default/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
}

func TestManagerExecRequestOverridesDefaultUserAndWorkdir(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedDatabase())
	runner := &fakeUnitManager{}
	defaultUID := int64(1000)
	requestUID := int64(2000)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot:    "/workspace",
		DefaultWorkdir: "project",
		DefaultUser: &User{
			Name: "darren",
			UID:  &defaultUID,
		},
		RuntimeDir: t.TempDir(),
		Units:      runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"pwd"},
		Workdir: "/tmp",
		User: &User{
			Name:          "override",
			UID:           &requestUID,
			GID:           &requestUID,
			HomeDirectory: "/home/override",
		},
	})
	if err != nil {
		t.Fatalf("create exec: %v", err)
	}

	if created.Workdir != "/tmp" {
		t.Fatalf("workdir = %q, want /tmp", created.Workdir)
	}
	if created.User == nil || created.User.Name != "override" || created.User.UID == nil || *created.User.UID != requestUID {
		t.Fatalf("user = %#v, want override user", created.User)
	}
}

func TestManagerAllowsAbsoluteWorkdirOutsideWorkingRoot(t *testing.T) {
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"pwd"},
		Workdir: "/tmp/../etc",
	})
	if err != nil {
		t.Fatalf("create exec: %v", err)
	}

	if created.Workdir != "/etc" {
		t.Fatalf("workdir = %q, want /etc", created.Workdir)
	}
	if runner.starts[0].Workdir != "/etc" {
		t.Fatalf("start workdir = %q, want /etc", runner.starts[0].Workdir)
	}
}

func TestManagerResolvesRelativeWorkdirFromWorkingRoot(t *testing.T) {
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"pwd"},
		Workdir: "project",
	})
	if err != nil {
		t.Fatalf("create exec: %v", err)
	}

	const want = "/workspace/project"
	if created.Workdir != want {
		t.Fatalf("workdir = %q, want %q", created.Workdir, want)
	}
}

func TestManagerRelativeWorkdirCanCleanOutsideWorkingRoot(t *testing.T) {
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"pwd"},
		Workdir: "../etc",
	})
	if err != nil {
		t.Fatalf("create exec: %v", err)
	}

	if created.Workdir != "/etc" {
		t.Fatalf("workdir = %q, want /etc", created.Workdir)
	}
}

type fakeUnitManager struct {
	starts []StartRequest
	// envs is each start's environment, as its shim would read it: from the
	// exec's runtime record when the start was asked for.
	envs []map[string]string
	// changes, when set, is what Watch hands out, so a test can deliver a unit
	// change the way systemd would.
	changes chan string
}

func (m *fakeUnitManager) Start(_ context.Context, req StartRequest) (StartResult, error) {
	m.starts = append(m.starts, req)
	record, _ := readRuntime(req.RuntimePath)
	m.envs = append(m.envs, record.Env)
	return StartResult{Unit: req.Unit, PID: 1234}, nil
}

func (m *fakeUnitManager) Stop(context.Context, string) error {
	return nil
}

// recordingAudit is an in-memory AuditRecorder that persists exec records like
// the SQLite store, for testing metadata durability/hydration.
type recordingAudit struct {
	records map[string]Exec
	// observed counts status writes per exec, so a test can tell whether one
	// landed after a deletion.
	observed map[string]int
	// deleteErr, when set, is what DeleteExecRecord fails with.
	deleteErr error
}

func newRecordingAudit() *recordingAudit {
	return &recordingAudit{records: map[string]Exec{}, observed: map[string]int{}}
}

func (a *recordingAudit) RecordExecEvent(context.Context, string, execcaller.Caller, string, string, map[string]any) error {
	return nil
}
func (a *recordingAudit) ObserveExec(_ context.Context, exec Exec) error {
	a.observed[exec.ID]++
	return nil
}
func (a *recordingAudit) SaveExecRecord(_ context.Context, exec Exec) error {
	if _, ok := a.records[exec.ID]; ok {
		return nil // immutable
	}
	a.records[exec.ID] = cloneExec(exec)
	return nil
}
func (a *recordingAudit) DeleteExecEventsBefore(context.Context, time.Time) error {
	return nil
}

func (a *recordingAudit) DeleteExecRecord(_ context.Context, id string) error {
	if a.deleteErr != nil {
		return a.deleteErr
	}
	delete(a.records, id)
	return nil
}
func (a *recordingAudit) LoadExecRecords(context.Context) ([]Exec, error) {
	out := make([]Exec, 0, len(a.records))
	for _, e := range a.records {
		out = append(out, cloneExec(e))
	}
	return out, nil
}

func (a *recordingAudit) LoadExecRecord(_ context.Context, id string) (Exec, bool, error) {
	e, ok := a.records[id]
	return cloneExec(e), ok, nil
}

// A shim runtime write drops the metadata field; the durable record must still
// restore harnessId/primary on read so the exec keeps its identity.
func TestManagerHydratesMetadataAfterRuntimeClobber(t *testing.T) {
	audit := newRecordingAudit()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &fakeUnitManager{},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command:  []string{"codex"},
		Metadata: map[string]string{"harnessId": "codex", "primary": "true"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Simulate the shim overwriting the runtime file without metadata.
	clobbered := created
	clobbered.Metadata = nil
	if err := writeRuntime(created.RuntimePath, clobbered); err != nil {
		t.Fatalf("clobber runtime: %v", err)
	}

	got, ok := manager.Get(context.Background(), created.ID)
	if !ok {
		t.Fatalf("exec not found after clobber")
	}
	if got.Metadata["harnessId"] != "codex" || got.Metadata["primary"] != "true" {
		t.Fatalf("metadata not restored from record: %#v", got.Metadata)
	}
	// And it is still enumerated with its metadata via List.
	found := false
	for _, e := range manager.List(context.Background()) {
		if e.ID == created.ID && e.Metadata["harnessId"] == "codex" {
			found = true
		}
	}
	if !found {
		t.Fatalf("clobbered exec missing metadata in List")
	}
}

// A durable record does not contain manager-local runtime paths. If the tmpfs
// runtime file disappears, reads must restore those paths and reconcile stale
// active state instead of returning an attachable-looking exec with no socket.
func TestManagerReconcilesDurableRecordWithoutRuntimeFile(t *testing.T) {
	audit := newRecordingAudit()
	runtimeDir := t.TempDir()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  runtimeDir,
		Units:       &fakeUnitManager{},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command:  []string{"claude"},
		Metadata: map[string]string{"harnessId": "claude-code", "primary": "true"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := os.Remove(created.RuntimePath); err != nil {
		t.Fatalf("remove runtime: %v", err)
	}
	// Match the SQLite durable record, which deliberately excludes local paths.
	record := audit.records[created.ID]
	record.RuntimePath = ""
	record.SocketPath = ""
	audit.records[created.ID] = record

	listed := manager.List(context.Background())
	if len(listed) != 1 || listed[0].SocketPath == "" || listed[0].Status != StatusLost {
		t.Fatalf("listed execs = %#v", listed)
	}
	if listed[0].CurrentBoot {
		t.Fatal("a record with no runtime file was listed as of the current boot")
	}
	if again := manager.List(context.Background()); len(again) != 1 || !again[0].CurrentBoot {
		t.Fatalf("a record whose runtime file the listing wrote = %#v, want of the current boot", again)
	}
	// List persists the reconciled status back to the derived runtime path;
	// remove it again to exercise Get's durable-record fallback independently.
	if err := os.Remove(created.RuntimePath); err != nil {
		t.Fatalf("remove reconciled runtime: %v", err)
	}
	got, ok := manager.Get(context.Background(), created.ID)
	if !ok {
		t.Fatal("durable exec not found")
	}
	if got.RuntimePath != filepath.Join(runtimeDir, safeName(created.ID)+".json") {
		t.Fatalf("runtime path = %q", got.RuntimePath)
	}
	if got.SocketPath != filepath.Join(runtimeDir, safeName(created.ID)+".sock") {
		t.Fatalf("socket path = %q", got.SocketPath)
	}
	if got.Status != StatusLost {
		t.Fatalf("status = %q, want lost", got.Status)
	}
	if got.CurrentBoot {
		t.Fatal("a record read from the durable store alone is of the current boot")
	}
	if got, ok := manager.Get(context.Background(), created.ID); !ok || !got.CurrentBoot {
		t.Fatalf("a record read from its runtime file = %#v, want of the current boot", got)
	}
}

// Attaching an exec whose command ended and whose shim is gone must fail fast
// with ErrSessionGone rather than burning the dial timeout and reporting a bare
// socket ENOENT, which says nothing about what happened to the command.
func TestManagerAttachEndedExecWithoutShim(t *testing.T) {
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &fakeUnitManager{},
		Audit:       newRecordingAudit(),
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	exited := created
	exited.Status = StatusExited
	code := int64(0)
	exited.ExitCode = &code
	if err := writeRuntime(created.RuntimePath, exited); err != nil {
		t.Fatalf("write runtime: %v", err)
	}

	err = manager.Attach(context.Background(), testCaller, nil, nil, created.ID, true, func() {})
	if !errors.Is(err, ErrSessionGone) {
		t.Fatalf("attach ended exec err = %v, want ErrSessionGone", err)
	}
	if _, err := manager.ConnectOneShot(context.Background(), testCaller, created.ID); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("one-shot attach ended exec err = %v, want ErrSessionGone", err)
	}

	// A live shim socket still means replayable output, so the attach proceeds.
	socket, err := os.Create(exited.SocketPath)
	if err != nil {
		t.Fatalf("create socket: %v", err)
	}
	_ = socket.Close()
	if err := checkAttachable(exited); err != nil {
		t.Fatalf("attach with shim socket present err = %v, want nil", err)
	}
}

// Status reports what systemd actually reports for a unit it has never heard
// of: no error, an unloaded and inactive unit. A transient exec unit lost to a
// sandbox reboot reads exactly like this, and so does a unit that was collected
// as it died. A *failure to ask* is a different thing entirely — it leaves an
// exec's status alone rather than demoting it — so a fake must not spell an
// absent unit as an error.
func (m *fakeUnitManager) Status(_ context.Context, unit string) (UnitStatus, error) {
	return UnitStatus{Unit: unitBaseName(unit), Loaded: false, Status: StatusExited}, nil
}

// A never-started exec whose unit vanished (the sandbox rebooted before its
// command launched) must reconcile to lost. systemd reports the missing unit
// without error, so nothing else demotes it, and a primary terminal left at
// starting forever makes EnsurePrimary skip the relaunch while every attach
// dials a socket that will never exist.
func TestManagerReconcilesNeverStartedExecWithVanishedUnit(t *testing.T) {
	audit := newRecordingAudit()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &fakeUnitManager{},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command:  []string{"claude", "--continue"},
		TTY:      true,
		Metadata: map[string]string{"primary": "true"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Status != StatusStarting || created.StartedAt != nil {
		t.Fatalf("created exec = %#v, want starting and unstarted", created)
	}
	// The reboot: the tmpfs runtime file is gone, only the durable record is left.
	if err := os.Remove(created.RuntimePath); err != nil {
		t.Fatalf("remove runtime: %v", err)
	}

	got, ok := manager.Get(context.Background(), created.ID)
	if !ok {
		t.Fatal("durable exec not found")
	}
	if got.Status != StatusLost {
		t.Fatalf("status = %q, want lost", got.Status)
	}
	// The status must stay put once the runtime file has been rewritten, so a
	// later read cannot report the unknown unit's "inactive" as a clean exit.
	again, ok := manager.Get(context.Background(), created.ID)
	if !ok || again.Status != StatusLost {
		t.Fatalf("second read status = %q (found %v), want lost", again.Status, ok)
	}
	// Lost is terminal, so an attach says the session is gone instead of dialing
	// a socket that will never appear.
	if err := manager.Attach(context.Background(), testCaller, nil, nil, created.ID, true, func() {}); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("attach err = %v, want ErrSessionGone", err)
	}
}

// A created-but-not-yet-launched exec has no unit for a moment, and must not be
// declared lost while its runtime file says it is still on its way up.
func TestManagerKeepsUnlaunchedExecStartingWhileRuntimePresent(t *testing.T) {
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &fakeUnitManager{},
		Audit:       newRecordingAudit(),
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, ok := manager.Get(context.Background(), created.ID)
	if !ok || got.Status != StatusStarting {
		t.Fatalf("status = %q (found %v), want starting", got.Status, ok)
	}
}

func (m *fakeUnitManager) List(context.Context) ([]UnitStatus, error) {
	return nil, nil
}

func (m *fakeUnitManager) Keep(context.Context, KeepRequest) error       { return nil }
func (m *fakeUnitManager) Adopt(context.Context, AdoptRequest) error     { return nil }
func (m *fakeUnitManager) Release(context.Context, string) error         { return nil }
func (m *fakeUnitManager) Contain(context.Context, ContainRequest) error { return nil }

func (m *fakeUnitManager) Watch(ctx context.Context) (<-chan string, error) {
	if m.changes != nil {
		return m.changes, nil
	}
	ch := make(chan string)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

// The sandbox manifest is the sole authority for group membership; a request
// chooses only identity. Naming a user therefore must not strip the sandbox's
// declared groups -- `exec --user dev` used to run with an empty supplementary
// set while the identical default-user exec kept "docker".
func TestManagerKeepsManifestGroupsForAnExplicitlyNamedUser(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedDatabase())
	uid := int64(1000)
	gid := int64(1000)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         testEffectiveEnv(),
		Units:       &fakeUnitManager{},
		DefaultUser: &User{
			Name:             "dev",
			UID:              &uid,
			GID:              &gid,
			AdditionalGroups: []string{"docker"},
		},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	root := int64(0)
	for name, req := range map[string]CreateRequest{
		"same user by name": {Command: []string{"pwd"}, User: &User{Name: "dev"}},
		"another user":      {Command: []string{"pwd"}, User: &User{UID: &root, GID: &root}},
		"no user":           {Command: []string{"pwd"}},
		// A request carrying only groups names no one to run as, so it still
		// falls back to the manifest's identity -- and to its groups, since it
		// asked for none of its own.
		"no groups, no identity": {Command: []string{"pwd"}, User: &User{}},
	} {
		t.Run(name, func(t *testing.T) {
			created, err := manager.Create(context.Background(), testCaller, req)
			if err != nil {
				t.Fatalf("create exec: %v", err)
			}
			if created.User == nil {
				t.Fatal("exec ran with no user")
			}
			if got := created.User.AdditionalGroups; len(got) != 1 || got[0] != "docker" {
				t.Fatalf("additionalGroups = %v, want [docker] from the manifest", got)
			}
		})
	}
}

// Groups are all-or-nothing, never merged: a request naming any uses exactly
// those, so an exec can run with fewer groups than the sandbox declares. Merging
// would make the manifest a floor no caller could get under.
func TestManagerRequestGroupsReplaceTheManifests(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedDatabase())
	uid := int64(1000)
	gid := int64(1000)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         testEffectiveEnv(),
		Units:       &fakeUnitManager{},
		DefaultUser: &User{
			Name:             "dev",
			UID:              &uid,
			GID:              &gid,
			AdditionalGroups: []string{"docker", "video"},
		},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	for name, req := range map[string]CreateRequest{
		"with an identity": {Command: []string{"pwd"}, User: &User{Name: "dev", AdditionalGroups: []string{"audio", "997"}}},
		// "the usual user, plus these groups": emptyUser ignores groups, so the
		// identity falls back to the manifest's while the groups do not.
		"groups only": {Command: []string{"pwd"}, User: &User{AdditionalGroups: []string{"audio", "997"}}},
	} {
		t.Run(name, func(t *testing.T) {
			created, err := manager.Create(context.Background(), testCaller, req)
			if err != nil {
				t.Fatalf("create exec: %v", err)
			}
			if created.User == nil {
				t.Fatal("exec ran with no user")
			}
			got := created.User.AdditionalGroups
			if len(got) != 2 || got[0] != "audio" || got[1] != "997" {
				t.Fatalf("additionalGroups = %v, want [audio 997] from the request", got)
			}
		})
	}
}

// A sandbox whose manifest names no user runs as the image's own account, and
// a plain exec expresses that by carrying no user at all: the launch path sets
// no Credential and the child inherits (ADR 0025 §5). A request that names
// groups is the exception. Those groups still have to be honored -- a request
// naming any runs with exactly those, which is how an exec runs with *fewer*
// groups than the sandbox (§2) -- and honoring them means a Credential, which
// cannot carry groups without ids. Dropping them instead fails open, granting
// the ambient set the caller explicitly asked to narrow.
func TestManagerRequestGroupsSurviveAManifestWithNoUser(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedDatabase())
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         testEffectiveEnv(),
		Units:       &fakeUnitManager{},
		// No DefaultUser: the manifest named nobody.
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	t.Run("a request naming groups keeps them", func(t *testing.T) {
		created, err := manager.Create(context.Background(), testCaller, CreateRequest{
			Command: []string{"pwd"},
			User:    &User{AdditionalGroups: []string{"docker"}},
		})
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		if created.User == nil {
			t.Fatal("exec ran with no user, discarding the groups the request named")
		}
		if got := created.User.AdditionalGroups; len(got) != 1 || got[0] != "docker" {
			t.Fatalf("additionalGroups = %v, want [docker] from the request", got)
		}
		// The ids are the image's own, since that is what the exec would have
		// inherited had it named no groups. They come from the fixture rather
		// than from os.Getuid: asserting a resolver against the same call it
		// makes cannot fail, and cannot tell a uid from a gid on the usual
		// developer account where the two are equal.
		if got := uidOf(created.User); got != 1500 {
			t.Fatalf("uid = %d, want the image's own 1500", got)
		}
		if got := gidOf(created.User); got != 1600 {
			t.Fatalf("gid = %d, want the image's own 1600", got)
		}
	})

	t.Run("a request naming nothing still inherits", func(t *testing.T) {
		created, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"pwd"}})
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		if created.User != nil {
			t.Fatalf("user = %#v, want none: nothing was asked for, so the exec inherits", created.User)
		}
	})
}

// A request naming only a primary group means "the usual user, but with this
// primary group", the same way a request naming only supplementary groups means
// "the usual user, plus these". emptyUser ignores Group for exactly the reason
// it ignores AdditionalGroups -- a request carrying only a group still names no
// one to run as -- so the group has to be read off the request before the
// identity fallback and applied after it. Otherwise the fallback discards it
// silently, and the exec keeps the manifest user's own primary group instead of
// the one that was asked for: more access than was requested, in the direction
// nobody notices.
func TestManagerRequestPrimaryGroupSurvivesTheIdentityFallback(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedDatabase())
	uid := int64(1000)
	gid := int64(2000)

	newManager := func(t *testing.T, defaultUser *User) *Manager {
		t.Helper()
		manager, err := NewManagerWithConfig(ManagerConfig{
			WorkingRoot: "/workspace",
			RuntimeDir:  t.TempDir(),
			Env:         testEffectiveEnv(),
			Units:       &fakeUnitManager{},
			DefaultUser: defaultUser,
		})
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}
		return manager
	}

	// docker is gid 997 in the fixed group database and the manifest user's own
	// primary group is 2000, so the requested group and the inherited one are
	// never confusable -- and neither is confusable with the uid, which is 1000.
	const dockerGID = int64(997)

	t.Run("group only keeps the manifest identity", func(t *testing.T) {
		manager := newManager(t, &User{Name: "dev", UID: &uid, GID: &gid})
		created, err := manager.Create(context.Background(), testCaller, CreateRequest{
			Command: []string{"pwd"},
			User:    &User{GroupName: "docker"},
		})
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		if created.User == nil {
			t.Fatal("exec ran with no user")
		}
		if got := gidOf(created.User); got != dockerGID {
			t.Fatalf("gid = %d, want %d (docker) from the request, not the manifest user's own", got, dockerGID)
		}
		// Only the primary group was chosen; the identity is still the
		// manifest's, since the request named no one to run as.
		if created.User.Name != "dev" || created.User.UID == nil || *created.User.UID != uid {
			t.Fatalf("identity = %+v, want the manifest's dev/%d", created.User, uid)
		}
	})

	// The shape the CLI actually produces: `--group docker,video` with no
	// `--user` sends the first group as a name and the rest as supplementary
	// (applySandboxExecGroups). Honoring the supplementary list while dropping
	// the primary would satisfy half the request and report success.
	t.Run("primary and supplementary groups arrive together", func(t *testing.T) {
		manager := newManager(t, &User{Name: "dev", UID: &uid, GID: &gid})
		created, err := manager.Create(context.Background(), testCaller, CreateRequest{
			Command: []string{"pwd"},
			User:    &User{GroupName: "docker", AdditionalGroups: []string{"video"}},
		})
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		if got := gidOf(created.User); got != dockerGID {
			t.Fatalf("gid = %d, want %d (docker) as the primary group", got, dockerGID)
		}
		if got := created.User.AdditionalGroups; len(got) != 1 || got[0] != "video" {
			t.Fatalf("additionalGroups = %v, want [video]", got)
		}
	})

	t.Run("group only survives a manifest with no user", func(t *testing.T) {
		manager := newManager(t, nil)
		created, err := manager.Create(context.Background(), testCaller, CreateRequest{
			Command: []string{"pwd"},
			User:    &User{GroupName: "docker"},
		})
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		if created.User == nil {
			t.Fatal("exec ran with no user, discarding the group the request named")
		}
		if got := gidOf(created.User); got != dockerGID {
			t.Fatalf("gid = %d, want %d (docker) from the request", got, dockerGID)
		}
		// As with groups, the uid is the image's own: a credential cannot carry
		// a group without one, and that is the id the exec would have inherited
		// anyway.
		if got := uidOf(created.User); got != 1500 {
			t.Fatalf("uid = %d, want the image's own 1500", got)
		}
	})

	t.Run("gid and group together stay mutually exclusive", func(t *testing.T) {
		manager := newManager(t, &User{Name: "dev", UID: &uid, GID: &gid})
		root := int64(0)
		// A request that names its own identity is not a fallback case, so the
		// hoisted group must not quietly overwrite the gid it also named. Two
		// answers to one question is a malformed request, and stays an error.
		if _, err := manager.Create(context.Background(), testCaller, CreateRequest{
			Command: []string{"pwd"},
			User:    &User{UID: &uid, GID: &root, GroupName: "docker"},
		}); err == nil {
			t.Fatal("a request naming both gid and group was accepted; it must stay mutually exclusive")
		}
	})
}

// TestManagerExpandsTildeWorkdirAgainstUserHome covers the workdir the SSH
// ingress asks for. SSH starts a session in the user's home directory and
// scp/sftp resolve relative paths there, so `~` must land on home rather than
// on the sandbox's default (the primary source directory) — writing uploads
// into the source tree is the bug this expansion exists to prevent.
func TestManagerExpandsTildeWorkdirAgainstUserHome(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	for _, tc := range []struct {
		name    string
		workdir string
		want    string
	}{
		{name: "bare tilde", workdir: "~", want: "/home/darren"},
		{name: "tilde subdirectory", workdir: "~/uploads", want: "/home/darren/uploads"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeUnitManager{}
			uid := int64(1000)
			gid := int64(1000)
			// UID and GID are given rather than left to resolution: without
			// them the manager falls through to the host's passwd database and
			// the test only passes on a machine that happens to have an account
			// named darren. Every other test in this file names them too.
			manager, err := NewManagerWithConfig(ManagerConfig{
				WorkingRoot:    "/workspace",
				DefaultWorkdir: "project",
				DefaultUser: &User{
					Name:          "darren",
					UID:           &uid,
					GID:           &gid,
					HomeDirectory: "/home/darren",
				},
				RuntimeDir: t.TempDir(),
				Units:      runner,
			})
			if err != nil {
				t.Fatalf("new manager: %v", err)
			}

			created, err := manager.Create(context.Background(), testCaller, CreateRequest{
				Command: []string{"pwd"},
				Workdir: tc.workdir,
			})
			if err != nil {
				t.Fatalf("create exec: %v", err)
			}
			if created.Workdir != tc.want {
				t.Fatalf("workdir = %q, want %q", created.Workdir, tc.want)
			}
			if runner.starts[0].Workdir != tc.want {
				t.Fatalf("start workdir = %q, want %q", runner.starts[0].Workdir, tc.want)
			}
		})
	}
}

// `~` resolves to a real home or fails; what it must never do is quietly
// become the source directory, which a caller would only discover when files
// landed in the wrong place.
//
// With nobody named the exec inherits this process's identity (ADR 0025 §5),
// and that identity's account has a home — so `~` is that home. It is the same
// value the env's HOME carries, because both come from the one resolution.
func TestManagerTildeWorkdirResolvesToTheRunningIdentitysHome(t *testing.T) {
	// "This process's identity" is a uid looked up in /etc/passwd, and Windows
	// reports no uid to look up — so there is no home for `~` to become.
	if runtime.GOOS == "windows" {
		t.Skip("the inherited identity's home comes from the guest's passwd database; the sandbox is Linux")
	}
	current, err := user.Current()
	if err != nil || strings.TrimSpace(current.HomeDir) == "" {
		t.Skip("this process has no resolvable home")
	}
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot:    "/workspace",
		DefaultWorkdir: "project",
		RuntimeDir:     t.TempDir(),
		Units:          runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	created, err := manager.Create(context.Background(), testCaller, CreateRequest{
		Command: []string{"pwd"},
		Workdir: "~",
	})
	if err != nil {
		t.Fatalf("create exec: %v", err)
	}
	if created.Workdir != current.HomeDir {
		t.Fatalf("workdir = %q, want this process's home %q", created.Workdir, current.HomeDir)
	}
	if created.Workdir == "/workspace/project" {
		t.Fatal("~ became the source directory, which is the substitution this must never make")
	}
}

// TestManagerLeavesNonTildeWorkdirsAlone keeps the expansion narrow: only a
// leading `~`/`~/` is special, and a relative path still joins the working
// root as before.
func TestManagerLeavesNonTildeWorkdirsAlone(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	runner := &fakeUnitManager{}
	uid := int64(1000)
	gid := int64(1000)
	// Named for the same reason as the tilde test above.
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		DefaultUser: &User{
			Name:          "darren",
			UID:           &uid,
			GID:           &gid,
			HomeDirectory: "/home/darren",
		},
		RuntimeDir: t.TempDir(),
		Units:      runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	for _, tc := range []struct{ workdir, want string }{
		{workdir: "sub", want: "/workspace/sub"},
		{workdir: "/etc", want: "/etc"},
		{workdir: "already~tilde", want: "/workspace/already~tilde"},
	} {
		created, err := manager.Create(context.Background(), testCaller, CreateRequest{
			Command: []string{"pwd"},
			Workdir: tc.workdir,
		})
		if err != nil {
			t.Fatalf("create exec %q: %v", tc.workdir, err)
		}
		if created.Workdir != tc.want {
			t.Fatalf("workdir for %q = %q, want %q", tc.workdir, created.Workdir, tc.want)
		}
	}
}

// TestHomeDirFallsBackToEnvHome covers a run user with no passwd entry (a bare
// UID) whose environment still names a home.
func TestHomeDirFallsBackToEnvHome(t *testing.T) {
	uid := int64(4242)
	got := HomeDir(&User{UID: &uid}, map[string]string{"HOME": "/home/from-env"})
	if got != "/home/from-env" {
		t.Fatalf("HomeDir = %q, want /home/from-env", got)
	}
	if got := HomeDir(nil, nil); got != "" {
		t.Fatalf("HomeDir with nothing to resolve = %q, want empty", got)
	}
}

// gidOf reports a resolved user's gid, or -1 when it has none, so a failing
// assertion prints the id rather than a pointer address.
func gidOf(user *User) int64 {
	if user == nil || user.GID == nil {
		return -1
	}
	return *user.GID
}

// uidOf reports a resolved user's uid, or -1 when it has none, so a failing
// assertion prints the id rather than a pointer address.
func uidOf(user *User) int64 {
	if user == nil || user.UID == nil {
		return -1
	}
	return *user.UID
}

// The pool agent cannot resolve the sandbox user's home when the request did
// not state one -- the account lives in the image -- so it forwards %HOME%
// unexpanded and the sandbox substitutes it, exactly as it does for
// %LOCAL_SUBNETS%. Expanding it outside against a blank would have produced
// real paths pointing at the wrong place (ADR 0033 §5).
func TestManagerExpandsDeferredHomeTokenInEnv(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedDatabase())
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         map[string]string{"CLAUDE_CONFIG_DIR": harness.HomeToken + "/.claude"},
		Units:       runner,
		DefaultUser: &User{Name: "dev"},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if _, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"pwd"}}); err != nil {
		t.Fatalf("create exec: %v", err)
	}
	if got := runner.envs[0]["CLAUDE_CONFIG_DIR"]; got != "/home/dev/.claude" {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want /home/dev/.claude", got)
	}
}

// With no home resolvable at all the token is left alone. A literal %HOME% is
// visibly wrong; "/.claude" is a real path that silently is not the one anyone
// meant.
func TestManagerLeavesTheHomeTokenWhenNoHomeIsKnown(t *testing.T) {
	skipWithoutPOSIXIDs(t)
	t.Cleanup(runuser.FixedEffectiveIDs(4242424, 4242424))
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Env:         map[string]string{"CLAUDE_CONFIG_DIR": harness.HomeToken + "/.claude"},
		Units:       runner,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if _, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"pwd"}}); err != nil {
		t.Fatalf("create exec: %v", err)
	}
	if got := runner.envs[0]["CLAUDE_CONFIG_DIR"]; got != harness.HomeToken+"/.claude" {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want the token left in place", got)
	}
}

func TestDescribeExecNamesTheCommandAskedForAndItsTitle(t *testing.T) {
	for name, tc := range map[string]struct {
		exec Exec
		want string
	}{
		"plain argv":              {Exec{Command: []string{"go", "test", "./..."}}, "go test ./..."},
		"quoted argument":         {Exec{Command: []string{"bash", "-lc", "echo hi; exit"}}, `bash -lc 'echo hi; exit'`},
		"terminal":                {Exec{Command: []string{"/bin/bash", "-l"}, StartupCommand: []string{"claude", "--resume"}, Title: "✳ Fix audit list"}, `claude --resume "✳ Fix audit list"`},
		"title only":              {Exec{Title: "vim"}, `"vim"`},
		"long title is truncated": {Exec{Command: []string{"vim"}, Title: strings.Repeat("t", 100)}, `vim "` + strings.Repeat("t", describeExecMaxTitle-1) + `…"`},
		"long is truncated":       {Exec{Command: []string{strings.Repeat("x", 100)}}, strings.Repeat("x", describeExecMaxCommand-1) + "…"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := describeExec(tc.exec); got != tc.want {
				t.Fatalf("describeExec = %q, want %q", got, tc.want)
			}
		})
	}
}

// A terminal call to an exec with no shim socket says why: one that has not
// ended is not up yet, and is asked again; one that exited is gone, and a wait
// on it ends on exit; one lost with its boot may be revived. A missing socket
// alone cannot tell them apart.
func TestManagerTerminalCallsTellNotUpFromEnded(t *testing.T) {
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &fakeUnitManager{},
		Audit:       newRecordingAudit(),
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Status.Ended() {
		t.Fatalf("created exec status = %s, want one not ended", created.Status)
	}
	if _, err := manager.Screen(context.Background(), created.ID, 0); !errors.Is(err, ErrNotUp) {
		t.Fatalf("screen of an exec not up yet err = %v, want ErrNotUp", err)
	}
	if _, err := manager.AwaitTerminal(context.Background(), created.ID, ShimWait{TimeoutSeconds: 1}); !errors.Is(err, ErrNotUp) {
		t.Fatalf("wait on an exec not up yet err = %v, want ErrNotUp", err)
	}

	exited := created
	exited.Status = StatusExited
	if err := writeRuntime(created.RuntimePath, exited); err != nil {
		t.Fatalf("write runtime: %v", err)
	}
	if _, err := manager.Screen(context.Background(), created.ID, 0); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("screen of an ended exec err = %v, want ErrSessionGone", err)
	}
	if err := manager.Input(context.Background(), testCaller, created.ID, []shimruntime.InputPart{{Text: "hi"}}); !errors.Is(err, ErrSessionGone) || errors.Is(err, ErrExecLost) {
		t.Fatalf("input to an exited exec err = %v, want ErrSessionGone and not ErrExecLost", err)
	}

	// Lost with its boot: refused as gone, but not known to have exited, so
	// a wait does not take it for an exit.
	lost := created
	lost.Status = StatusLost
	if err := writeRuntime(created.RuntimePath, lost); err != nil {
		t.Fatalf("write runtime: %v", err)
	}
	if _, err := manager.AwaitTerminal(context.Background(), created.ID, ShimWait{TimeoutSeconds: 1}); !errors.Is(err, ErrExecLost) || !errors.Is(err, ErrSessionGone) {
		t.Fatalf("wait on a lost exec err = %v, want ErrExecLost, an ErrSessionGone", err)
	}
}

// inProcessShimUnits starts each exec's real shim in this process, so a
// Manager test sees what a shim reports for its command.
type inProcessShimUnits struct {
	ctx context.Context
}

func (u *inProcessShimUnits) Start(_ context.Context, req StartRequest) (StartResult, error) {
	go func() {
		_ = RunShim(u.ctx, ShimConfig{
			ExecID:      req.ID,
			Unit:        req.Unit,
			Command:     req.Command,
			Workdir:     req.Workdir,
			SocketPath:  req.SocketPath,
			RuntimePath: req.RuntimePath,
			Logs:        newFakeLogSink(),
		})
	}()
	return StartResult{Unit: req.Unit}, nil
}
func (u *inProcessShimUnits) Stop(context.Context, string) error { return nil }
func (u *inProcessShimUnits) Status(_ context.Context, unit string) (UnitStatus, error) {
	return UnitStatus{Unit: unit, Loaded: true, Active: true}, nil
}
func (u *inProcessShimUnits) Keep(context.Context, KeepRequest) error       { return nil }
func (u *inProcessShimUnits) List(context.Context) ([]UnitStatus, error)    { return nil, nil }
func (u *inProcessShimUnits) Adopt(context.Context, AdoptRequest) error     { return nil }
func (u *inProcessShimUnits) Release(context.Context, string) error         { return nil }
func (u *inProcessShimUnits) Contain(context.Context, ContainRequest) error { return nil }
func (u *inProcessShimUnits) Watch(ctx context.Context) (<-chan string, error) {
	ch := make(chan string)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

// eventAudit is a recordingAudit that keeps the events it is given.
type eventAudit struct {
	*recordingAudit
	mu     sync.Mutex
	events []string
	// callers is who each event names, in the events' order.
	callers []execcaller.Caller
}

func (a *eventAudit) RecordExecEvent(_ context.Context, _ string, caller execcaller.Caller, typ, message string, _ map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, typ+": "+message)
	a.callers = append(a.callers, caller)
	return nil
}

// A command the shim could not run is not recorded as started: the exec's
// trail says why it never ran, while the exec itself reports the command's
// exit status (#1542).
func TestManagerStartRecordsACommandThatCouldNotRunAsAFailedStart(t *testing.T) {
	dir := shimDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	audit := &eventAudit{recordingAudit: newRecordingAudit()}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Units:       &inProcessShimUnits{ctx: ctx},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"nonexistent-cmd-xyz"}, Workdir: dir})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var started Exec
	for {
		started, err = manager.Start(ctx, testCaller, created.ID)
		if err == nil || ctx.Err() != nil {
			break
		}
		// The shim is still coming up.
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if started.StartedAt != nil || started.ExitCode == nil || *started.ExitCode != 127 || started.Error != "nonexistent-cmd-xyz: command not found" {
		t.Fatalf("start = %+v, want exit 127, never started", started)
	}
	audit.mu.Lock()
	events := slices.Clone(audit.events)
	audit.mu.Unlock()
	if !slices.ContainsFunc(events, func(event string) bool {
		return strings.HasPrefix(event, "exec.start.failed: start failed (nonexistent-cmd-xyz: command not found)")
	}) {
		t.Fatalf("events = %q, want the start recorded as failed with why", events)
	}
	for _, event := range events {
		if strings.HasPrefix(event, "exec.started") {
			t.Fatalf("events = %q, want no exec.started for a command that never ran", events)
		}
	}
}

// A listing costs what is running, not the box's history: a durable record
// whose run is over is listed as it is, neither observed (a store write) nor
// asked about again, however many listings there are. A record a reboot left
// still running is the one reconciled.
func TestListLeavesSettledRecordsAlone(t *testing.T) {
	audit := newRecordingAudit()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &fakeUnitManager{},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	exited, code := created.Add(time.Minute), int64(0)
	for i, status := range []Status{StatusExited, StatusFailed, StatusLost} {
		id := fmt.Sprintf("exec_settled_%d", i)
		audit.records[id] = Exec{ID: id, Command: []string{"true"}, Unit: "discobox-exec-" + id, Status: status, CreatedAt: created, ExitedAt: &exited, ExitCode: &code}
	}
	audit.records["exec_running"] = Exec{ID: "exec_running", Command: []string{"sleep"}, Unit: "discobox-exec-exec_running", Status: StatusRunning, CreatedAt: created, StartedAt: &created}

	for range 3 {
		if listed := manager.List(context.Background()); len(listed) != 4 {
			t.Fatalf("listed %d execs, want 4: %#v", len(listed), listed)
		}
	}
	for id, n := range audit.observed {
		if id != "exec_running" && n != 0 {
			t.Errorf("settled exec %s observed %d times by listings", id, n)
		}
	}
	if audit.observed["exec_running"] == 0 {
		t.Error("the record a reboot left running was not reconciled")
	}
}

// cancelingUnits answers a unit's status as a running unit with its own PID,
// and cancels the caller's context as it answers: the caller of a listing that
// gave up while systemd was being asked.
type cancelingUnits struct {
	*fakeUnitManager
	cancel context.CancelFunc
}

func (u *cancelingUnits) Status(_ context.Context, unit string) (UnitStatus, error) {
	u.cancel()
	started := time.Now().UTC()
	return UnitStatus{Unit: unitBaseName(unit), Loaded: true, Active: true, Status: StatusRunning, PID: 999, StartedAt: &started}, nil
}

// A refresh whose caller leaves mid-question records nothing: the unit's
// answer puts the shim's PID and start time in place of the command's, and
// only the shim's answer, which the caller did not wait for, restores them.
func TestRefreshAbandonedMidQuestionRecordsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	audit := newRecordingAudit()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &cancelingUnits{fakeUnitManager: &fakeUnitManager{}, cancel: cancel},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	started := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	exec := manager.withRuntimePaths(Exec{ID: "exec_abandoned", Command: []string{"sleep"}, Unit: "discobox-exec-exec_abandoned", Status: StatusRunning, PID: 123, CreatedAt: started, StartedAt: &started})
	if err := writeRuntimeIfChanged(exec.RuntimePath, exec); err != nil {
		t.Fatalf("write runtime: %v", err)
	}
	before, err := os.ReadFile(exec.RuntimePath)
	if err != nil {
		t.Fatalf("read runtime: %v", err)
	}

	got := manager.refreshExec(ctx, exec, true)

	after, err := os.ReadFile(exec.RuntimePath)
	if err != nil {
		t.Fatalf("read runtime: %v", err)
	}
	if string(after) != string(before) {
		t.Errorf("abandoned refresh rewrote the runtime file:\nbefore %s\nafter  %s", before, after)
	}
	if got.PID != 123 {
		t.Errorf("abandoned refresh returned PID %d, want the command's 123", got.PID)
	}
	if n := audit.observed[exec.ID]; n != 0 {
		t.Errorf("abandoned refresh observed the exec %d times", n)
	}
}

// deadShimUnits is a unit manager whose unit is gone before its shim listens,
// and says how until it is released.
type deadShimUnits struct {
	fakeUnitManager
	// mu guards released: a shim handler's reconcile releases while the Start
	// that launched it does.
	mu       sync.Mutex
	released []string
}

func (u *deadShimUnits) releasedUnits() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.released)
}

func (u *deadShimUnits) Status(_ context.Context, unit string) (UnitStatus, error) {
	if len(u.releasedUnits()) > 0 {
		return UnitStatus{Unit: unit, Status: StatusLost}, nil
	}
	code := int64(127)
	return UnitStatus{Unit: unit, Loaded: true, Status: StatusFailed, ExitCode: &code, Error: "exit-code"}, nil
}

func (u *deadShimUnits) Release(_ context.Context, unit string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.released = append(u.released, unit)
	return nil
}

// A shim that dies before it listens can record nothing, so the failed start
// records what became of its unit.
func TestManagerStartRecordsHowAShimThatNeverListenedEnded(t *testing.T) {
	units := &deadShimUnits{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  shimDir(t),
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	started, err := manager.Start(t.Context(), testCaller, created.ID)
	const want = "the exec's shim ended before it answered (result exit-code, status 127): "
	if err == nil || !strings.HasPrefix(started.Error, want) || started.Status != StatusFailed {
		t.Fatalf("start = %+v, %v; want a failed exec saying %q", started, err, want)
	}
	if !slices.Equal(units.releasedUnits(), []string{created.Unit}) {
		t.Fatalf("released = %q, want the run's unit once", units.releasedUnits())
	}
}

// lostAnswerUnits is a shim that records the command as started and drops the
// connection instead of answering.
type lostAnswerUnits struct {
	fakeUnitManager
	t *testing.T
}

func (u *lostAnswerUnits) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", req.SocketPath)
	if err != nil {
		return StartResult{}, err
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		record, err := readRuntime(req.RuntimePath)
		if err != nil {
			u.t.Error(err)
		}
		now := time.Now().UTC()
		record.Status, record.StartedAt = StatusRunning, &now
		if err := writeRuntime(req.RuntimePath, record); err != nil {
			u.t.Error(err)
		}
		panic(http.ErrAbortHandler)
	})}
	go func() { _ = server.Serve(listener) }()
	u.t.Cleanup(func() { _ = server.Close() })
	return StartResult{Unit: req.Unit}, nil
}

// A start whose answer is lost is not recorded over a run that says it
// started: that would read as one that never ran, and be launched again.
func TestManagerStartKeepsARunWhoseAnswerWasLost(t *testing.T) {
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  shimDir(t),
		Units:       &lostAnswerUnits{t: t},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	started, err := manager.Start(t.Context(), testCaller, created.ID)
	if err != nil || started.Status != StatusRunning || started.NeverRan() {
		t.Fatalf("start = %+v, %v; want the running run", started, err)
	}
}

// An attach that cannot reach a dead shim never asks for it to start, so the
// failed unit under a starting record is what says the run is over.
func TestManagerGetRecordsAShimThatDiedBeforeItWasAskedToStart(t *testing.T) {
	units := &deadShimUnits{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  shimDir(t),
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, ok := manager.Get(t.Context(), created.ID)
	const want = "the exec's shim ended before it answered (result exit-code, status 127)"
	if !ok || got.Status != StatusFailed || got.Error != want || !got.NeverRan() {
		t.Fatalf("get = %+v, %v; want a failed run that never ran saying %q", got, ok, want)
	}
	if !slices.Equal(units.releasedUnits(), []string{created.Unit}) {
		t.Fatalf("released = %q, want the run's unit once", units.releasedUnits())
	}
}

// The reconcile can record a dead shim before the start that was waiting on it
// gives up. The start's error still says why.
func TestManagerStartFailureSaysWhatTheReconcileRecorded(t *testing.T) {
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  shimDir(t),
		Units:       &deadShimUnits{},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	recorded, _ := manager.Get(t.Context(), created.ID)
	err = manager.startFailure(t.Context(), created, errors.New("no socket"))
	if recorded.Error == "" || err == nil || err.Error() != recorded.Error+": no socket" {
		t.Fatalf("start failure = %v after the reconcile recorded %q", err, recorded.Error)
	}
}

// deadInStartUnits reconciles the exec while the manager is still launching its
// unit, or still waiting for its shim, as the watcher does when a shim dies.
type deadInStartUnits struct {
	deadShimUnits
	t            *testing.T
	manager      *Manager
	whileWaiting bool
}

func (u *deadInStartUnits) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	if !u.whileWaiting {
		u.manager.Get(ctx, req.ID)
		return StartResult{Unit: req.Unit}, nil
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", req.SocketPath)
	if err != nil {
		return StartResult{}, err
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			// The socket is gone before the reconcile asks, as a dead shim's is.
			_ = os.Remove(req.SocketPath)
			u.manager.Get(context.WithoutCancel(r.Context()), req.ID)
		}
		panic(http.ErrAbortHandler)
	})}
	go func() { _ = server.Serve(listener) }()
	u.t.Cleanup(func() { _ = server.Close() })
	return StartResult{Unit: req.Unit}, nil
}

// An end the reconcile records while a create or a start is still under way
// stands, and is recorded once.
func TestManagerKeepsWhatTheReconcileRecordedMidLaunch(t *testing.T) {
	for name, whileWaiting := range map[string]bool{"create": false, "start": true} {
		t.Run(name, func(t *testing.T) {
			units := &deadInStartUnits{t: t, whileWaiting: whileWaiting}
			audit := &eventAudit{recordingAudit: newRecordingAudit()}
			manager, err := NewManagerWithConfig(ManagerConfig{
				WorkingRoot: "/workspace",
				RuntimeDir:  shimDir(t),
				Units:       units,
				Audit:       audit,
			})
			if err != nil {
				t.Fatalf("new manager: %v", err)
			}
			units.manager = manager
			created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"codex"}})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			// Its error is the start's; what matters is the record.
			_, _ = manager.Start(t.Context(), testCaller, created.ID)
			got, ok := manager.Get(t.Context(), created.ID)
			if !ok || got.Status != StatusFailed || !strings.Contains(got.Error, "status 127") {
				t.Fatalf("get = %+v, %v; want the reconcile's failure kept", got, ok)
			}
			audit.mu.Lock()
			events := slices.Clone(audit.events)
			audit.mu.Unlock()
			failed := 0
			for _, event := range events {
				if strings.HasPrefix(event, "exec.start.failed") {
					failed++
				}
			}
			if failed != 1 {
				t.Fatalf("events = %q, want one exec.start.failed", events)
			}
		})
	}
}

// refusingShimUnits is a shim that cannot start the command: it records why and
// answers with an error.
type refusingShimUnits struct {
	fakeUnitManager
	t *testing.T
}

func (u *refusingShimUnits) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", req.SocketPath)
	if err != nil {
		return StartResult{}, err
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		record, err := readRuntime(req.RuntimePath)
		if err != nil {
			u.t.Error(err)
		}
		record.Status, record.Error = StatusFailed, "no such directory"
		if err := writeRuntime(req.RuntimePath, record); err != nil {
			u.t.Error(err)
		}
		http.Error(w, "no such directory", http.StatusInternalServerError)
	})}
	go func() { _ = server.Serve(listener) }()
	u.t.Cleanup(func() { _ = server.Close() })
	return StartResult{Unit: req.Unit}, nil
}

// A shim records its own failed start in the runtime file alone, so the start
// still records it in the exec's trail.
func TestManagerStartRecordsAFailureTheShimWrote(t *testing.T) {
	audit := &eventAudit{recordingAudit: newRecordingAudit()}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  shimDir(t),
		Units:       &refusingShimUnits{t: t},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"codex"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	started, err := manager.Start(t.Context(), testCaller, created.ID)
	if err == nil || started.Error != "no such directory" || strings.Count(err.Error(), "no such directory") != 1 {
		t.Fatalf("start = %+v, %v; want the shim's reason, once", started, err)
	}
	audit.mu.Lock()
	events := slices.Clone(audit.events)
	audit.mu.Unlock()
	failed := 0
	for _, event := range events {
		if strings.HasPrefix(event, "exec.start.failed") {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("events = %q, want one exec.start.failed", events)
	}
}

// slowShimUnits is a unit manager whose shim listens only after delay, unless
// its unit is stopped first. The unit reads active until then.
type slowShimUnits struct {
	fakeUnitManager
	delay   time.Duration
	stopped chan struct{}
	stop    sync.Once
}

func (u *slowShimUnits) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	// The shim outlives the start that launched it.
	ctx = context.WithoutCancel(ctx)
	go func() {
		select {
		case <-u.stopped:
			return
		case <-time.After(u.delay):
		}
		listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", req.SocketPath)
		if err != nil {
			return
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"id":%q,"unit":%q,"status":%q,"startedAt":%q}`, req.ID, req.Unit, StatusRunning, now)
		})}
		go func() {
			<-u.stopped
			_ = server.Close()
		}()
		_ = server.Serve(listener)
	}()
	return StartResult{Unit: req.Unit}, nil
}

func (u *slowShimUnits) Status(_ context.Context, unit string) (UnitStatus, error) {
	return UnitStatus{Unit: unit, Loaded: true, Active: true, Status: StatusRunning}, nil
}

func (u *slowShimUnits) Stop(context.Context, string) error {
	u.stop.Do(func() { close(u.stopped) })
	return nil
}

func newSlowShim(t *testing.T, delay time.Duration) (*Manager, *slowShimUnits, Exec) {
	t.Helper()
	dir := shorttmp.Dir(t)
	units := &slowShimUnits{delay: delay, stopped: make(chan struct{})}
	t.Cleanup(func() { _ = units.Stop(context.Background(), "") })
	manager, err := NewManagerWithConfig(ManagerConfig{WorkingRoot: dir, RuntimeDir: filepath.Join(dir, "rt"), Units: units})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"true"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return manager, units, created
}

// A shim slower to listen than one dial waits is still started.
func TestManagerStartWaitsForASlowShim(t *testing.T) {
	manager, _, created := newSlowShim(t, 5500*time.Millisecond)

	started, err := manager.Start(context.Background(), testCaller, created.ID)

	if err != nil || started.Status != StatusRunning {
		t.Fatalf("start = %s, %v, want running", started.Status, err)
	}
}

// A shim given up on is stopped, so it cannot come up later and write starting
// over the failure.
func TestManagerStartStopsAShimItGivesUpOn(t *testing.T) {
	manager, units, created := newSlowShim(t, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	if _, err := manager.Start(ctx, testCaller, created.ID); err == nil {
		t.Fatal("a shim that never listened started")
	}

	select {
	case <-units.stopped:
	default:
		t.Fatal("the shim's unit was left running")
	}
	got, _ := manager.Get(context.Background(), created.ID)
	if !got.NeverRan() || !strings.Contains(got.Error, "did not listen in time") {
		t.Fatalf("record = %s %q, want the failure with its reason", got.Status, got.Error)
	}
}

// Ran survives the relaunches that clear StartedAt.
func TestRelaunchKeepsThatTheExecRan(t *testing.T) {
	manager, _, created := newSlowShim(t, 0)
	ctx := context.Background()
	if _, err := manager.Start(ctx, testCaller, created.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := manager.Stop(ctx, testCaller, created.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}

	relaunched, err := manager.Relaunch(ctx, testCaller, RelaunchRequest{ID: created.ID})

	if err != nil || relaunched.StartedAt != nil || !relaunched.HasRun() {
		t.Fatalf("relaunched = startedAt %v, ran %t, %v; want it to have run", relaunched.StartedAt, relaunched.HasRun(), err)
	}
}

// An exec created while a sweep is reading is not judged lost: its unit has not
// started yet, and only a reboot leaves a record with no runtime file.
func TestSweepDoesNotLoseAnExecCreatedWhileItReads(t *testing.T) {
	audit := &creatingAudit{recordingAudit: newRecordingAudit()}
	dir := shorttmp.Dir(t)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Units:       &fakeUnitManager{},
		Audit:       audit,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	var created Exec
	audit.create = func() {
		created, err = manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"true"}})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
	}

	manager.Sweep(context.Background())

	got, ok := manager.readRuntime(created.ID)
	if !ok || got.Status != StatusStarting {
		t.Fatalf("exec = %+v, want it still starting", got)
	}
}

// creatingAudit creates an exec as the records are first read, ahead of the
// answer.
type creatingAudit struct {
	*recordingAudit
	create func()
}

func (a *creatingAudit) LoadExecRecords(ctx context.Context) ([]Exec, error) {
	if create := a.create; create != nil {
		a.create = nil
		create()
	}
	return a.recordingAudit.LoadExecRecords(ctx)
}
