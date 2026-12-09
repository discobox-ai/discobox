package poolruntime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pool-agent/provisioner"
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
