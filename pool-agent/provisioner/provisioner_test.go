package provisioner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pool-agent/vmtest"
)

// TestMain lets this binary be the two processes the engine starts for a
// fake machine: its guest's agent, as `disco-vm guest` is, and its shim.
func TestMain(m *testing.M) {
	vmtest.RunFakeGuestIfInvoked()
	os.Exit(m.Run())
}

// fakeMachine boots a machine of disco-vm's fake driver from its base, as a
// sandbox's or a pool's machine boots a driver's base, and returns its guest
// operations.
func fakeMachine(t *testing.T) machine.Guest {
	t.Helper()
	e, err := engine.Open(vmtest.FakeDriver(t, t.TempDir(), "provisioner-test", nil, nil), "provisioner-test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	inst, err := e.Create(ctx, engine.CreateOptions{Name: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, inst, engine.StartOptions{Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Remove(context.Background(), inst, true) })
	g, err := e.Guest(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

const secret = "key-0123456789abcdef"

// tree is a tar of files, each path to its contents; a path ending in "/" is
// a directory, and a mode is 0o755 for a path under bin/ and 0o600 otherwise.
func tree(t *testing.T, files map[string]string, order ...string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range order {
		header := &tar.Header{Name: name, Mode: 0o600, Typeflag: tar.TypeReg, Size: int64(len(files[name]))}
		switch {
		case strings.HasSuffix(name, "/"):
			header.Typeflag, header.Mode, header.Size = tar.TypeDir, 0o755, 0
		case strings.Contains(name, "bin/"):
			header.Mode = 0o755
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// installScript stands in for an agent's `install`: it reads the key placed
// beside it, and links and records what it installed only when that has
// changed, so a second run with the same tree is a no-op that says so.
const installScript = `#!/bin/sh
set -eu
root="${DISCO_VM_GUEST_ROOT:-}"
[ -s "$root/etc/agent/key" ] || { echo "no key" >&2; exit 2; }
if [ -e "$root/var/lib/agent/installed" ]; then
	echo "already installed"
	exit 0
fi
mkdir -p "$root/var/lib/agent"
echo v1 > "$root/var/lib/agent/installed"
echo "installed v1"
`

// agentTree is a bundle's tree and a root-only key beside it, placed at the
// guest's root.
func agentTree(t *testing.T) io.Reader {
	t.Helper()
	files := map[string]string{
		"opt/agent/bin/install": installScript,
		"etc/agent/key":         secret,
	}
	return tree(t, files, "opt/", "opt/agent/", "opt/agent/bin/", "opt/agent/bin/install", "etc/", "etc/agent/", "etc/agent/key")
}

func installPlan(t *testing.T) Plan {
	t.Helper()
	return Plan{
		Dir:  "/",
		Tree: agentTree(t),
		// The fake guest runs commands on the host, with its root named in
		// the environment; a real one runs /opt/agent/bin/install.
		Command: machine.ExecRequest{Argv: []string{"sh", "-c", `exec "$DISCO_VM_GUEST_ROOT/opt/agent/bin/install"`}},
	}
}

// readGuestFile reads one file from the machine through disco-vm's copy.
func readGuestFile(t *testing.T, g machine.Guest, path string) (string, int64) {
	t.Helper()
	rc, err := g.CopyFrom(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	header, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	return string(data), header.Mode
}

// The issue's done-when: against disco-vm's fake driver, a tree is placed and
// a command run, and a second run is a no-op.
func TestProvisionPlacesTreeAndRunsCommandOnce(t *testing.T) {
	g := fakeMachine(t)
	ctx := context.Background()

	result, err := Provision(ctx, g, installPlan(t))
	if err != nil {
		t.Fatalf("provision: %v (stderr %q)", err, result.Stderr)
	}
	if result.ExitCode != 0 || string(result.Stdout) != "installed v1\n" || len(result.Stderr) != 0 {
		t.Fatalf("first run = %+v", result)
	}
	if key, mode := readGuestFile(t, g, "/etc/agent/key"); key != secret || mode&0o777 != 0o600 {
		t.Fatalf("placed key = %q, mode %o", key, mode)
	}
	if _, mode := readGuestFile(t, g, "/opt/agent/bin/install"); mode&0o100 == 0 {
		t.Fatalf("placed install is not executable: mode %o", mode)
	}
	installed, _ := readGuestFile(t, g, "/var/lib/agent/installed")

	result, err = Provision(ctx, g, installPlan(t))
	if err != nil {
		t.Fatalf("second provision: %v (stderr %q)", err, result.Stderr)
	}
	if string(result.Stdout) != "already installed\n" {
		t.Fatalf("second run = %+v, want a no-op", result)
	}
	if again, _ := readGuestFile(t, g, "/var/lib/agent/installed"); again != installed {
		t.Fatalf("second run changed what was installed: %q, was %q", again, installed)
	}
}

// The issue's done-when: a failing command's exit code and stderr come back,
// and the error names neither the key nor anything else the tree placed.
func TestProvisionReportsAFailingCommand(t *testing.T) {
	g := fakeMachine(t)
	plan := installPlan(t)
	plan.Command.Argv = []string{"sh", "-c", `echo "partial" ; echo "unit failed to start" >&2 ; exit 3`}

	result, err := Provision(context.Background(), g, plan)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 3 {
		t.Fatalf("err = %v, want an exit error with status 3", err)
	}
	if result.ExitCode != 3 || string(result.Stderr) != "unit failed to start\n" || string(result.Stdout) != "partial\n" {
		t.Fatalf("result = %+v", result)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error %q names the placed key", err)
	}
}

// A command that hangs past its deadline still returns what it wrote, which
// is where it says what it waits on.
func TestProvisionKeepsAHungCommandsOutput(t *testing.T) {
	g := fakeMachine(t)
	plan := installPlan(t)
	plan.Command.Argv = []string{"sh", "-c", `echo "waiting for the unit" >&2; exec sleep 60`}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result, err := Provision(ctx, g, plan)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if result.ExitCode != -1 || string(result.Stderr) != "waiting for the unit\n" {
		t.Fatalf("result = %+v", result)
	}
}

// A watch is written what the command writes to either stream as it
// arrives, while the command still runs, and the Result keeps it all the
// same.
func TestProvisionWatchSeesOutputAsItArrives(t *testing.T) {
	g := fakeMachine(t)
	plan := installPlan(t)
	plan.Command.Argv = []string{"sh", "-c", `echo beat; echo said >&2; exec sleep 60`}
	watch := &lockedBuffer{}
	plan.Watch = watch
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Result, 1)
	go func() {
		result, _ := Provision(ctx, g, plan)
		done <- result
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(watch.String(), "beat\n") || !strings.Contains(watch.String(), "said\n") {
		if time.Now().After(deadline) {
			t.Fatalf("watch saw %q while the command ran, want both streams", watch.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	result := <-done
	if string(result.Stdout) != "beat\n" || string(result.Stderr) != "said\n" {
		t.Fatalf("result = %+v, want what the watch saw too", result)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A tree that cannot be placed fails before anything runs, and its error does
// not carry the tree's contents.
func TestProvisionRefusedCopyNamesNoSecret(t *testing.T) {
	g := fakeMachine(t)
	if _, err := Provision(context.Background(), g, installPlan(t)); err != nil {
		t.Fatal(err)
	}
	// A directory where the tree has a file: the copy cannot replace it.
	plan := installPlan(t)
	plan.Tree = tree(t, map[string]string{"etc/agent/key/": "", "etc/agent/key/x": secret}, "etc/agent/key/", "etc/agent/key/x")
	plan.Command.Argv = []string{"sh", "-c", `echo ran > "$DISCO_VM_GUEST_ROOT/ran"`}

	_, err := Provision(context.Background(), g, plan)
	if err == nil {
		t.Fatal("provision placed a directory over a file")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error %q names the placed key", err)
	}
	if _, err := g.CopyFrom(context.Background(), "/ran"); err == nil {
		t.Fatal("the command ran after the tree failed to place")
	}
}

func TestProvisionRefusesAnIncompletePlan(t *testing.T) {
	cmd := machine.ExecRequest{Argv: []string{"true"}}
	for name, plan := range map[string]Plan{
		"no dir":     {Tree: strings.NewReader(""), Command: cmd},
		"no tree":    {Dir: "/", Command: cmd},
		"no command": {Dir: "/", Tree: strings.NewReader("")},
	} {
		if _, err := Provision(context.Background(), nil, plan); err == nil {
			t.Errorf("%s: provisioned", name)
		}
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	var b tailBuffer
	big := strings.Repeat("a", outputLimit)
	_, _ = b.Write([]byte(big))
	_, _ = b.Write([]byte("tail"))
	got := b.Bytes()
	if len(got) != outputLimit || !strings.HasSuffix(string(got), "tail") {
		t.Fatalf("kept %d bytes ending %q", len(got), got[len(got)-8:])
	}
	_, _ = b.Write([]byte(big + "end"))
	if got := b.Bytes(); len(got) != outputLimit || !strings.HasSuffix(string(got), "end") {
		t.Fatalf("kept %d bytes after a write longer than the limit", len(got))
	}
}

// exitGuest is a guest whose every command exits with code, writing stderr.
type exitGuest struct {
	machine.Guest
	code   int
	stderr string
	argv   [][]string
}

func (g *exitGuest) Exec(_ context.Context, req machine.ExecRequest) (machine.Process, error) {
	g.argv = append(g.argv, req.Argv)
	return &exitProcess{code: g.code, stderr: g.stderr}, nil
}

type exitProcess struct {
	code   int
	stderr string
}

func (p *exitProcess) Write(b []byte) (int, error) { return len(b), nil }
func (p *exitProcess) CloseStdin() error           { return nil }
func (p *exitProcess) Close() error                { return nil }
func (p *exitProcess) Wait(_, stderr io.Writer) (int, error) {
	_, _ = io.WriteString(stderr, p.stderr)
	return p.code, nil
}

// A base without systemd is refused naming what it lacks, before anything
// is placed; one with it is not; a guest that cannot answer says so, rather
// than being taken for one without (ADR 26-11-16-619 §4).
func TestRequireSystemd(t *testing.T) {
	ctx := context.Background()
	if err := RequireSystemd(ctx, &exitGuest{code: 0}); err != nil {
		t.Fatalf("a guest with systemd: %v", err)
	}
	missing := &exitGuest{code: 1}
	err := RequireSystemd(ctx, missing)
	if !errors.Is(err, ErrNoSystemd) || !strings.Contains(err.Error(), SystemdPath) {
		t.Fatalf("a base without systemd: %v, want ErrNoSystemd naming %s", err, SystemdPath)
	}
	if len(missing.argv) != 1 || !slices.Contains(missing.argv[0], SystemdPath) || !slices.Contains(missing.argv[0], UsrSystemdPath) {
		t.Fatalf("asked %v, want one look for %s or %s", missing.argv, SystemdPath, UsrSystemdPath)
	}
	err = RequireSystemd(ctx, &exitGuest{code: 125, stderr: "systemd is not running in the guest\n"})
	if err == nil || errors.Is(err, ErrNoSystemd) || !strings.Contains(err.Error(), "systemd is not running") {
		t.Fatalf("a guest that cannot answer: %v, want its own error", err)
	}
}

// A directory an earlier copy left 0700, as root's tar cut short leaves one
// it found (#1990), gets back the read and search bits the tree's entry
// states when the tree is placed again; one whose entry states none for
// others keeps the mode the machine has, and a file is left alone.
func TestPlaceRestoresTheModesItsDirectoriesState(t *testing.T) {
	g := fakeMachine(t)
	ctx := context.Background()
	place := func() {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, h := range []*tar.Header{
			{Name: "opt/", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "opt/agent/", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "opt/private/", Typeflag: tar.TypeDir, Mode: 0o700},
			{Name: "opt/agent/tool", Typeflag: tar.TypeReg, Mode: 0o600},
		} {
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := Place(ctx, g, "/", &buf, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	place()
	// What a copy cut short leaves, and a directory its owner opened up.
	var stderr bytes.Buffer
	chmod := []string{"sh", "-c", "chmod 700 opt/agent opt && chmod 750 opt/private"}
	if code, err := machine.Run(ctx, g, machine.ExecRequest{Argv: chmod, Dir: "/"}, nil, io.Discard, &stderr); err != nil || code != 0 {
		t.Fatalf("chmod: %d, %v: %s", code, err, &stderr)
	}
	place()
	for path, want := range map[string]int64{"/opt": 0o755, "/opt/agent": 0o755, "/opt/private": 0o750} {
		if _, mode := readGuestDirMode(t, g, path); mode&0o777 != want {
			t.Errorf("%s: mode %o, want %o", path, mode&0o777, want)
		}
	}
	if _, mode := readGuestFile(t, g, "/opt/agent/tool"); mode&0o777 != 0o600 {
		t.Errorf("tool: mode %o, want it left 0600", mode&0o777)
	}
}

// readGuestDirMode reads the mode of the directory at path through disco-vm's
// copy, from its own entry, the first of its tar.
func readGuestDirMode(t *testing.T, g machine.Guest, path string) (string, int64) {
	t.Helper()
	rc, err := g.CopyFrom(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	header, err := tar.NewReader(rc).Next()
	if err != nil {
		t.Fatal(err)
	}
	return header.Name, header.Mode
}

// What the restore is asked to do is each directory the tree names, with
// the bits its entry states, and nothing outside the copy's directory; a
// copy that fails restores nothing.
func TestPlaceRestoresOnlyTheTreesDirectories(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "etc/discobox/tls/", Typeflag: tar.TypeDir, Mode: 0o750},
		{Name: "etc/secret/", Typeflag: tar.TypeDir, Mode: 0o700},
		{Name: "../escape/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "/abs/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "etc/file", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = tw.Write([]byte("data"))
	_ = tw.Close()
	size := buf.Len()
	g := &copyGuest{exitGuest: exitGuest{}}
	if err := Place(context.Background(), g, "/", &buf, t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
	// One restore for each mode the tree states, in the order it first
	// states it, its directories on the restore's standard input.
	wantModes := []string{"u+rx,g+rx,o+rx", "u+rx,g+rx", "u+rx"}
	wantPaths := []string{"./etc\x00", "./etc/discobox/tls\x00", "./etc/secret\x00"}
	if len(g.argv) != len(wantModes) {
		t.Fatalf("ran %v, want a restore for each of %q", g.argv, wantModes)
	}
	for i, argv := range g.argv {
		if want := []string{"/bin/sh", "-c", RestoreDirModes, "sh", wantModes[i]}; !slices.Equal(argv, want) {
			t.Errorf("restore %d = %q, want %q", i, argv, want)
		}
		if got := g.stdin(i); got != wantPaths[i] {
			t.Errorf("restore %d read %q, want %q", i, got, wantPaths[i])
		}
	}
	if g.copied != size {
		t.Fatalf("copied %d bytes of %d", g.copied, size)
	}

	failing := &copyGuest{fail: errors.New("copy cut short")}
	if err := Place(context.Background(), failing, "/", tree(t, map[string]string{}, "opt/"), "", nil); err == nil || len(failing.argv) != 0 {
		t.Fatalf("a failed copy: %v, ran %v; want its error and no restore", err, failing.argv)
	}
}

// copyGuest reads a copy whole, or fails it at once, and runs every command
// as exitGuest does, keeping what each read on its standard input.
type copyGuest struct {
	exitGuest
	copied int
	fail   error
	stdins []*stdinProcess
}

func (g *copyGuest) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	process, err := g.exitGuest.Exec(ctx, req)
	if err != nil {
		return nil, err
	}
	p := &stdinProcess{Process: process, closed: make(chan struct{})}
	g.stdins = append(g.stdins, p)
	return p, nil
}

// stdin is what the i'th command read on its standard input.
func (g *copyGuest) stdin(i int) string { return g.stdins[i].stdin.String() }

// stdinProcess keeps what is written to its process's standard input, and
// ends only once that is closed, as a process reading it to its end does.
type stdinProcess struct {
	machine.Process
	stdin  strings.Builder
	closed chan struct{}
}

func (p *stdinProcess) Write(b []byte) (int, error) { return p.stdin.Write(b) }

func (p *stdinProcess) CloseStdin() error {
	close(p.closed)
	return nil
}

func (p *stdinProcess) Wait(stdout, stderr io.Writer) (int, error) {
	<-p.closed
	return p.Process.Wait(stdout, stderr)
}

func (g *copyGuest) CopyTo(_ context.Context, _ string, r io.Reader) error {
	if g.fail != nil {
		return g.fail
	}
	n, err := io.Copy(io.Discard, r)
	g.copied += int(n)
	return err
}

// A tree whose directories, named together, pass the guest's limit on a
// command's arguments -- an imported workspace's -- is placed and its modes
// restored: the restore reads them on its standard input. Named as arguments,
// the restore could not even be run.
func TestPlaceRestoresATreeOfMoreDirectoriesThanArgumentsHold(t *testing.T) {
	g := fakeMachine(t)
	ctx := context.Background()
	// Linux holds at most 2 MiB of a command's arguments by default; these
	// names are over 3 MiB.
	const dirs = 24000
	segment := strings.Repeat("d", 120)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(h *tar.Header) {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	write(&tar.Header{Name: "work/", Typeflag: tar.TypeDir, Mode: 0o755})
	for i := range dirs {
		write(&tar.Header{Name: fmt.Sprintf("work/%s-%05d/", segment, i), Typeflag: tar.TypeDir, Mode: 0o755})
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Place(ctx, g, "/", bytes.NewReader(buf.Bytes()), "", nil); err != nil {
		t.Fatal(err)
	}
	last := fmt.Sprintf("/work/%s-%05d", segment, dirs-1)
	var stderr bytes.Buffer
	chmod := []string{"sh", "-c", "chmod 700 ./" + last}
	if code, err := machine.Run(ctx, g, machine.ExecRequest{Argv: chmod, Dir: "/"}, nil, io.Discard, &stderr); err != nil || code != 0 {
		t.Fatalf("chmod: %d, %v: %s", code, err, &stderr)
	}
	if err := Place(ctx, g, "/", bytes.NewReader(buf.Bytes()), "", nil); err != nil {
		t.Fatal(err)
	}
	if _, mode := readGuestDirMode(t, g, last); mode&0o777 != 0o755 {
		t.Fatalf("%s: mode %o, want 0755 restored", last, mode&0o777)
	}
}

// The guest's copy owns what it unpacks by root: Place gives each entry
// owned by anyone else its uid:gid back, one run for each owner in the order
// the tree first states it, its paths on the run's standard input, before
// the modes. Root's entries need none.
func TestPlaceGivesEachEntryItsOwnerBack(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: "home/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "home/dev/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: 1000, Gid: 1000},
		{Name: "home/dev/-notes", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 1000, Gid: 1000},
		{Name: "home/dev/link", Typeflag: tar.TypeSymlink, Linkname: "/etc", Uid: 1000, Gid: 1000},
		{Name: "home/dev/shared", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 1000, Gid: 50},
		{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 1000, Gid: 1000},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	g := &copyGuest{exitGuest: exitGuest{}}
	spool := t.TempDir()
	if err := Place(context.Background(), g, "/", &buf, spool, nil); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(spool); len(left) != 0 {
		t.Errorf("the spool kept %v, want the owners' paths removed", left)
	}
	want := []struct {
		argv  []string
		stdin string
	}{
		{[]string{"/bin/sh", "-c", RestoreOwners, "sh", "1000:1000"}, "./home/dev\x00./home/dev/-notes\x00./home/dev/link\x00"},
		{[]string{"/bin/sh", "-c", RestoreOwners, "sh", "1000:50"}, "./home/dev/shared\x00"},
		{[]string{"/bin/sh", "-c", RestoreDirModes, "sh", "u+rx,g+rx,o+rx"}, "./home\x00"},
		{[]string{"/bin/sh", "-c", RestoreDirModes, "sh", "u+rx"}, "./home/dev\x00"},
	}
	if len(g.argv) != len(want) {
		t.Fatalf("ran %q, want %d runs", g.argv, len(want))
	}
	for i, w := range want {
		if !slices.Equal(g.argv[i], w.argv) {
			t.Errorf("run %d = %q, want %q", i, g.argv[i], w.argv)
		}
		if got := g.stdin(i); got != w.stdin {
			t.Errorf("run %d read %q, want %q", i, got, w.stdin)
		}
	}
}

// A progress is written every byte Place gives the guest: the tree, then
// each restore's paths. A placement as large as a box's tree is judged by
// it, through its copy and through the restores after it.
func TestPlaceProgressIsEveryByteTheGuestTakes(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: "home/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "home/dev/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: 1000, Gid: 1000},
		{Name: "home/dev/notes", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 1000, Gid: 1000},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	tree := bytes.Clone(buf.Bytes())
	g := &copyGuest{exitGuest: exitGuest{}}
	var progress bytes.Buffer
	if err := Place(context.Background(), g, "/", &buf, t.TempDir(), &progress); err != nil {
		t.Fatal(err)
	}
	want := string(tree)
	for i := range g.argv {
		want += g.stdin(i)
	}
	if len(g.argv) < 2 || progress.String() != want {
		t.Fatalf("progress = %d bytes, want the tree's %d and the %d restores' paths, %d in all", progress.Len(), len(tree), len(g.argv), len(want))
	}
}

// Each owner is a file the pool agent holds open and a run in the guest, so a
// tree that states more than MaxTreeOwners is refused, before anything is
// given an owner, and keeps nothing in the spool.
func TestPlaceRefusesATreeOfMoreOwnersThanItKeeps(t *testing.T) {
	for _, owners := range []int{MaxTreeOwners, MaxTreeOwners + 1} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for i := range owners {
			if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("f%d", i), Typeflag: tar.TypeReg, Mode: 0o644, Uid: 1000 + i, Gid: 1000}); err != nil {
				t.Fatal(err)
			}
		}
		_ = tw.Close()
		g := &copyGuest{exitGuest: exitGuest{}}
		spool := t.TempDir()
		err := Place(context.Background(), g, "/", &buf, spool, nil)
		if left, _ := os.ReadDir(spool); len(left) != 0 {
			t.Errorf("%d owners: the spool kept %d files", owners, len(left))
		}
		if owners <= MaxTreeOwners {
			if err != nil || len(g.argv) != owners {
				t.Errorf("%d owners: %v, ran %d; want each given back", owners, err, len(g.argv))
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "owners other than root") || len(g.argv) != 0 {
			t.Errorf("%d owners: %v, ran %d; want the tree refused and nothing run", owners, err, len(g.argv))
		}
	}
}

// With no spool, Place keeps no owner's paths anywhere: a tree that states an
// owner other than root is refused, never spooled to the system's temporary
// directory, which on a pool machine is memory.
func TestPlaceWithNoSpoolRefusesATreeOfAnotherOwner(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "home/dev/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000, Gid: 1000})
	_ = tw.Close()
	g := &copyGuest{exitGuest: exitGuest{}}
	if err := Place(context.Background(), g, "/", &buf, "", nil); err == nil || !strings.Contains(err.Error(), "no spool") || len(g.argv) != 0 {
		t.Fatalf("err = %v, ran %v; want the tree refused and nothing run", err, g.argv)
	}
}
