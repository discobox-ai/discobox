package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Mount namespaces, and nsenter that enters one, are Linux's alone: the
// snapshot command runs in a Linux box, and these stand in a shell script
// for nsenter.

// nsLinks makes the two /proc mount-namespace links the snapshot command
// compares, naming self and init.
func nsLinks(t *testing.T, self, init string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	selfNS, initNS := filepath.Join(dir, "self"), filepath.Join(dir, "init")
	if err := os.Symlink(self, selfNS); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(init, initNS); err != nil {
		t.Fatal(err)
	}
	return selfNS, initNS
}

// A taker's exec in a mount namespace of its own, as boxd runs every exec, is
// run again in systemd's, so the tmpfs it mounts over the snapshot's
// directory, and the bridge config it writes there, are the ones the units
// it starts see (#1197). One already there, or in a box whose init is not
// systemd, runs where it is.
func TestTheSnapshotCommandRunsInSystemdsMountNamespace(t *testing.T) {
	bin := t.TempDir()
	nsenter := filepath.Join(bin, "nsenter")
	if err := os.WriteFile(nsenter, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	ctx := context.Background()

	selfNS, initNS := nsLinks(t, "mnt:[4026532075]", "mnt:[4026532073]")
	cmd, err := inInitMountNamespace(ctx, true, selfNS, initNS)
	if err != nil || cmd == nil {
		t.Fatalf("a private namespace: %v, %v; want the command run again", cmd, err)
	}
	agent, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{nsenter, "--target", "1", "--mount", "--", agent, "snapshot"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("runs %q, want %q", cmd.Args, want)
	}

	if cmd, err := inInitMountNamespace(ctx, false, selfNS, initNS); err != nil || cmd != nil {
		t.Errorf("init is not systemd: %v, %v; want it run where it is", cmd, err)
	}
	sameSelf, sameInit := nsLinks(t, "mnt:[4026532073]", "mnt:[4026532073]")
	if cmd, err := inInitMountNamespace(ctx, true, sameSelf, sameInit); err != nil || cmd != nil {
		t.Errorf("systemd's namespace already: %v, %v; want it run where it is", cmd, err)
	}

	t.Setenv("PATH", t.TempDir())
	if _, err := inInitMountNamespace(ctx, true, selfNS, initNS); err == nil || !strings.Contains(err.Error(), "no nsenter") {
		t.Errorf("no nsenter: %v; want it refused, saying so", err)
	}
	if _, err := inInitMountNamespace(ctx, true, filepath.Join(t.TempDir(), "missing"), initNS); err == nil {
		t.Error("an unreadable namespace was taken for systemd's")
	}
}

// The command run again is the build's result: its exit status, with the
// plan on its standard input.
func TestTheSnapshotCommandRunAgainIsTheResult(t *testing.T) {
	bin := t.TempDir()
	nsenter := filepath.Join(bin, "nsenter")
	// The stand-in reads the plan and exits with the status it names.
	if err := os.WriteFile(nsenter, []byte("#!/bin/sh\nread status\nexit \"$status\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{0, 1, 3} {
		plan := filepath.Join(t.TempDir(), "plan")
		if err := os.WriteFile(plan, []byte(strconv.Itoa(status)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stdin, err := os.Open(plan)
		if err != nil {
			t.Fatal(err)
		}
		cmd := enterCommand(context.Background(), nsenter, "/agent")
		cmd.Stdin = stdin
		if got := runEntered(cmd); got != status {
			t.Errorf("exit %d was reported as %d", status, got)
		}
		_ = stdin.Close()
	}
}

// A systemd that says "stopping" is going away and refuses the next
// systemctl once it has, so apply's wait for the bus waits it out, for the
// systemd that runs after it (#2443). A wait that ends names the last state
// systemd said.
func TestApplysWaitForTheBusWaitsOutAStoppingSystemd(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	// A systemd stopping for its first two calls, then gone for one, then
	// running.
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
case "$(wc -l < ` + calls + `)" in
1|2) echo stopping ;;
3) echo "Failed to connect to system scope bus via local transport: Connection refused" >&2; exit 1 ;;
*) echo running ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: a test executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Bounded, so a stub that never says a state fails the test rather
	// than hang it.
	waitCtx, cancelWait := context.WithTimeout(t.Context(), time.Minute)
	defer cancelWait()
	if err := awaitSystemdBus(waitCtx); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(calls); strings.Count(string(raw), "\n") != 4 {
		t.Fatalf("the wait returned before systemd ran again; systemctl was called with:\n%s", raw)
	}

	always := "#!/bin/sh\necho stopping\n"
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(always), 0o755); err != nil { //nolint:gosec // G306: a test executable.
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := awaitSystemdBus(ctx); err == nil || !strings.Contains(err.Error(), `last said "stopping"`) {
		t.Fatalf("a wait that ended on a stopping systemd = %v, want it to name that state", err)
	}
}
