package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Execute runs the Discobox CLI root command.
func Execute(ctx context.Context) error {
	if notice := renamedCommandNotice(commandName()); notice != "" {
		fmt.Fprintln(os.Stderr, notice)
	}
	root, app := newRootCommand(true)
	// Taken before anything runs, so nothing this process starts inherits it.
	app.resumeToken = takeResumeToken()
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return nil
	}
	// Any command's failure to read the server's answer, and not only a
	// listing's: the listings say it per server as they go, and the rest is
	// said here — but only of a command that talked to the primary alone.
	// One that aimed at another server may have failed on that server's
	// answer, and asking the primary would blame the wrong one.
	if !app.aimedElsewhere.Load() {
		err = app.explainUndecodable(ctx, "the server", err)
	}
	failMachineRun(app, cmd, err)
	return withRemovedCloneHint(cmd, withRunFlagHint(cmd, withUnreachableServerHint(cmd, err)))
}

// failMachineRun ends a run a program drives in an error event however early
// it failed: a --server that resolves to nothing, or a client.yaml it cannot
// read, fails before the run has a session to write one (ADR 26-12-03-272 §2).
func failMachineRun(app *App, cmd *cobra.Command, err error) {
	if app.machine == nil && machineRequested(cmd) {
		newMachineSession(cmd.OutOrStdout(), cmd.InOrStdin()).fail(err)
	}
}

// renamedCommandNotice is the line a command run under a name it no longer
// has prints first, or "". The beta channel's Homebrew formula was
// discobox-dev, and still links that command beside discobox-beta so nothing
// that runs it breaks (ADR 26-11-16-249 §2).
func renamedCommandNotice(name string) string {
	if name == "discobox-dev" {
		return "discobox-dev is now discobox-beta; run discobox-beta instead, as discobox-dev will be removed"
	}
	return ""
}

// withRemovedCloneHint answers -C and --clone, which named the source every
// command acted on until it became run's first argument (ADR 26-10-23-600 §3).
// They are in scripts, habits and every ADR before that one, and pflag's own
// answer says only that the flag is unknown. Wherever it was written, the
// hint is the same: the source moved to SOURCE.
func withRemovedCloneHint(cmd *cobra.Command, err error) error {
	var unknown *pflag.NotExistError
	if cmd == nil || !errors.As(err, &unknown) {
		return err
	}
	name := unknown.GetSpecifiedName()
	long := name == "clone"
	short := name == "C" && unknown.GetSpecifiedShortnames() != ""
	if !long && !short {
		return err
	}
	return fmt.Errorf("%w\n-C and --clone are gone: the source is run's first argument, %s run DIR [PROMPT...]", err, cmd.Root().Name())
}

// withRunFlagHint points a flag of run's that was written without run at the
// command it belongs to. The bare command took them once (ADR 0089) and no
// longer does (ADR 26-09-25-027), so `discobox -p '...'` is in scripts and in
// fingers, and cobra's own answer — an unknown flag — says nothing about where
// it went.
//
// Only for a flag the root itself failed to parse: a flag unknown to any other
// command is that command's business. Cobra hands back the root for a parse
// that failed anywhere on the way down (TraverseChildren), so the root being
// returned is not enough. What tells them apart is that Traverse parses a
// command's flags before it descends into one of its children: a failure below
// the root has always parsed a child of it first.
func withRunFlagHint(cmd *cobra.Command, err error) error {
	var unknown *pflag.NotExistError
	if cmd == nil || cmd != cmd.Root() || !errors.As(err, &unknown) {
		return err
	}
	for _, child := range cmd.Commands() {
		if child.Flags().Parsed() {
			return err
		}
	}
	create, _, findErr := cmd.Find([]string{"run"})
	if findErr != nil || create == cmd {
		return err
	}
	name := unknown.GetSpecifiedName()
	spelled := "--" + name
	flag := create.Flags().Lookup(name)
	if unknown.GetSpecifiedShortnames() != "" {
		spelled = "-" + name
		flag = create.Flags().ShorthandLookup(name)
	}
	if flag == nil {
		return err
	}
	return fmt.Errorf("%w\n%s is run's flag, and only run makes a discobox: %s run %s", err, spelled, cmd.Name(), spelled)
}

// withUnreachableServerHint names the command that says where a connection
// stops, on the failures that mean it never got there.
//
// A request that dies in the transport arrives as the address it could not
// reach and the syscall that refused it — `dial unix …: connect: no such file
// or directory` — which says a server is not there and nothing about why; over
// iroh it says less still, because four layers fail with one sentence.
// `admin server status` is what takes that apart, and it is a command somebody
// has to be told about: it is deliberately not at the top level (ADR 0112), and
// a broken connection is the worst moment to go looking for it. So the failure
// names it.
func withUnreachableServerHint(cmd *cobra.Command, err error) error {
	if cmd == nil || !unreachableServer(err) {
		return err
	}
	// Not on the diagnosis itself. Its report has already named the layer that
	// failed and what to do about it, and telling somebody to run the command
	// they are running is the one hint that helps nobody.
	if cmd.Name() == "status" {
		return err
	}
	return fmt.Errorf("%w\nrun `%s admin server status` to see where the connection stops", err, cmd.Root().Name())
}

// unreachableServer reports whether err is the control-plane transport failing
// to reach the server rather than anything else that failed on the way.
//
// The mark serverTransport leaves is the whole test. Matching *url.Error or
// *net.OpError instead would catch every other request this process makes — the
// release asset `admin server stage` downloads above all, which is run by
// somebody who has no server yet and would be told to diagnose one — and a
// local listener that could not bind. A response the server produced is not
// here at all: the generated client hands those back as typed responses, and
// sandboxcreate.ResponseError has already said what is wrong with the request.
func unreachableServer(err error) bool {
	// A command the user interrupted, or a deadline this CLI set for itself, is
	// not a server that could not be reached.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var unreachable serverUnreachable
	return errors.As(err, &unreachable)
}
