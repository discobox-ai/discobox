// Package provisioner provisions a disco-vm machine: it places a tree in the
// machine with disco-vm's copy and runs one command there with its exec (ADR
// 26-10-23-551 §3). The VM provider runs it once per pool machine, the pool
// agent once per sandbox machine, and the server's machine seam for a local
// driver once per sandbox; each brings its own tree and command.
package provisioner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/discobox-ai/vm/pkg/machine"
)

// outputLimit is how much of each of a command's streams a Result keeps: the
// end of it, which is where a failing command says why.
const outputLimit = 64 << 10

// Plan is what a machine is provisioned with.
type Plan struct {
	// Dir is the guest directory Tree is unpacked into. An entry's path is
	// relative to it, so a tree of absolute guest paths is placed at "/".
	Dir string
	// Tree is a tar stream. It may hold secrets (a key, a credential):
	// nothing of its contents is put in an error.
	Tree io.Reader
	// Command runs once the tree is placed. It must not ask for a TTY, which
	// would merge its stderr into its stdout. Its argv is named in errors, so
	// a secret goes in the tree or Stdin, never in the command.
	Command machine.ExecRequest
	// Stdin is the command's standard input; nil is none. What only the
	// command may read, and nothing may keep, goes here rather than in the
	// tree, which is written to the machine's disk.
	Stdin io.Reader
	// Stdout, when set, is handed the command's standard output as it comes,
	// besides the tail its Result keeps: a caller that reads the command's
	// progress reads it here.
	Stdout io.Writer
}

// Result is what the command reported: its exit code and the last
// outputLimit bytes of each of its streams.
type Result struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

// ExitError is a command that ran and exited non-zero. Its message names the
// command and its exit code alone; what the command wrote is in the Result
// returned beside it, for the caller to report.
type ExitError struct {
	Argv     []string
	ExitCode int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("%s exited with status %d", strings.Join(e.Argv, " "), e.ExitCode)
}

// Provision places plan's tree in the machine and runs its command. A placed
// file is overwritten rather than refused, so Provision is as idempotent as
// its command is: running it twice with a command that is a no-op the second
// time leaves the machine as the first left it.
//
// A command that exits non-zero returns its Result with an *ExitError. A
// command that never reported an exit code — ctx ended while it ran, or the
// exec stream broke — returns what it wrote until then, with ExitCode -1 and
// that error, since a hung command's output is where it says what it waits
// on. A tree that fails to place runs nothing, and returns no Result.
func Provision(ctx context.Context, guest machine.Guest, plan Plan) (Result, error) {
	switch {
	case plan.Dir == "":
		return Result{}, errors.New("provision a machine: no directory to place the tree in")
	case plan.Tree == nil:
		return Result{}, errors.New("provision a machine: no tree to place")
	case len(plan.Command.Argv) == 0:
		return Result{}, errors.New("provision a machine: no command to run")
	case plan.Command.TTY:
		return Result{}, errors.New("provision a machine: the command cannot run on a TTY")
	}
	if err := Place(ctx, guest, plan.Dir, plan.Tree); err != nil {
		return Result{}, err
	}
	return Run(ctx, guest, plan.Command, plan.Stdin, plan.Stdout)
}

// PlaceError is Place failing: the copy of its tree, or the restore of the
// modes of the directories it placed. A caller that must tell a tree the
// machine refused from a command that failed reads it (ADR 26-12-08-241 §3).
type PlaceError struct {
	Dir string
	Err error
}

func (e *PlaceError) Error() string {
	return fmt.Sprintf("place the tree in %s: %v", e.Dir, e.Err)
}

func (e *PlaceError) Unwrap() error { return e.Err }

// Place copies tree, a tar stream, into the machine at dir with the guest's
// copy, then gives each directory the tree names that is already in the
// machine back the read and search bits its entry states.
//
// A copy is root's tar with --no-overwrite-dir (disco-vm's archil and boxd
// guests), and GNU tar run by root sets each directory it names that is
// already there to 0700 while it extracts, putting the old mode back only
// when it finishes. A copy cut short leaves it 0700, and every later copy
// keeps the mode it finds: a box's /opt was left so, and every platform tool
// with it out of the sandbox user's reach (#1990). The bits a tree states are
// what its maker meant everyone to have, so the next placement puts them back
// whatever an earlier one left. Nothing is taken away, and a directory whose
// entry states none for others stays as the machine has it.
func Place(ctx context.Context, guest machine.Guest, dir string, tree io.Reader) error {
	scan := scanDirs(tree)
	err := guest.CopyTo(ctx, dir, scan.tree)
	dirs := scan.finish()
	if err != nil {
		return &PlaceError{Dir: dir, Err: err}
	}
	if len(dirs) == 0 {
		return nil
	}
	argv := append([]string{"/bin/sh", "-c", RestoreDirModes, "sh"}, dirs...)
	var stderr tailBuffer
	code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: argv, Dir: dir}, nil, io.Discard, &stderr)
	switch {
	case err != nil:
		return &PlaceError{Dir: dir, Err: fmt.Errorf("restore the modes of the directories placed: %w", err)}
	case code != 0:
		return &PlaceError{Dir: dir, Err: fmt.Errorf("restore the modes of the directories placed: exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))}
	}
	return nil
}

// RestoreDirModes is the script Place runs after a copy, as root. It takes
// pairs of a chmod mode and a path relative to its directory, and adds the
// mode to each path that is a directory, never following a link. A path the tree named but the copy did not reach is not
// there, and is skipped.
const RestoreDirModes = `while [ $# -ge 2 ]; do
	if [ -d "./$2" ] && [ ! -h "./$2" ]; then chmod "$1" "./$2" || exit; fi
	shift 2
done`

// dirScan reads the directories a tar stream names as it is copied.
type dirScan struct {
	tree io.Reader
	w    *io.PipeWriter
	done chan struct{}
	// dirs is RestoreDirModes's arguments: a mode and a path for each.
	dirs []string
}

// scanDirs passes tree through, reading its headers beside the copy: a tree
// can be large (an agent layer), so it is never held whole.
func scanDirs(tree io.Reader) *dirScan {
	r, w := io.Pipe()
	s := &dirScan{tree: io.TeeReader(tree, w), w: w, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		tr := tar.NewReader(r)
		for {
			header, err := tr.Next()
			if err != nil {
				break
			}
			if header.Typeflag != tar.TypeDir {
				continue
			}
			name := path.Clean(header.Name)
			mode := readSearchBits(header.Mode)
			if mode == "" || name == "." || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
				continue
			}
			s.dirs = append(s.dirs, mode, name)
		}
		// What the copy reads past the tar's end, or after a header the
		// reader refused, is drained, so the copy never waits on the scan.
		_, _ = io.Copy(io.Discard, r)
	}()
	return s
}

// finish ends the scan once the copy is done, and returns what it read.
func (s *dirScan) finish() []string {
	_ = s.w.Close()
	<-s.done
	return s.dirs
}

// readSearchBits is the chmod mode that adds mode's read and search bits,
// "" where it states none.
func readSearchBits(mode int64) string {
	var parts []string
	for i, who := range []string{"u", "g", "o"} {
		shift := 6 - 3*i
		bits := ""
		if mode>>shift&0o4 != 0 {
			bits += "r"
		}
		if mode>>shift&0o1 != 0 {
			bits += "x"
		}
		if bits != "" {
			parts = append(parts, who+"+"+bits)
		}
	}
	return strings.Join(parts, ",")
}

// Run runs command in the machine, with stdin as its standard input (nil is
// none), handing its standard output to stdout as it comes when that is set,
// and reports as Provision does: a non-zero exit is its Result with an
// *ExitError, and one that never reported an exit code is what it wrote
// until then, with ExitCode -1. The command must not ask for a TTY.
func Run(ctx context.Context, guest machine.Guest, command machine.ExecRequest, stdin io.Reader, stdout io.Writer) (Result, error) {
	if len(command.Argv) == 0 {
		return Result{}, errors.New("run in a machine: no command to run")
	}
	if command.TTY {
		return Result{}, errors.New("run in a machine: the command cannot run on a TTY")
	}
	var tail, stderr tailBuffer
	var out io.Writer = &tail
	if stdout != nil {
		out = io.MultiWriter(&tail, stdout)
	}
	code, err := machine.Run(ctx, guest, command, stdin, out, &stderr)
	result := Result{ExitCode: code, Stdout: tail.Bytes(), Stderr: stderr.Bytes()}
	if err != nil {
		result.ExitCode = -1
		return result, fmt.Errorf("run %s: %w", strings.Join(command.Argv, " "), err)
	}
	if code != 0 {
		return result, &ExitError{Argv: command.Argv, ExitCode: code}
	}
	return result, nil
}

// tailBuffer keeps the last outputLimit bytes written to it.
type tailBuffer struct {
	buf bytes.Buffer
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= outputLimit {
		b.buf.Reset()
		p = p[len(p)-outputLimit:]
	} else if over := b.buf.Len() + len(p) - outputLimit; over > 0 {
		b.buf.Next(over)
	}
	b.buf.Write(p)
	return n, nil
}

func (b *tailBuffer) Bytes() []byte { return bytes.Clone(b.buf.Bytes()) }

// SystemdPath is where a machine's base carries systemd, which runs every
// unit discobox places in a pool's box and a sandbox's machine. A base that
// has not merged /usr may carry it at UsrSystemdPath alone, which is as good.
const (
	SystemdPath    = "/lib/systemd/systemd"
	UsrSystemdPath = "/usr/lib/systemd/systemd"
)

// SystemdCheck is the command RequireSystemd runs: it exits 1 where the
// base carries systemd at neither path.
var SystemdCheck = []string{"/bin/sh", "-c", `[ -x "$1" ] || [ -x "$2" ]`, "sh", SystemdPath, UsrSystemdPath}

// ErrNoSystemd is a machine whose base carries no systemd.
var ErrNoSystemd = errors.New("the base has no systemd (" + SystemdPath + " or " + UsrSystemdPath + "): discobox runs a pool's and a sandbox's services under systemd, so a machine's base must carry it")

// RequireSystemd refuses a guest whose base carries no systemd, before
// anything is placed in it, naming the requirement (ADR 26-11-16-619 §4): a
// unit placed there would never run, and the box or machine would wait for an
// agent that never starts. It runs for every pool's box, a Docker pool's
// container included, and every machine sandbox, on every driver: each runs
// discobox's units under systemd. A base a provider names is its operator's,
// and a driver that starts systemd itself (archil) may have installed it
// there. Only the exit code is read, and a bounded tail of stderr.
func RequireSystemd(ctx context.Context, guest machine.Guest) error {
	var stderr tailBuffer
	code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: slices.Clone(SystemdCheck)}, nil, io.Discard, &stderr)
	switch {
	case err != nil:
		return fmt.Errorf("look for systemd in the machine: %w", err)
	case code == 1:
		return ErrNoSystemd
	case code != 0:
		return fmt.Errorf("look for systemd in the machine: exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}
