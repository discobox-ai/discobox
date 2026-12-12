package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/poolauth"
)

// identity makes the box's key the first time it is asked, and answers its
// public half, the same one every time; the private half is the box's file
// alone (ADR 26-10-24-953 §4).
func TestIdentityAnswersTheSameKeyMadeOnDemand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity", "agent.key")
	var first, second bytes.Buffer
	if code := provisionIdentity(path, &first); code != 0 {
		t.Fatalf("identity exited %d", code)
	}
	if code := provisionIdentity(path, &second); code != 0 {
		t.Fatalf("identity again exited %d", code)
	}
	if first.String() != second.String() || strings.TrimSpace(first.String()) == "" {
		t.Fatalf("identity answered %q then %q", first.String(), second.String())
	}
	key, err := poolauth.LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	public, _ := poolauth.PublicKeyOf(key)
	if strings.TrimSpace(first.String()) != public {
		t.Fatalf("identity answered %q, not the key's public half %q", first.String(), public)
	}
	if strings.Contains(first.String(), string(key)) {
		t.Fatal("identity printed the private key")
	}
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := provisionIdentity(path, &bytes.Buffer{}); code == 0 {
		t.Fatal("identity replaced a damaged key")
	}
}

// apply runs straight after its machine's start, where systemd has made its
// directory under /run but does not answer on its bus yet: it waits for the
// bus, rather than failing the start on the first systemctl that cannot
// reach it.
func TestApplyWaitsForSystemdsBus(t *testing.T) {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("apply starts nothing where systemd is not running")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	// A systemd whose bus answers from its third call on.
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
if [ "$(wc -l < ` + calls + `)" -le 2 ]; then
	[ "$1" = is-system-running ] && echo offline
	echo "Failed to connect to bus: No such file or directory" >&2
	exit 1
fi
[ "$1" = is-system-running ] && echo running
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: a test executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if code := provisionApply(t.Context(), false, false); code != 0 {
		log, _ := os.ReadFile(calls)
		t.Fatalf("apply exited %d before systemd's bus answered; systemctl was called with:\n%s", code, log)
	}
}

// On a machine, apply wires the running machine in place before it starts
// the agent, and a placement that moved has the agent stopped, path unit and
// all, before the mounts and started after (ADR 26-11-23-458 §§2, 4). A box
// placed no wiring in place -- a container -- and a placement that did not
// move start the agent alone; no other unit is stopped or restarted.
func TestApplyWiresAMachineInPlaceBeforeItsAgent(t *testing.T) {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("apply starts nothing where systemd is not running")
	}
	for _, tc := range []struct {
		name         string
		machine      bool
		restartAgent bool
		want         []string
	}{
		{name: "a container", want: []string{"daemon-reload", "start discobox-sandbox-agent.path"}},
		{name: "a machine whose placement did not move", machine: true, want: []string{
			"daemon-reload", "start discobox-wire-in-place.service", "start discobox-sandbox-agent.path",
		}},
		{name: "a machine whose placement moved", machine: true, restartAgent: true, want: []string{
			"daemon-reload", "stop discobox-sandbox-agent.path discobox-sandbox-agent.service",
			"start discobox-wire-in-place.service", "start discobox-sandbox-agent.path",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			script := "#!/bin/sh\n[ \"$1\" = is-system-running ] && { echo running; exit 0; }\necho \"$*\" >> " + calls + "\n"
			if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: a test executable.
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			saved := wireInPlacePath
			t.Cleanup(func() { wireInPlacePath = saved })
			wireInPlacePath = filepath.Join(dir, agentlayer.WireInPlaceUnit)
			if tc.machine {
				if err := os.WriteFile(wireInPlacePath, nil, 0o644); err != nil { //nolint:gosec // G306: a test file.
					t.Fatal(err)
				}
			}
			if code := applyDeliveredBundles(t.Context(), false, tc.restartAgent); code != 0 {
				t.Fatalf("apply exited %d", code)
			}
			raw, _ := os.ReadFile(calls)
			if got := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, tc.want) {
				t.Fatalf("systemctl calls = %q, want %q", got, tc.want)
			}
		})
	}
}

// `discobox-provision apply` writes the heartbeat as the first line of its
// standard output, before anything else it does: a pool that placed this
// agent judges its apply's silence from the start, and cuts an apply that
// wrote nothing at all (#2319). Here its systemd never comes up, so apply
// fails at its first wait, having touched nothing of the host's.
func TestApplyWritesTheHeartbeatFirst(t *testing.T) {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("apply waits for no systemd where systemd is not running, and goes on to the host's own bundles")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\necho offline\nexit 1\n"), 0o755); err != nil { //nolint:gosec // G306: a test executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	savedTimeout := systemdReadyTimeout
	t.Cleanup(func() { systemdReadyTimeout = savedTimeout })
	systemdReadyTimeout = 300 * time.Millisecond
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	code := runProvisionCommand([]string{"apply"})
	os.Stdout = saved
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if code == 0 {
		t.Fatalf("apply exited 0 with a systemd that never came up; it wrote %q", out)
	}
	first, _, _ := strings.Cut(string(out), "\n")
	if !strings.HasPrefix(first, agentlayer.ApplyHeartbeat) {
		t.Fatalf("apply's first line = %q, want its heartbeat (%q)", first, agentlayer.ApplyHeartbeat)
	}
}

// Apply's heartbeat says so as it starts, then names the step apply is on
// at every beat, each line under agentlayer.ApplyHeartbeat, so whoever runs
// apply can tell a slow apply from a guest that stopped answering (#2319).
func TestApplyHeartbeatNamesItsStepUntilStopped(t *testing.T) {
	out := &lockedWriter{}
	setApplyStep("systemctl start " + agentlayer.WireInPlaceUnit)
	stop := startApplyHeartbeat(out, 10*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(out.String(), "\n") < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 3 {
		t.Fatalf("heartbeat wrote %q, want its start and at least two beats", out.String())
	}
	if want := agentlayer.ApplyHeartbeat + " every 10ms"; lines[0] != want {
		t.Fatalf("first line = %q, want %q", lines[0], want)
	}
	for _, line := range lines[1:] {
		if !strings.HasPrefix(line, agentlayer.ApplyHeartbeat+": systemctl start "+agentlayer.WireInPlaceUnit+", applying for ") {
			t.Fatalf("beat %q does not name the step apply is on", line)
		}
	}
	after := out.String()
	time.Sleep(30 * time.Millisecond)
	if out.String() != after {
		t.Fatal("the heartbeat went on after it was stopped")
	}
}

type lockedWriter struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lockedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
