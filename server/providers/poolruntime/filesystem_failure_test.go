package poolruntime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pool-agent/provisioner"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// readOnlyGuest is a pool's box whose root went read-only: its copy fails
// as boxd's tar does there.
type readOnlyGuest struct {
	machine.Guest
	err error
}

func (g readOnlyGuest) CopyTo(_ context.Context, _ string, stream io.Reader) error {
	_, _ = io.Copy(io.Discard, stream)
	return g.err
}

// A step that fails on a filesystem gone read-only, or failing with I/O
// errors, says so before the tool's own words, which seldom do (tar's "File
// exists"); the tool's words and its exit stay (ADR 26-12-01-848 §4). Only
// what the error shows counts: an early line its tail no longer shows does
// not.
func TestErrorsFromAFailedFilesystemNameIt(t *testing.T) {
	const readOnly = "a filesystem in the pool's box is read-only"
	const ioErrors = "a filesystem in the pool's box fails with I/O errors"

	tarErr := errors.New("boxd: copy into /: exit 2: tar: ./var/lib/discobox/key: Cannot open: File exists\ntar: ./var/lib/discobox: Cannot mkdir: Read-only file system")
	err := PlaceBoxFiles(context.Background(), readOnlyGuest{err: tarErr}, BoxFile{Path: "/var/lib/discobox/key", Data: []byte("k")})
	if err == nil || !strings.HasPrefix(err.Error(), readOnly+": ") || !errors.Is(err, tarErr) {
		t.Fatalf("PlaceBoxFiles() on a read-only root = %v, want it named first, with tar's error kept", err)
	}

	exit := &provisioner.ExitError{Argv: []string{"discobox-agent", "provision", "apply"}, ExitCode: 125}
	err = provisionError("provision the pool's box", provisioner.Result{Stderr: []byte("cp: error reading '/etc/hosts': Input/output error\n")}, exit)
	var got *provisioner.ExitError
	if err == nil || !strings.HasPrefix(err.Error(), "provision the pool's box: "+ioErrors+": ") || !errors.As(err, &got) || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("provisionError() over I/O errors = %v, want them named, with the exit and what the command wrote kept", err)
	}

	err = provisionError("provision the pool's box", provisioner.Result{}, errors.New("tar: x: Cannot open: Read-only file system"))
	if err == nil || !strings.HasPrefix(err.Error(), "provision the pool's box: "+readOnly+": ") {
		t.Fatalf("provisionError() whose error names a read-only root = %v, want it named", err)
	}

	err = provisionError("provision the pool's box", provisioner.Result{Stderr: []byte("no space left on device")}, exit)
	if strings.Contains(err.Error(), "filesystem in the pool's box") {
		t.Fatalf("provisionError() over another failure = %v, want no root filesystem named", err)
	}
	early := "warning: /sys/x: Read-only file system\n" + strings.Repeat("progress\n", 30) + "apply failed"
	err = provisionError("provision the pool's box", provisioner.Result{Stderr: []byte(early)}, exit)
	if strings.Contains(err.Error(), readOnly) {
		t.Fatalf("provisionError() whose read-only line is past its shown tail = %v, want no filesystem named", err)
	}
	if err := PlaceBoxFiles(context.Background(), readOnlyGuest{}, BoxFile{Path: "/x", Data: []byte("x")}); err != nil {
		t.Fatalf("PlaceBoxFiles() that succeeds = %v", err)
	}
}

// Only a failure placing the box's own tree on a filesystem that refuses
// it is the host's (ADR 26-12-08-241 §3): a command whose output shows the
// same words may have written to a mount it made read-only itself, and a
// placement that failed for another reason is not the filesystem's. The
// mark leaves the error's text as it was.
func TestOnlyAFilesystemRefusingTheBoxsTreeIsTheHosts(t *testing.T) {
	tarErr := errors.New("boxd: copy into /: exit 2: tar: opt/discobox/bundles: Cannot mkdir: Read-only file system")
	identity, err := provisioner.Provision(context.Background(), readOnlyGuest{err: tarErr}, provisioner.Plan{
		Dir: "/", Tree: strings.NewReader(""), Command: machine.ExecRequest{Argv: []string{"discobox-agent", "provision", "identity"}},
	})
	err = provisionError("make the pool's identity", identity, err)
	if !errors.Is(err, sandbox.ErrPoolHostFilesystem) || !errors.Is(err, tarErr) {
		t.Fatalf("provisionError() over a refused tree = %v, want the host's, with tar's error kept", err)
	}
	if want := "make the pool's identity: a filesystem in the pool's box is read-only: place the tree in /: " + tarErr.Error(); err.Error() != want {
		t.Fatalf("message = %q, want %q", err, want)
	}
	if err := PlaceBoxFiles(context.Background(), readOnlyGuest{err: tarErr}, BoxFile{Path: "/x", Data: []byte("x")}); !errors.Is(err, sandbox.ErrPoolHostFilesystem) {
		t.Fatalf("PlaceBoxFiles() on a read-only root = %v, want the host's", err)
	}

	exit := &provisioner.ExitError{Argv: []string{"discobox-agent", "provision", "apply"}, ExitCode: 1}
	err = provisionError("provision the pool's box", provisioner.Result{Stderr: []byte("buildkitd: mkdir /run/netns/x: Read-only file system\n")}, exit)
	if errors.Is(err, sandbox.ErrPoolHostFilesystem) {
		t.Fatalf("provisionError() over a step's output = %v, want it not the host's", err)
	}
	err = provisionError("make the pool's identity", provisioner.Result{}, &provisioner.PlaceError{Dir: "/", Err: errors.New("boxd: copy into /: connection reset")})
	if errors.Is(err, sandbox.ErrPoolHostFilesystem) {
		t.Fatalf("provisionError() over a copy that failed otherwise = %v, want it not the host's", err)
	}
}
