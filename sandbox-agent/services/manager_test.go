package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxservices"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	portspkg "github.com/discobox-ai/discobox/sandbox-agent/ports"
	"github.com/discobox-ai/x/shorttmp"
)

// requireGuestPaths skips a test that hands the exec runtime a host path.
//
// The runtime resolves a workdir as a guest path — slash-separated, absolute
// when it starts with "/" — because the sandbox it runs in is always Linux. A
// Windows temp directory is neither, so C:\... reads as relative and is joined
// onto the working root. The executable bit a service is gated on is the same
// kind of premise: Windows has no way to withhold one.
func requireGuestPaths(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the exec runtime resolves guest paths and executable bits; a Windows host has neither")
	}
}

func newTestManager(t *testing.T) (*Manager, *execstest.Units, string) {
	t.Helper()
	requireGuestPaths(t)
	root := t.TempDir()
	units := execstest.NewUnits(t)
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: root,
		RuntimeDir:  filepath.Join(shorttmp.Dir(t), "rt"),
		Env:         map[string]string{"PATH": "/usr/bin", "SHELL": "/bin/sh"},
		Units:       units,
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	// An empty builtin directory of its own, rather than the image's. Left
	// unset this reads BuiltinDir — a real path on a real machine — and this
	// repository is worked on inside a sandbox whose image declares a service
	// there, so every listing these tests make came back with the image's
	// desktop in it and every count was one too high. What a manager test is
	// about is what the test itself declared.
	manager, err := NewManager(ManagerConfig{Execs: execManager, Root: root, BuiltinDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new service manager: %v", err)
	}
	return manager, units, root
}

// A service is an exec: a login shell running the declared script, on pipes,
// tagged with the service it runs (ADR 0070 §2, §3).
func TestStartCreatesAPipeExecTaggedWithItsService(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-discobox-api.sh", apiScript, 0o755)

	service, err := manager.Start(context.Background(), testCaller, "discobox-api")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if service.Status != StatusRunning {
		t.Fatalf("status = %q, want running", service.Status)
	}
	if service.ExecID == "" {
		t.Fatal("a started service must report the exec running it")
	}
	if len(units.Starts) != 1 {
		t.Fatalf("started %d units, want 1", len(units.Starts))
	}
	start := units.Starts[0]
	if start.TTY {
		t.Error("a service runs on pipes, not a PTY")
	}
	if start.Metadata[MetadataServiceID] != "discobox-api" {
		t.Errorf("metadata %s = %q", MetadataServiceID, start.Metadata[MetadataServiceID])
	}
	if start.Metadata[MetadataServiceName] != "Discobox API" {
		t.Errorf("metadata %s = %q", MetadataServiceName, start.Metadata[MetadataServiceName])
	}
	// The script runs through a login shell, so it gets the PATH and profile a
	// person typing the same command would get.
	if len(start.Command) != 3 || start.Command[1] != "-lc" {
		t.Fatalf("command = %v, want a login shell running the script", start.Command)
	}
	if want := filepath.Join(root, DirName, "10-discobox-api.sh"); !strings.Contains(start.Command[2], want) {
		t.Errorf("command line = %q, want it to run %q", start.Command[2], want)
	}
	// The path is quoted, so a checkout with a space in it still starts.
	if !strings.HasPrefix(start.Command[2], "'") {
		t.Errorf("command line = %q, want the script path quoted", start.Command[2])
	}
	// And it runs in the repository root it was declared in, so the relative
	// paths a service script reads its own repository through resolve.
	if start.Workdir != root {
		t.Errorf("workdir = %q, want the repository root %q", start.Workdir, root)
	}
}

// The workdir is named on the request rather than left to the exec default, so
// a service still runs where its declaration lives when the two differ.
func TestAServiceRunsInItsDeclaringRepositoryRoot(t *testing.T) {
	requireGuestPaths(t)
	root := t.TempDir()
	units := execstest.NewUnits(t)
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: root,
		// A sandbox whose execs start somewhere else entirely.
		DefaultWorkdir: t.TempDir(),
		RuntimeDir:     filepath.Join(shorttmp.Dir(t), "rt"),
		Env:            map[string]string{"PATH": "/usr/bin", "SHELL": "/bin/sh"},
		Units:          units,
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	// An empty builtin directory of its own, rather than the image's. Left
	// unset this reads BuiltinDir — a real path on a real machine — and this
	// repository is worked on inside a sandbox whose image declares a service
	// there, so every listing these tests make came back with the image's
	// desktop in it and every count was one too high. What a manager test is
	// about is what the test itself declared.
	manager, err := NewManager(ManagerConfig{Execs: execManager, Root: root, BuiltinDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new service manager: %v", err)
	}
	writeService(t, root, "10-api.sh", apiScript, 0o755)

	if _, err := manager.Start(context.Background(), testCaller, "api"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := units.Starts[0].Workdir; got != root {
		t.Fatalf("workdir = %q, want the declaring root %q", got, root)
	}

	// And a restart resumes there: the workdir is the record's, not the
	// default's, so nothing re-derives it per run.
	if _, err := manager.Restart(context.Background(), testCaller, "api"); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if got := units.Starts[1].Workdir; got != root {
		t.Fatalf("workdir after restart = %q, want %q", got, root)
	}
}

// Starting a running service changes nothing: the verb is idempotent, which is
// what lets boot's autostart and a client's start overlap harmlessly.
func TestStartIsIdempotentWhileRunning(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)

	first, err := manager.Start(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	second, err := manager.Start(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("start again: %v", err)
	}
	if first.ExecID != second.ExecID {
		t.Fatalf("exec id changed on a second start: %q then %q", first.ExecID, second.ExecID)
	}
	if len(units.Starts) != 1 {
		t.Fatalf("started %d units, want 1: a running service must not be started twice", len(units.Starts))
	}
}

// Stopping keeps the record, and the record says it was stopped rather than
// that it crashed.
func TestStopKeepsTheRecordAndSaysItWasStopped(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)

	started, err := manager.Start(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	stopped, err := manager.Stop(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stopped.Status != StatusStopped {
		t.Fatalf("status = %q, want stopped", stopped.Status)
	}
	if stopped.ExecID != started.ExecID {
		t.Fatalf("stopping changed the exec id: %q then %q", started.ExecID, stopped.ExecID)
	}
	if len(units.Stops) != 1 {
		t.Fatalf("stopped %d units, want 1", len(units.Stops))
	}
	// And the listing agrees, which is what a second window would see.
	listed, err := manager.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 || listed[0].Status != StatusStopped {
		t.Fatalf("listed = %+v, want one stopped service", listed)
	}
}

// Stopping something nobody ever started is the state being asked for, not an
// error.
func TestStopUnstartedServiceSucceeds(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)

	service, err := manager.Stop(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if service.Status != StatusStopped {
		t.Fatalf("status = %q, want stopped", service.Status)
	}
	if len(units.Stops) != 0 {
		t.Fatalf("stopped %d units, want none", len(units.Stops))
	}
}

// A restart resumes the same identity, so the transcript and the workspace tab
// keyed on it survive (ADR 0038).
func TestRestartKeepsTheExecID(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)

	started, err := manager.Start(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	restarted, err := manager.Restart(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if restarted.ExecID != started.ExecID {
		t.Fatalf("restart changed the exec id: %q then %q", started.ExecID, restarted.ExecID)
	}
	if restarted.Status != StatusRunning {
		t.Fatalf("status = %q, want running", restarted.Status)
	}
	if len(units.Starts) != 2 {
		t.Fatalf("started %d units, want 2", len(units.Starts))
	}
	// Each run gets its own transient unit generation, which is what keeps the
	// audit trail's unit references unambiguous.
	if units.Starts[0].Unit == units.Starts[1].Unit {
		t.Errorf("both runs used unit %q; a relaunch must take a fresh generation", units.Starts[0].Unit)
	}
}

// Restarting a service that is not running just starts it, so restart is the
// verb that always ends with it up.
func TestRestartStartsAStoppedService(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)

	service, err := manager.Restart(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if service.Status != StatusRunning {
		t.Fatalf("status = %q, want running", service.Status)
	}
	if len(units.Stops) != 0 {
		t.Fatalf("stopped %d units, want none: nothing was running", len(units.Stops))
	}
	if len(units.Starts) != 1 {
		t.Fatalf("started %d units, want 1", len(units.Starts))
	}
}

// Nothing restarts a service that ends on its own; its exit status is reported
// and it is left alone (ADR 0070 §4).
func TestAServiceThatExitsStaysExited(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int64
		want Status
	}{
		{"clean exit", 0, StatusExited},
		{"failure", 1, StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, units, root := newTestManager(t)
			units.Exit = &tc.code
			writeService(t, root, "10-api.sh", apiScript, 0o755)

			if _, err := manager.Start(context.Background(), testCaller, "api"); err != nil {
				t.Fatalf("start: %v", err)
			}
			service, err := manager.Get(context.Background(), "api")
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if service.Status != tc.want {
				t.Fatalf("status = %q, want %q", service.Status, tc.want)
			}
			if len(units.Starts) != 1 {
				t.Fatalf("started %d units, want 1: nothing restarts a service that ended", len(units.Starts))
			}
		})
	}
}

// A declaration that cannot run is refused rather than started, and says why.
func TestStartRefusesAnUnrunnableDeclaration(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o644)

	_, err := manager.Start(context.Background(), testCaller, "api")
	if err == nil {
		t.Fatal("start succeeded, want a refusal")
	}
	if !strings.Contains(err.Error(), "not executable") {
		t.Errorf("error = %v, want it to name the problem", err)
	}
	if len(units.Starts) != 0 {
		t.Fatalf("started %d units, want none", len(units.Starts))
	}
}

func TestGetUnknownServiceIsNotFound(t *testing.T) {
	manager, _, _ := newTestManager(t)
	if _, err := manager.Get(context.Background(), "nope"); err == nil {
		t.Fatal("get succeeded, want ErrNotFound")
	}
}

// Declarations are re-read on every listing, so a file added while the sandbox
// is up appears without restarting anything (ADR 0070 §5) — and appears
// stopped, because a file appearing must not start a program.
func TestListSeesDeclarationsAddedWhileRunning(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)
	if _, err := manager.Start(context.Background(), testCaller, "api"); err != nil {
		t.Fatalf("start: %v", err)
	}

	writeService(t, root, "20-late.sh", "#!/bin/sh\n#---\n# name: Late\n#---\nexec sleep 1\n", 0o755)
	listed, err := manager.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("listed %d services, want 2", len(listed))
	}
	if listed[1].ID != "late" || listed[1].Status != StatusStopped {
		t.Fatalf("second service = %+v, want a stopped `late`", listed[1])
	}
	if len(units.Starts) != 1 {
		t.Fatalf("started %d units, want 1: listing must not start anything", len(units.Starts))
	}
}

// Boot starts everything runnable, and one broken declaration does not cost the
// others.
func TestEnsureStartedStartsEveryRunnableService(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)
	writeService(t, root, "20-broken.sh", apiScript, 0o644)
	writeService(t, root, "30-web.sh", "#!/bin/sh\n#---\n# name: Web\n#---\nexec serve\n", 0o755)

	if err := manager.EnsureStarted(context.Background(), nil); err != nil {
		t.Fatalf("ensure started: %v", err)
	}
	if len(units.Starts) != 2 {
		t.Fatalf("started %d units, want 2", len(units.Starts))
	}
	listed, err := manager.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	statuses := map[string]Status{}
	for _, service := range listed {
		statuses[service.ID] = service.Status
	}
	if statuses["api"] != StatusRunning || statuses["web"] != StatusRunning {
		t.Errorf("statuses = %v, want api and web running", statuses)
	}
	if statuses["broken"] != StatusStopped {
		t.Errorf("broken = %q, want stopped", statuses["broken"])
	}
}

// A sandbox that declares nothing does no work at boot and reports nothing.
func TestEnsureStartedWithNoDeclarations(t *testing.T) {
	manager, units, _ := newTestManager(t)
	if err := manager.EnsureStarted(context.Background(), nil); err != nil {
		t.Fatalf("ensure started: %v", err)
	}
	if len(units.Starts) != 0 {
		t.Fatalf("started %d units, want none", len(units.Starts))
	}
}

func TestLogsForAServiceThatNeverRan(t *testing.T) {
	manager, _, root := newTestManager(t)
	writeService(t, root, "10-api.sh", apiScript, 0o755)

	entries, err := manager.Logs(context.Background(), "api")
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %v, want none", entries)
	}
}

// The watcher asks for declared ports on every tick, so what it gets back must
// be the files as they are now, deduplicated across declarations, and must not
// depend on anything having run.
func TestDeclaredPortsReadsEveryDeclarationWhateverItsState(t *testing.T) {
	manager, _, root := newTestManager(t)
	writeService(t, root, "10-stack.sh", "#!/bin/bash\n#---\n# ports: 8080, 5432\n#---\nexec up\n", 0o755)
	// Not executable, so it cannot run — which says nothing about whether the
	// port it names exists.
	writeService(t, root, "20-broken.sh", "#!/bin/bash\n#---\n# ports: 9000\n#---\nexec up\n", 0o644)
	// The same port twice is one port.
	writeService(t, root, "30-again.sh", "#!/bin/bash\n#---\n# port: 8080\n#---\nexec up\n", 0o755)

	ports, err := manager.Declarations()
	if err != nil {
		t.Fatalf("declared ports: %v", err)
	}
	if !equalInts(declaredPortNumbers(ports), []int{8080, 5432, 9000}) {
		t.Fatalf("declared ports = %v, want [8080 5432 9000]", ports)
	}

	writeService(t, root, "40-added.sh", "#!/bin/bash\n#---\n# ports: 3000\n#---\nexec up\n", 0o755)
	ports, err = manager.Declarations()
	if err != nil {
		t.Fatalf("declared ports after an edit: %v", err)
	}
	if !equalInts(declaredPortNumbers(ports), []int{8080, 5432, 9000, 3000}) {
		t.Fatalf("declared ports = %v after a declaration was added, want it seen", ports)
	}
	// A repository declaration states no protocol, so its port is still probed.
	// Only an image may claim what a port speaks (ADR 26-09-05-409, image-declared
	// services).
	for _, declaration := range ports {
		if declaration.Protocol != portspkg.ProtocolUnknown {
			t.Fatalf("%s declared protocol %q; a repository service must not claim one",
				declaration.ServiceID, declaration.Protocol)
		}
		if declaration.ServiceID == "" {
			t.Fatalf("declaration for port %d carries no service id", declaration.Port)
		}
	}
}

// declaredPortNumbers is the port numbers alone, in declaration order.
func declaredPortNumbers(declarations []portspkg.Declaration) []int {
	out := make([]int, 0, len(declarations))
	for _, declaration := range declarations {
		out = append(out, declaration.Port)
	}
	return out
}

// A declaration stating udp names UDP ports, which are not the TCP ports of the
// same numbers: declaring both is two ports, not a duplicate (ADR 0109).
func TestAUDPDeclarationDoesNotShadowTheTCPPortOfItsNumber(t *testing.T) {
	manager, _, root := newTestManager(t)
	writeService(t, root, "10-dns.sh", "#!/bin/bash\n#---\n# port: 53\n# protocol: udp\n#---\nexec up\n", 0o755)
	writeService(t, root, "20-dns-tcp.sh", "#!/bin/bash\n#---\n# port: 53\n# protocol: tcp\n#---\nexec up\n", 0o755)
	writeService(t, root, "30-dns-again.sh", "#!/bin/bash\n#---\n# port: 53\n# protocol: udp\n#---\nexec up\n", 0o755)

	declared, err := manager.Declarations()
	if err != nil {
		t.Fatalf("declared ports: %v", err)
	}
	if len(declared) != 2 {
		t.Fatalf("declared = %+v, want udp 53 and tcp 53", declared)
	}
	if declared[0].Protocol != portspkg.ProtocolUDP || declared[0].ServiceID != "dns" {
		t.Errorf("first = %+v, want the udp declaration", declared[0])
	}
	if declared[1].Protocol != portspkg.ProtocolTCP || declared[1].ServiceID != "dns-tcp" {
		t.Errorf("second = %+v, want the tcp declaration", declared[1])
	}
}

// One declaration may name the TCP and the UDP port of one number, the way
// `discobox proxy --port` spells it: a suffix sets that port's transport, and
// protocol: stays the default for the ports without one.
func TestOneDeclarationNamesTheTCPAndUDPPortOfANumber(t *testing.T) {
	manager, _, root := newTestManager(t)
	writeService(t, root, "10-dns.sh", "#!/bin/bash\n#---\n# ports: 53, 53/udp\n#---\nexec up\n", 0o755)

	defs, err := manager.discover()
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(defs) != 1 || defs[0].Problem != "" {
		t.Fatalf("definitions = %+v, want one runnable dns declaration", defs)
	}
	declared, err := manager.Declarations()
	if err != nil {
		t.Fatalf("declared ports: %v", err)
	}
	if len(declared) != 2 {
		t.Fatalf("declared = %+v, want tcp 53 and udp 53", declared)
	}
	if declared[0].Port != 53 || declared[0].Protocol != portspkg.ProtocolUnknown {
		t.Errorf("first = %+v, want tcp 53, probed", declared[0])
	}
	if declared[1].Port != 53 || declared[1].Protocol != portspkg.ProtocolUDP {
		t.Errorf("second = %+v, want udp 53", declared[1])
	}
}

func TestDeclaredPortsWithNoDeclarations(t *testing.T) {
	manager, _, _ := newTestManager(t)
	ports, err := manager.Declarations()
	if err != nil {
		t.Fatalf("declared ports: %v", err)
	}
	if len(ports) != 0 {
		t.Fatalf("declared ports = %v, want none", ports)
	}
}

// A declaration that starts nothing must not be reported as a broken one. It
// has no Problem to print, so the warning it used to produce read
// `problem=""` — a complaint about a file doing exactly what it says, on every
// boot of every sandbox.
func TestEnsureStartedIsQuietAboutDeclarationsThatStartNothing(t *testing.T) {
	manager, _, _ := newTestManager(t)
	builtin := t.TempDir()
	if err := os.WriteFile(filepath.Join(builtin, "10-desktop.sh"),
		[]byte("#---\n# id: "+sandboxservices.DesktopID+"\n# port: 6900\n# protocol: http\n# start: never\n#---\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	manager.builtinDir = builtin

	var logged strings.Builder
	logger := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := manager.EnsureStarted(t.Context(), logger); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	if strings.Contains(logged.String(), "skipping sandbox service declaration") {
		t.Fatalf("a declaration that starts nothing was warned about: %s", logged.String())
	}
}

// The image's desktop declaration belongs to the desktop feature: a box that
// turned it off neither lists the desktop nor declares its port, and a
// repository's declaration naming a feature is not dropped.
func TestAnImageDeclarationOfAFeatureTurnedOffIsNotRead(t *testing.T) {
	manager, _, root := newTestManager(t)
	desktop, err := os.ReadFile("../features/desktop/services/10-desktop.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manager.builtinDir, "10-desktop.yaml"), desktop, 0o644); err != nil {
		t.Fatal(err)
	}
	writeService(t, root, "20-mine.yaml", "id: mine\nfeature: desktop\nport: 7000\nprotocol: http\n", 0o644)
	ids := func() []string {
		listed, err := manager.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, service := range listed {
			ids = append(ids, service.ID)
		}
		return ids
	}
	if got := ids(); !slices.Equal(got, []string{"ai.discobox.desktop", "mine"}) {
		t.Fatalf("with the desktop on: %v", got)
	}
	manager.featureOff = func(feature string) bool { return feature == "desktop" }
	if got := ids(); !slices.Equal(got, []string{"mine"}) {
		t.Fatalf("with the desktop off: %v", got)
	}
	declarations, err := manager.Declarations()
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range declarations {
		if declaration.Port == 6900 {
			t.Errorf("the desktop's port is declared: %+v", declaration)
		}
	}
}

func TestServiceWaitsDoNotSerializeBootLaunches(t *testing.T) {
	manager, _, root := newTestManager(t)
	writeService(t, root, "10-all.sh", "#!/bin/sh\n#---\n# name: API\n#---\ntrue\n", 0o755)
	writeService(t, root, "20-selected.sh", "#!/bin/sh\n#---\n# features: [go]\n#---\ntrue\n", 0o755)
	allWaiting := make(chan struct{})
	var allWaitingOnce sync.Once
	selectedWaiting := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	manager.awaitFeatures = func(ctx context.Context, features []string) error {
		if len(features) != 0 {
			if !slices.Equal(features, []string{"go"}) {
				return fmt.Errorf("dependencies: %v", features)
			}
			close(selectedWaiting)
			return nil
		}
		allWaitingOnce.Do(func() { close(allWaiting) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}
	done := make(chan error, 1)
	go func() { done <- manager.EnsureStarted(ctx, nil) }()
	for _, gate := range []chan struct{}{allWaiting, selectedWaiting} {
		select {
		case <-gate:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for {
		service, err := manager.Get(context.Background(), "selected")
		if err != nil {
			t.Fatal(err)
		}
		if service.Status == StatusRunning {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	service, err := manager.Get(context.Background(), "all")
	if err != nil || service.ExecID != "" {
		t.Fatalf("started before provisioning: %+v, %v", service, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	service, err = manager.Get(context.Background(), "all")
	if err != nil || service.Status != StatusRunning {
		t.Fatalf("after provisioning: %+v, %v", service, err)
	}
}

func TestFailedProvisioningPreventsServiceLaunchAndPreservesRunningService(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "api.sh", "#!/bin/sh\n#---\n# name: API\n#---\ntrue\n", 0o755)
	failure := errors.New("docker failed (log: /logs/docker)")
	manager.awaitFeatures = func(context.Context, []string) error { return failure }
	if _, err := manager.Start(context.Background(), testCaller, "api"); !errors.Is(err, failure) {
		t.Fatalf("start: %v", err)
	}
	if len(units.Starts) != 0 {
		t.Fatal("launched before provisioning")
	}
	manager.awaitFeatures = nil
	started, err := manager.Start(context.Background(), testCaller, "api")
	if err != nil {
		t.Fatal(err)
	}
	manager.awaitFeatures = func(context.Context, []string) error { return failure }
	if service, err := manager.Start(context.Background(), testCaller, "api"); err != nil || service.ExecID != started.ExecID {
		t.Fatalf("live start: %+v, %v", service, err)
	}
	if _, err := manager.Restart(context.Background(), testCaller, "api"); !errors.Is(err, failure) {
		t.Fatalf("restart: %v", err)
	}
	if len(units.Stops) != 0 || len(units.Starts) != 1 {
		t.Fatal("failed restart interrupted running service")
	}
}

func TestProvisioningWaitDoesNotBlockStopOrCanceledRequests(t *testing.T) {
	for _, operation := range []string{"start", "restart"} {
		t.Run(operation, func(t *testing.T) {
			manager, _, root := newTestManager(t)
			writeService(t, root, "api.sh", apiScript, 0o755)
			if operation == "restart" {
				if _, err := manager.Start(context.Background(), testCaller, "api"); err != nil {
					t.Fatal(err)
				}
			}
			waiting := make(chan struct{}, 2)
			manager.awaitFeatures = func(ctx context.Context, _ []string) error {
				waiting <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				var err error
				if operation == "restart" {
					_, err = manager.Restart(ctx, testCaller, "api")
				} else {
					_, err = manager.Start(ctx, testCaller, "api")
				}
				done <- err
			}()
			select {
			case <-waiting:
			case <-time.After(time.Second):
				t.Fatal("launch never waited")
			}
			stopped := make(chan error, 1)
			go func() { _, err := manager.Stop(context.Background(), testCaller, "api"); stopped <- err }()
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("provisioning wait blocked Stop")
			}
			canceled, stop := context.WithCancel(context.Background())
			stop()
			request := make(chan error, 1)
			go func() { _, err := manager.Start(canceled, testCaller, "api"); request <- err }()
			select {
			case err := <-request:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled start: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled request blocked behind provisioning")
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("waiting launch: %v", err)
			}
		})
	}
}

func TestBootDiscoversImageServicesInstalledDuringProvisioning(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "early.sh", "#!/bin/sh\n#---\n# features: [core]\n#---\ntrue\n", 0o755)
	waiting := make(chan struct{})
	release := make(chan struct{})
	manager.awaitFeatures = func(ctx context.Context, features []string) error {
		if len(features) != 0 {
			return nil
		}
		close(waiting)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return errors.New("an unrelated async feature failed")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- manager.EnsureStarted(ctx, nil) }()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for {
		service, err := manager.Get(context.Background(), "early")
		if err != nil {
			t.Fatal(err)
		}
		if service.Status == StatusRunning {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	// Only an image declaration installed during provisioning may join this
	// boot's launch set. A new repository declaration waits for the next boot.
	script := "#!/bin/sh\n#---\n# features: [core]\n#---\ntrue\n"
	if err := os.WriteFile(filepath.Join(manager.builtinDir, "late-image.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	writeService(t, root, "late-project.sh", script, 0o755)
	// A repository override remains authoritative on the second discovery.
	writeService(t, root, "shadow.sh", script, 0o755)
	if err := os.WriteFile(filepath.Join(manager.builtinDir, "shadow.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]Status{"early": StatusRunning, "late-image": StatusRunning, "late-project": StatusStopped, "shadow": StatusStopped} {
		service, err := manager.Get(context.Background(), id)
		if err != nil || service.Status != want {
			t.Errorf("%s: %+v, %v; want %s", id, service, err, want)
		}
	}
	if len(units.Starts) != 2 {
		t.Fatalf("starts = %d, want early project plus late image", len(units.Starts))
	}
}

func TestProvisioningWaitRechecksBuiltinOwner(t *testing.T) {
	for _, operation := range []string{"start", "restart"} {
		t.Run(operation, func(t *testing.T) {
			manager, units, _ := newTestManager(t)
			script := "#!/bin/sh\n#---\n# feature: desktop\n#---\ntrue\n"
			if err := os.WriteFile(filepath.Join(manager.builtinDir, "desktop.sh"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			var off atomic.Bool
			manager.featureOff = func(feature string) bool { return feature == "desktop" && off.Load() }
			if operation == "restart" {
				if _, err := manager.Start(context.Background(), testCaller, "desktop"); err != nil {
					t.Fatal(err)
				}
			}
			starts := len(units.Starts)
			manager.awaitFeatures = func(context.Context, []string) error {
				off.Store(true)
				return nil
			}
			var err error
			if operation == "restart" {
				_, err = manager.Restart(context.Background(), testCaller, "desktop")
			} else {
				_, err = manager.Start(context.Background(), testCaller, "desktop")
			}
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s after owner disabled: %v", operation, err)
			}
			if len(units.Starts) != starts || len(units.Stops) != 0 {
				t.Fatal("disabled builtin was launched or its existing run stopped")
			}
		})
	}
}

// A service a failed feature kept down this boot is started once a
// reprovision makes the feature ready, even one an earlier boot ran; one that
// ran this boot, or that a person stopped, is left as it is, and a declaration added after boot is still not autostarted
// (ADR 26-11-11-560; sandbox-agent/REVIEW.md, discovering provisioned image
// services).
func TestStartReprovisionedStartsWhatAFailedFeatureKeptDown(t *testing.T) {
	manager, units, root := newTestManager(t)
	writeService(t, root, "api.sh", "#!/bin/sh\n#---\n# name: API\n# features: [docker]\n#---\ntrue\n", 0o755)
	writeService(t, root, "web.sh", apiScript, 0o755)
	// An earlier boot ran api: its exec record outlives that boot, so it
	// cannot be what says api was kept down this one.
	if _, err := manager.Start(context.Background(), testCaller, "api"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Stop(context.Background(), testCaller, "api"); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("docker failed (log: /logs/docker)")
	manager.awaitFeatures = func(_ context.Context, features []string) error {
		if slices.Contains(features, "docker") {
			return failure
		}
		return nil
	}
	if err := manager.EnsureStarted(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if api, err := manager.Get(context.Background(), "api"); err != nil || api.Status == StatusRunning {
		t.Fatalf("api at boot: %+v, %v", api, err)
	}
	if _, err := manager.Stop(context.Background(), testCaller, "web"); err != nil {
		t.Fatal(err)
	}
	writeService(t, root, "late.sh", apiScript, 0o755)
	starts := len(units.Starts)

	manager.awaitFeatures = func(context.Context, []string) error { return nil }
	if err := manager.StartReprovisioned(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if api, err := manager.Get(context.Background(), "api"); err != nil || api.Status != StatusRunning {
		t.Fatalf("api after reprovisioning: %+v, %v", api, err)
	}
	if web, err := manager.Get(context.Background(), "web"); err != nil || web.Status == StatusRunning {
		t.Fatalf("a stopped service was started again: %+v, %v", web, err)
	}
	if late, err := manager.Get(context.Background(), "late"); err != nil || late.ExecID != "" {
		t.Fatalf("a declaration added after boot was autostarted: %+v, %v", late, err)
	}
	if got := len(units.Starts) - starts; got != 1 {
		t.Fatalf("%d launches, want only api's", got)
	}
}

// The access token is the image's declaration's alone: an image service the
// manager was not given a token for carries none, and a token file that is
// missing reports none rather than failing the listing.
func TestOnlyANamedImageServiceCarriesAnAccessToken(t *testing.T) {
	requireGuestPaths(t)
	root, builtin := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		"10-desktop.yaml": "id: ai.discobox.desktop\nname: Desktop\nport: 6900\nprotocol: http\n",
		"20-other.yaml":   "id: ai.discobox.other\nname: Other\nport: 7000\nprotocol: http\n",
	} {
		if err := os.WriteFile(filepath.Join(builtin, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: root,
		RuntimeDir:  filepath.Join(shorttmp.Dir(t), "rt"),
		Env:         map[string]string{"PATH": "/usr/bin", "SHELL": "/bin/sh"},
		Units:       execstest.NewUnits(t),
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	manager, err := NewManager(ManagerConfig{Execs: execManager, Root: root, BuiltinDir: builtin,
		AccessTokens: map[string]string{"ai.discobox.desktop": token}})
	if err != nil {
		t.Fatalf("new service manager: %v", err)
	}
	listed, err := manager.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[string]string{}
	for _, service := range listed {
		got[service.ID] = service.AccessToken
	}
	if got["ai.discobox.desktop"] != "secret" || got["ai.discobox.other"] != "" || len(got) != 2 {
		t.Fatalf("access tokens = %v, want the desktop's alone", got)
	}
	if service, err := manager.Get(context.Background(), "ai.discobox.desktop"); err != nil || service.AccessToken != "secret" {
		t.Fatalf("get = %q, %v, want the token", service.AccessToken, err)
	}
	if err := os.Remove(token); err != nil {
		t.Fatal(err)
	}
	if service, err := manager.Get(context.Background(), "ai.discobox.desktop"); err != nil || service.AccessToken != "" {
		t.Fatalf("with no token file: get = %q, %v, want no token and no error", service.AccessToken, err)
	}
}
