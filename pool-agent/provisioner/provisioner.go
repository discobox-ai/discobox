// Package provisioner provisions a disco-vm machine: it places a tree in the
// machine with disco-vm's copy and runs one command there with its exec (ADR
// 26-10-23-551 §3). The VM provider runs it once per pool machine, the pool
// agent once per sandbox machine, and the server's machine seam for a local
// driver once per sandbox; each brings its own tree and command.
package provisioner

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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
	}
	if err := Place(ctx, guest, plan.Dir, plan.Tree, "", nil); err != nil {
		return Result{}, err
	}
	return Run(ctx, guest, plan.Command, plan.Stdin, plan.Stdout, nil)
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
// copy, then gives each entry the owner its header states, and each directory
// the tree names that is already in the machine back the read and search bits
// its entry states.
//
// The guest's copy owns everything it unpacks by root (machine.Guest's
// CopyTo), whatever ids the tar states, so an entry owned by anyone else is
// given its uid:gid back (RestoreOwners): a tree placed for an account, such as
// an imported box's home, is the account's again. A chown clears a file's
// setuid and setgid bits, which such an entry does not get back. Each owner's
// paths are kept in a file in spool, a directory on the pool's own disk, as
// the copy reads them: in a workspace they are nearly every file, and a pool
// machine's /tmp is memory. A tree that states no owner but root keeps none,
// and may pass "", which refuses a tree that states another. A tree that states more than MaxTreeOwners is refused: each
// is a file held open, in the one agent the pool's every sandbox shares, and a
// run in the guest.
//
// The archil and boxd guests' copy was root's tar with --no-overwrite-dir,
// and GNU tar run by root sets each directory it names that is already there
// to 0700 while it extracts, putting the old mode back only when it
// finishes. A copy cut short left it 0700, and every later copy keeps the
// mode it finds: a box's /opt was left so, and every platform tool with it
// out of the sandbox user's reach (#1990). Their copy over exec now makes
// only the directories that are missing and leaves the rest alone, but a
// machine an earlier copy left so is still out there. The bits a tree states are
// what its maker meant everyone to have, so the next placement puts them back
// whatever an earlier one left. Nothing is taken away, and a directory whose
// entry states none for others stays as the machine has it.
//
// progress, when not nil, is written every byte Place gives the guest as the
// guest takes it: the tree, then each restore's paths. A caller judges by it
// whether a placement as large as a box's tree still moves, through its copy
// and through the restores after it, which take as long as the tree is
// large. It is the tree's own bytes, so a caller keeps nothing of them. The
// archil and boxd guests' copy over exec stages a tree larger than a part
// (8 MiB) in the guest as it reads it, then unpacks it in one run, which
// writes nothing to progress.
func Place(ctx context.Context, guest machine.Guest, dir string, tree io.Reader, spool string, progress io.Writer) error {
	if progress != nil {
		tree = io.TeeReader(tree, progress)
	}
	scan := scanDirs(tree, spool)
	defer scan.close()
	err := guest.CopyTo(ctx, dir, scan.tree)
	byMode, modes := scan.finish()
	if err != nil {
		return &PlaceError{Dir: dir, Err: err}
	}
	if scan.spoolErr != nil {
		return fmt.Errorf("place the tree in %s: keep its owners: %w", dir, scan.spoolErr)
	}
	// Owners before modes: a chown leaves a directory's mode alone. One run
	// for each owner, its paths on standard input from the file the scan kept
	// them in, never in memory: in an imported workspace they are nearly
	// every file.
	for _, owner := range scan.owners {
		paths := scan.byOwner[owner].file
		if _, err := paths.Seek(0, io.SeekStart); err != nil {
			return &PlaceError{Dir: dir, Err: fmt.Errorf("give the tree its owners: %w", err)}
		}
		argv := []string{"/bin/sh", "-c", RestoreOwners, "sh", owner}
		var stderr tailBuffer
		code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: argv, Dir: dir}, watched(paths, progress), io.Discard, &stderr)
		switch {
		case err != nil:
			return &PlaceError{Dir: dir, Err: fmt.Errorf("give the tree its owners: %w", err)}
		case code != 0:
			return &PlaceError{Dir: dir, Err: fmt.Errorf("give the tree its owner %s: exit %d: %s", owner, code, bytes.TrimSpace(stderr.Bytes()))}
		}
	}
	// One run for each mode the tree's directories state, their paths on its
	// standard input: a tree is a workspace as often as an agent layer, and
	// its directories, as arguments, would pass the guest's limit on them.
	for _, mode := range modes {
		argv := []string{"/bin/sh", "-c", RestoreDirModes, "sh", mode}
		var stderr tailBuffer
		code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: argv, Dir: dir}, watched(bytes.NewReader(byMode[mode]), progress), io.Discard, &stderr)
		switch {
		case err != nil:
			return &PlaceError{Dir: dir, Err: fmt.Errorf("restore the modes of the directories placed: %w", err)}
		case code != 0:
			return &PlaceError{Dir: dir, Err: fmt.Errorf("restore the modes of the directories placed: exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))}
		}
	}
	return nil
}

// watched is r, its bytes also written to progress as they are read, where
// there is a progress.
func watched(r io.Reader, progress io.Writer) io.Reader {
	if progress == nil {
		return r
	}
	return io.TeeReader(r, progress)
}

// RestoreDirModes is the script Place runs after a copy, as root, once for
// each mode. It takes a chmod mode, and reads from its standard input the
// paths, relative to its directory and each ending in a NUL, to add it to:
// to each that is a directory, never following a link. A path the tree named
// but the copy did not reach is not there, and is skipped. Both xargs run as
// many paths at once as the guest's limit on arguments allows, and nothing
// in it takes longer for more paths than their number.
const RestoreDirModes = `xargs -0 -r sh -c 'for p; do if [ -d "$p" ] && [ ! -h "$p" ]; then printf "%s\\0" "$p"; fi; done' sh |
	xargs -0 -r chmod "$1" --`

// RestoreOwners is the script Place runs after a copy, as root, once for
// each owner other than root the tree's entries state. It takes the owner,
// uid:gid, and reads from its standard input the paths, relative to its
// directory and each ending in a NUL, to give it to, never following a link.
const RestoreOwners = `xargs -0 -r chown -h "$1" --`

// MaxTreeOwners is how many owners other than root a placed tree may state.
// A box's tree states its account's, and a few a tool it ran left.
const MaxTreeOwners = 64

// TreeOwner is the owner a tree's entry states, as Place gives it back
// (uid:gid), and whether it is one Place gives back at all: root's own,
// which the guest's copy leaves, is not. Whoever refuses a tree before it is
// placed counts its owners by this, against MaxTreeOwners.
func TreeOwner(header *tar.Header) (string, bool) {
	if header.Uid == 0 && header.Gid == 0 {
		return "", false
	}
	return fmt.Sprintf("%d:%d", header.Uid, header.Gid), true
}

// ownerPaths is one owner's paths, kept in a file in Place's spool.
type ownerPaths struct {
	file *os.File
	w    *bufio.Writer
}

// dirScan reads the directories and owners a tar stream names as it is copied.
type dirScan struct {
	tree io.Reader
	w    *io.PipeWriter
	done chan struct{}
	// byMode is RestoreDirModes's input for each chmod mode: the paths of the
	// directories whose entries state it, each "./" and its name, ending in a
	// NUL. modes is those modes, in the order the tree first states each.
	byMode map[string][]byte
	modes  []string
	// byOwner is RestoreOwners's input for each owner other than root, uid:gid,
	// in the same form, kept in a file on the pool, since an owner's paths can
	// be a whole workspace's; owners is those owners, in the order the tree
	// first states each. spoolErr is why a path could not be kept, which
	// fails the placement.
	spool    string
	byOwner  map[string]*ownerPaths
	owners   []string
	spoolErr error
}

// scanDirs passes tree through, reading its headers beside the copy: a tree
// can be large (an agent layer, an imported workspace), so it is never held
// whole.
func scanDirs(tree io.Reader, spool string) *dirScan {
	r, w := io.Pipe()
	s := &dirScan{tree: io.TeeReader(tree, w), w: w, done: make(chan struct{}), byMode: map[string][]byte{}, spool: spool, byOwner: map[string]*ownerPaths{}}
	go func() {
		defer close(s.done)
		tr := tar.NewReader(r)
		for {
			header, err := tr.Next()
			if err != nil {
				break
			}
			name := path.Clean(header.Name)
			if name == "." || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
				continue
			}
			if owner, ok := TreeOwner(header); ok && s.spoolErr == nil {
				s.spoolErr = s.keepOwner(owner, name)
			}
			if header.Typeflag != tar.TypeDir {
				continue
			}
			mode := readSearchBits(header.Mode)
			if mode == "" {
				continue
			}
			if _, ok := s.byMode[mode]; !ok {
				s.modes = append(s.modes, mode)
			}
			// "./" so a name that begins with a dash is never an option.
			s.byMode[mode] = append(append(s.byMode[mode], "./"+name...), 0)
		}
		// What the copy reads past the tar's end, or after a header the
		// reader refused, is drained, so the copy never waits on the scan.
		_, _ = io.Copy(io.Discard, r)
	}()
	return s
}

// keepOwner adds name to owner's paths.
func (s *dirScan) keepOwner(owner, name string) error {
	paths, ok := s.byOwner[owner]
	if !ok {
		if s.spool == "" {
			// Never the system's temporary directory, which on a pool
			// machine is memory.
			return fmt.Errorf("the tree states an owner other than root, %s, and was given no spool to keep its paths in", owner)
		}
		if len(s.owners) == MaxTreeOwners {
			return fmt.Errorf("the tree states more than %d owners other than root", MaxTreeOwners)
		}
		file, err := os.CreateTemp(s.spool, ".place-owner-*")
		if err != nil {
			return err
		}
		paths = &ownerPaths{file: file, w: bufio.NewWriter(file)}
		s.byOwner[owner] = paths
		s.owners = append(s.owners, owner)
	}
	// "./" so a name that begins with a dash is never an option.
	_, err := paths.w.WriteString("./" + name + "\x00")
	return err
}

// close removes the files the scan kept owners' paths in.
func (s *dirScan) close() {
	for _, paths := range s.byOwner {
		_ = paths.file.Close()
		_ = os.Remove(paths.file.Name())
	}
}

// finish ends the scan once the copy is done, and returns what it read,
// with each owner's paths flushed to its file.
func (s *dirScan) finish() (map[string][]byte, []string) {
	_ = s.w.Close()
	<-s.done
	for _, owner := range s.owners {
		if err := s.byOwner[owner].w.Flush(); err != nil && s.spoolErr == nil {
			s.spoolErr = err
		}
	}
	return s.byMode, s.modes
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
// until then, with ExitCode -1. stdout, when not nil, is also written the
// command's standard output as it arrives. watch, when not nil, is also
// written everything the command writes to either stream, as it arrives, so a
// caller can judge a command still running by what it says (a heartbeat). The
// two streams may write at once, so watch must be safe for concurrent writes.
func Run(ctx context.Context, guest machine.Guest, command machine.ExecRequest, stdin io.Reader, stdout, watch io.Writer) (Result, error) {
	if len(command.Argv) == 0 {
		return Result{}, errors.New("run in a machine: no command to run")
	}
	var tailOut, tailErr tailBuffer
	var outW, errW io.Writer = &tailOut, &tailErr
	if stdout != nil {
		outW = io.MultiWriter(outW, stdout)
	}
	if watch != nil {
		outW, errW = io.MultiWriter(outW, watch), io.MultiWriter(errW, watch)
	}
	code, err := machine.Run(ctx, guest, command, stdin, outW, errW)
	result := Result{ExitCode: code, Stdout: tailOut.Bytes(), Stderr: tailErr.Bytes()}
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
