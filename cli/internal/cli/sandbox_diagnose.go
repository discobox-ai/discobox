package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// newSandboxDiagnoseCommand prints a discobox's diagnostic snapshots
// (ADR 26-12-12-243 §5).
func (a *App) newSandboxDiagnoseCommand() *cobra.Command {
	var list bool
	var id string
	cmd := &cobra.Command{
		Use:   "diagnose DISCOBOX",
		Short: "Show what a discobox's pool recorded when a start or stop of it failed",
		Long: `Show what a discobox's pool recorded when a start, a stop, or another power
operation on it failed or stalled.

The pool takes a snapshot when that happens: the operation and its error, the
steps it went through, what the pool knew of the discobox, what its container
or machine said, and the end of its own journal. An error that ends in
"(diagnostic ID)" names the snapshot taken of it.

It prints the latest snapshot, or the one --id names. --list lists them, newest
first. The newest five are kept, and the first of the latest run of failures if
it is older, until the discobox is deleted. A later start that works does not
remove them, so a snapshot may be of a failure that is over.

A part that could not be read says why. The journal is printed as the discobox
wrote it, so read it before you share it: it may hold secrets. With -o json the
whole snapshot is printed as the server documents it (SandboxDiagnostic).`,
		Example: `  discobox admin box diagnose mybox
  discobox admin box diagnose mybox --list
  discobox admin box diagnose mybox -o json`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			if id == "" {
				listRes, err := client.ListSandboxDiagnostics(cmd.Context(), apiclientgen.ListSandboxDiagnosticsParams{ProjectId: projectID, SandboxId: sandboxID})
				if err != nil {
					return err
				}
				listed, err := expectResponse[apimodel.ListSandboxDiagnosticsBody](listRes)
				if err != nil {
					return err
				}
				if list {
					return a.writeSandboxDiagnostics(cmd, listed)
				}
				if len(listed.Diagnostics) == 0 {
					return fmt.Errorf("discobox %s has no diagnostic snapshot: its pool has reported no power operation on it that failed or stalled", args[0])
				}
				id = listed.Diagnostics[0].ID
			}
			res, err := client.GetSandboxDiagnostic(cmd.Context(), apiclientgen.GetSandboxDiagnosticParams{ProjectId: projectID, SandboxId: sandboxID, DiagnosticId: id})
			if err != nil {
				return err
			}
			diagnostic, err := expectResponse[apimodel.SandboxDiagnostic](res)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), diagnostic)
			}
			return writeSandboxDiagnostic(cmd.OutOrStdout(), diagnostic)
		},
	}
	cmd.Flags().BoolVar(&list, "list", false, "List the discobox's snapshots instead of printing one")
	cmd.Flags().StringVar(&id, "id", "", "Print this snapshot instead of the latest")
	cmd.MarkFlagsMutuallyExclusive("list", "id")
	return cmd
}

func (a *App) writeSandboxDiagnostics(cmd *cobra.Command, listed *apimodel.ListSandboxDiagnosticsBody) error {
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), listed)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tOPERATION\tOUTCOME\tSTEP\tFIRST\tTAKEN")
	for _, diagnostic := range listed.Diagnostics {
		first := ""
		if diagnostic.First {
			first = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", terminalSafe(diagnostic.ID), terminalSafe(diagnostic.Operation), diagnostic.Outcome,
			terminalSafe(diagnostic.Step.Or("")), first, formatTime(diagnostic.At))
	}
	return tw.Flush()
}

// diagnosticText writes a snapshot's sections. All it is given is the pool's
// word or the discobox's own, a step's name included, so every name and value
// is escaped here and nowhere else.
type diagnosticText struct {
	tw *tabwriter.Writer
}

func (t diagnosticText) section(name string) { fmt.Fprintf(t.tw, "\n%s\n", name) }

func (t diagnosticText) field(name, value string) {
	if value != "" {
		fmt.Fprintf(t.tw, "  %s\t%s\n", terminalSafe(name), terminalSafe(value))
	}
}

func (t diagnosticText) flag(name string, value apiclientgen.OptBool) {
	if set, ok := value.Get(); ok {
		word := "no"
		if set {
			word = "yes"
		}
		t.field(name, word)
	}
}

// block is text of many lines, under its name.
func (t diagnosticText) block(name, text string) {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return
	}
	fmt.Fprintf(t.tw, "  %s\n", name)
	for line := range strings.SplitSeq(text, "\n") {
		// The writer takes a tab for the end of a cell.
		fmt.Fprintf(t.tw, "    %s\n", terminalSafe(strings.ReplaceAll(line, "\t", "    ")))
	}
}

// status is what a section says of its own capture.
func (t diagnosticText) status(failure apiclientgen.OptString, truncated apiclientgen.OptBool) {
	t.field("not captured", failure.Or(""))
	if truncated.Or(false) {
		t.field("cut", "text was dropped to keep the snapshot small")
	}
}

// writeSandboxDiagnostic prints a snapshot to be read: times in UTC, as the
// pool's log and the discobox's journal usually have them.
func writeSandboxDiagnostic(w io.Writer, diagnostic *apimodel.SandboxDiagnostic) error {
	t := diagnosticText{tw: tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)}
	operation := diagnostic.Operation
	fmt.Fprintf(t.tw, "DIAGNOSTIC %s\n", terminalSafe(diagnostic.ID))
	t.field("discobox", diagnostic.SandboxId)
	taken := diagnosticTime(diagnostic.At)
	if diagnostic.First {
		taken += ", the first of a run of failures"
	}
	t.field("taken", taken)
	t.field("server version", diagnostic.ServerVersion.Or(""))

	t.section("OPERATION")
	t.field("id", operation.ID)
	t.field("kind", operation.Kind)
	t.field("asked by", operation.Trigger.Or(""))
	t.field("outcome", string(operation.Outcome))
	t.field("step", operation.Step.Or(""))
	t.field("began", diagnosticTime(operation.Began))
	t.field("ended", diagnosticTime(operation.Ended)+", after "+diagnosticSpan(operation.Began, operation.Ended))
	t.block("error", operation.Message.Or(""))
	t.field("problem type", operation.ProblemType.Or(""))
	t.status(operation.Error, operation.Truncated)

	if steps, ok := diagnostic.Steps.Get(); ok {
		t.section("STEPS")
		for _, step := range steps.Steps {
			t.field(step.Name, diagnosticStep(step, operation.Ended))
		}
		t.status(steps.Error, steps.Truncated)
	}
	if pool, ok := diagnostic.Pool.Get(); ok {
		t.section("POOL")
		if lock, ok := pool.PowerLock.Get(); ok {
			t.field("power lock", diagnosticLock(lock))
		}
		for _, call := range pool.AbandonedCalls {
			text := call.Operation
			if began, ok := call.Began.Get(); ok {
				text += ", begun " + diagnosticTime(began)
			}
			t.field("unanswered call", text)
		}
		t.flag("came up", pool.Started)
		t.field("why not up", pool.StartedReason.Or(""))
		t.flag("paused", pool.Frozen)
		t.flag("needs a repair", pool.GuestRepairNeeded)
		t.flag("root lost", pool.RootLost)
		t.field("agent layer", pool.Layer.Or(""))
		t.field("bundles", strings.Join(pool.Pins, ", "))
		t.field("pool agent", pool.PoolAgentVersion.Or(""))
		t.field("sandbox agent", pool.SandboxAgentVersion.Or(""))
		t.status(pool.Error, pool.Truncated)
	}
	if provider, ok := diagnostic.Provider.Get(); ok {
		t.section("PROVIDER")
		t.field("id", provider.ID.Or(""))
		t.field("name", provider.Name.Or(""))
		t.field("state", provider.Status.Or(""))
		t.field("exit reason", provider.ExitReason.Or(""))
		if code, ok := provider.ExitCode.Get(); ok {
			t.field("exit code", strconv.FormatInt(code, 10))
		}
		t.flag("out of memory", provider.OomKilled)
		t.field("failure", provider.Failure.Or(""))
		if at, ok := provider.FinishedAt.Get(); ok {
			t.field("exited", diagnosticTime(at))
		}
		t.block("log", provider.LogTail.Or(""))
		t.status(provider.Error, provider.Truncated)
	}
	if guest, ok := diagnostic.Guest.Get(); ok {
		t.section("INSIDE THE DISCOBOX")
		t.block("system state", guest.SystemState.Or(""))
		t.block("jobs", guest.Jobs.Or(""))
		t.block("failed units", guest.FailedUnits.Or(""))
		t.block("journal", guest.Journal.Or(""))
		t.status(guest.Error, guest.Truncated)
	}
	return t.tw.Flush()
}

func diagnosticTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.999Z") }

func diagnosticSpan(from, to time.Time) string { return to.Sub(from).Round(time.Millisecond).String() }

// diagnosticStep is when a step began, how long it took, and what bounded it.
func diagnosticStep(step apimodel.SandboxDiagnosticStep, operationEnded time.Time) string {
	text := diagnosticTime(step.Began)
	if ended, ok := step.Ended.Get(); ok {
		text += ", took " + diagnosticSpan(step.Began, ended)
	} else {
		text += ", not ended after " + diagnosticSpan(step.Began, operationEnded)
	}
	if seconds, ok := step.WindowSeconds.Get(); ok {
		window := formatSeconds(seconds)
		if step.Window.Value == apiclientgen.SandboxDiagnosticStepWindowSilence {
			text += ", bound " + window + " of silence"
			if ceiling, ok := step.CeilingSeconds.Get(); ok {
				text += " and " + formatSeconds(ceiling) + " in all"
			}
		} else {
			text += ", bound " + window
		}
	}
	for _, signal := range step.Signals {
		text += "; " + signal.Name
		if value := signal.Value.Or(""); value != "" {
			text += " " + value
		}
		if at, ok := signal.MovedAt.Get(); ok {
			text += " at " + diagnosticTime(at)
		}
	}
	return text
}

func diagnosticLock(lock apimodel.SandboxDiagnosticPowerLock) string {
	text := "not held while the snapshot was taken"
	if lock.Held {
		text = "held by this operation"
	}
	if holder := lock.Holder.Or(""); holder != "" && !lock.Held {
		text += ", but by " + holder
		if id := lock.OperationId.Or(""); id != "" {
			text += " " + id
		}
	}
	if began, ok := lock.Began.Get(); ok {
		text += " since " + diagnosticTime(began)
	}
	if waiting := lock.Waiting.Or(0); waiting > 0 {
		text += fmt.Sprintf(", %d waiting", waiting)
	}
	return text
}
