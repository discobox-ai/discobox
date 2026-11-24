// Package provisioner provisions a disco-vm machine: it places a tree in the
// machine with disco-vm's copy and runs one command there with its exec (ADR
// 26-10-23-551 §3). The VM provider runs it once per pool machine, the pool
// agent once per sandbox machine, and the server's machine seam for a local
// driver once per sandbox; each brings its own tree and command.
package provisioner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	if err := guest.CopyTo(ctx, plan.Dir, plan.Tree); err != nil {
		return Result{}, fmt.Errorf("place the tree in %s: %w", plan.Dir, err)
	}
	return Run(ctx, guest, plan.Command, plan.Stdin, plan.Stdout)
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
