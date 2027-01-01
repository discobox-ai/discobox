package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/apiroute"
	"github.com/discobox-ai/discobox/cli/internal/lifetime"
	"github.com/discobox-ai/discobox/cli/internal/refreshcmd"
	"github.com/discobox-ai/discobox/cli/internal/requestrole"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/tui"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func writeResourceIDs[T any](w io.Writer, values []T, id func(T) string) error {
	for _, value := range values {
		if _, err := fmt.Fprintln(w, id(value)); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) writeSandbox(cmd *cobra.Command, sandbox *apimodel.Sandbox) error {
	if sandbox == nil {
		return nil
	}
	if a.output == "json" {
		// The agent's status in it is the box's text (cli/REVIEW.md).
		return writeTerminalSafeJSON(cmd.OutOrStdout(), sandbox)
	}
	message, _ := sandboxErrorColumn(*sandbox)
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTATE\tAGENT\tACTIVITY\tHARNESS\tGIT\tCHANGES\tSTARTED FROM\tERROR\tUPDATED")
	fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
		sandbox.ID,
		truncateTableValue(terminalSafe(sandboxName(*sandbox)), sandboxNameColumnWidth),
		sandboxDisplayState(*sandbox),
		programStatusColumn(*sandbox),
		truncateTableValue(sandboxActivityColumn(*sandbox), sandboxActivityColumnWidth),
		sandboxHarness(*sandbox),
		sandboxGitColumn(*sandbox),
		sandboxGitStatus(*sandbox).changes(sandboxSpawnCommit(*sandbox)),
		formatSandboxStartedFrom(*sandbox),
		truncateTableValue(message, 80),
		formatTime(sandbox.UpdatedAt),
	)
	if err := tw.Flush(); err != nil {
		return err
	}
	// What the server warns of the box, such as a sign-in its agent may not
	// honor, under the box it is about.
	writeWarnings(cmd, sandbox.Warnings)
	return nil
}

// writeSandboxes lists sandboxes newest-created first, the same order and
// row the launcher's list draws: state, harness, where the work sits in git,
// and whether that work has landed anywhere. Creation is the one timestamp a
// user's action put there: nothing yet records real access (the runtime's
// LastActiveAt moves for reconciler-driven reasons), and a list that reorders
// for reasons the user did not cause is a list they cannot read.
//
// serverOf names the server each sandbox is on, by ID, when there is more than
// one (ADR 0116 §4): the table gains a SERVER column and each JSON object a
// "server" field. Nil is one server, which there is no point naming.
//
// SOURCE is where each was cut from, the one column telling two discoboxes of
// a name apart in a list that crosses directories.
//
// DISK is what each holds on its pool's disk (sandboxDiskColumn), and TOKENS
// and TASK the model tokens its pool's proxy counted, in all and since its
// latest send (sandboxTokensColumn).
func (a *App) writeSandboxes(cmd *cobra.Command, sandboxes []apimodel.Sandbox, serverOf map[string]string) error {
	sandboxes = sortedByRecency(sandboxes, func(sandbox apimodel.Sandbox) time.Time { return sandbox.CreatedAt })
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), sandboxes, func(sandbox apimodel.Sandbox) string { return sandbox.ID })
	}
	if a.output == "json" {
		if serverOf == nil {
			return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"sandboxes": sandboxes})
		}
		rows := make([]json.RawMessage, 0, len(sandboxes))
		for _, sandbox := range sandboxes {
			row, err := withServerField(sandbox, serverOf[sandbox.ID])
			if err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"sandboxes": rows})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	header := []string{"ID", "NAME"}
	if serverOf != nil {
		header = append(header, "SERVER")
	}
	header = append(header, "STATE", "AGENT", "ACTIVITY", "HARNESS", "GIT", "CHANGES", "DIFF", "DISK", "TOKENS", "TASK", "UPGRADE", "PROTECTED", "TAGS", "ERROR", "CREATED", "SOURCE", "PARENT")
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, sandbox := range sandboxes {
		git := sandboxGitStatus(sandbox)
		fmt.Fprintf(tw, "%s\t%s\t", sandbox.ID, truncateTableValue(terminalSafe(sandboxName(sandbox)), sandboxNameColumnWidth))
		if serverOf != nil {
			fmt.Fprintf(tw, "%s\t", serverOf[sandbox.ID])
		}
		message, _ := sandboxErrorColumn(sandbox)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			sandboxDisplayState(sandbox),
			programStatusColumn(sandbox),
			truncateTableValue(sandboxActivityColumn(sandbox), sandboxActivityColumnWidth),
			sandboxHarness(sandbox),
			sandboxGitColumn(sandbox),
			git.changes(sandboxSpawnCommit(sandbox)),
			git.diffColumn(),
			sandboxDiskColumn(sandbox),
			sandboxTokensColumn(sandbox),
			sandboxTaskColumn(sandbox),
			sandboxUpgradeState(sandbox),
			sandboxProtectedColumn(sandbox),
			truncateTableValue(sandboxTagsColumn(sandbox), 40),
			truncateTableValue(message, 80),
			formatTime(sandbox.CreatedAt),
			sandboxSource(sandbox),
			terminalSafe(sandbox.ParentSandboxId.Or("-")),
		)
	}
	return tw.Flush()
}

// sandboxProtectedColumn is the PROTECTED column of `discobox ls`: "yes" for a
// discobox neither archive nor purge reaches until a person clears it
// (ADR 26-12-21-993 §5), "-" otherwise.
func sandboxProtectedColumn(sandbox apimodel.Sandbox) string {
	if sandbox.Protected.Or(false) {
		return "yes"
	}
	return "-"
}

// sandboxDiskColumn is what a discobox holds on its pool's disk, as its pool
// agent last swept it: its own trees, its container's writable layer and its
// proxy recordings, which a purge frees (ADR 26-11-14-896 §1). The pool's
// shared cache and images are not on it, so the column sums to something real
// (ADR 0071 §5); `admin pool resources` shows those.
//
// It is "-" until a sweep has measured the discobox, never 0B, which would
// claim it holds nothing. A stopped or archived discobox is still measured:
// it holds its disk whether it runs or not.
func sandboxDiskColumn(sandbox apimodel.Sandbox) string {
	consumption, ok := sandboxResourceConsumption(sandbox)
	if !ok {
		return "-"
	}
	storage, ok := consumption.Storage.Get()
	if !ok {
		return "-"
	}
	return formatBytes(storage.TotalBytes)
}

// withServerField is sandbox's JSON with the server it is on added in front of
// its own fields. It marshals through a pointer: the generated types encode
// themselves only from one, and a value falls back to reflection that cannot
// encode an unset optional field.
func withServerField(sandbox apimodel.Sandbox, server string) (json.RawMessage, error) {
	data, err := json.Marshal(&sandbox)
	if err != nil {
		return nil, err
	}
	name, err := json.Marshal(server)
	if err != nil {
		return nil, err
	}
	out := append([]byte(`{"server":`), name...)
	if body := bytes.TrimSpace(data[1:]); len(body) > 1 {
		out = append(out, ',')
		out = append(out, body...)
	} else {
		out = append(out, '}')
	}
	return out, nil
}

// sandboxTags is the sandbox's tags as it last reported them (ADR 0136): what
// its meta file holds, which is the only place they are written.
func sandboxTags(sandbox apimodel.Sandbox) map[string]string {
	meta, ok := sandbox.Meta.Get()
	if !ok {
		return nil
	}
	return meta.Tags.Or(nil)
}

// sandboxName is what the discobox is called: the server's name, which never
// holds what its program is doing (ADR 26-11-19-075 §2). A server from before
// that field sends none, and the name is worked out here by the server's own
// rule (sandboxmeta.Name) from what such a server does send: the given name,
// else the primary terminal's window title, else the configured name, else
// the ID. Never displayName, which such a server ends with the program's msg:
// this is read back as a name, prefilled into the console's rename dialog, and
// matched against an argument.
func sandboxName(sandbox apimodel.Sandbox) string {
	if name, ok := sandbox.Name.Get(); ok {
		return name
	}
	var given, title string
	if meta, ok := sandbox.Meta.Get(); ok {
		given = meta.Name.Or("")
	}
	if status, ok := sandbox.Runtime.AgentStatus.Get(); ok {
		title, _ = programstatus.PrimaryTitleAndMsg(status["sessions"])
	}
	fallback := strings.TrimSpace(sandbox.Config.Name)
	if fallback == "" {
		fallback = sandbox.ID
	}
	return sandboxmeta.Name(given, title, fallback)
}

// sandboxActivityColumn is the ACTIVITY column of `discobox ls`: what the
// discobox's program says it is doing, which the server sends only while the
// discobox runs and its program has said something, and "-" otherwise. It is
// beside the NAME, never in it (ADR 26-11-19-075 §3).
func sandboxActivityColumn(sandbox apimodel.Sandbox) string {
	if activity := terminalSafe(sandbox.Activity.Or("")); activity != "" {
		return activity
	}
	return "-"
}

// sandboxActivityColumnWidth is how much of a discobox's activity the listing
// prints. Nothing resolves by it, so it is cut wherever reads best.
const sandboxActivityColumnWidth = 40

// sandboxTagsColumn is the tags as one column spells them, "-" for none.
func sandboxTagsColumn(sandbox apimodel.Sandbox) string {
	if tags := sandboxmeta.FormatTags(sandboxTags(sandbox)); tags != "" {
		return tags
	}
	return "-"
}

// sandboxHarness is the harness the sandbox runs, by the name a user would
// type; "-" for a sandbox that is just a shell.
func sandboxHarness(sandbox apimodel.Sandbox) string {
	cfg, ok := sandbox.HarnessConfig.Get()
	if !ok {
		return "-"
	}
	if cfg.Slug != "" {
		return cfg.Slug
	}
	if cfg.Name != "" {
		return cfg.Name
	}
	return "-"
}

// sandboxGitColumn is where the sandbox's primary source sits in git: the
// reported branch@commit, starred when the working tree is dirty. Until an
// agent reports, it falls back to the position the sandbox was spawned at,
// starred when a snapshot of uncommitted work was carried in — the launcher's
// base column, spelled the same way.
func sandboxGitColumn(sandbox apimodel.Sandbox) string {
	if position := sandboxGitStatus(sandbox).position(); position != "" {
		return position
	}
	source, ok := sandbox.Config.Source.Get()
	if !ok {
		return "-"
	}
	checkout, ok := source.Checkout.Get()
	if !ok {
		return "-"
	}
	branch := terminalSafe(strings.TrimSpace(checkout.RefName.Or("")))
	commit := shortCommit(terminalSafe(strings.TrimSpace(checkout.Commit.Or(""))))
	if branch == "" && commit == "" {
		return "-"
	}
	out := branch + "@" + commit
	if sourceSnapshotRef(source) != "" {
		out += "*"
	}
	return out
}

// sandboxSource is where a sandbox's primary source came from, as it is
// printed — the local directory it was cut from, or the repository URL — which
// is where its origin key files it (ADR 0111). "-" for a sandbox with no
// source.
//
// It is whatever the create request said, and a discobox may create one
// (ADR 26-10-08-447), so it is text a discobox wrote: escaped before it
// reaches a terminal, in the table and in every picker row. `ls --source`
// matches this same escaped text, which is what the column shows.
func sandboxSource(sandbox apimodel.Sandbox) string {
	source, ok := sandbox.Config.Source.Get()
	if !ok {
		return "-"
	}
	if u, ok := source.URL.Get(); ok {
		return terminalSafe(u.String())
	}
	if dir := strings.TrimSpace(source.LocalDirectory.Or("")); dir != "" {
		return terminalSafe(dir)
	}
	return "-"
}

// sandboxMessage is what a listing says beside a sandbox's state: what its
// reconcile says (sandboxReconcileMessage) and, when that says nothing, the
// pool restart that stopped it (ADR 26-12-02-200 §5).
func sandboxMessage(sandbox apimodel.Sandbox) string {
	if message := sandboxReconcileMessage(sandbox); message != "" {
		return message
	}
	return poolRestartSentence(sandbox)
}

// sandboxReconcileMessage is the error a sandbox
// settled on, or, while a repair nobody typed is running, what set it off and
// the failure it answers — recording the repair cleared that error from the
// row, and `repairing` alone does not say why (ADR 26-10-12-711 §8).
//
// A sandbox being deleted whose removal keeps failing says why it is still
// `deleting`: a delete is retried, never settled, so it has no error of its
// own (ADR 26-12-05-146 §2). A settled error keeps precedence.
//
// Either message can carry the box's own words (a provisioning's stderr, a
// file its tree would not let the pool remove), so both are escaped for the
// terminal every caller prints them to.
func sandboxReconcileMessage(sandbox apimodel.Sandbox) string {
	if message, ok := sandbox.Runtime.ErrorMessage.Get(); ok && strings.TrimSpace(message) != "" {
		return terminalSafeMultiline(message)
	}
	if message, ok := sandbox.Runtime.DeleteError.Get(); ok && strings.TrimSpace(message) != "" {
		return terminalSafeMultiline(message)
	}
	return sandboxcreate.AutomaticRepairCause(&sandbox)
}

// poolRestartSentence says that a restart of the discobox's pool's host
// stopped it, when, and why, while its record says so (ADR 26-12-02-200 §5):
// "stopped: its pool's VM was restarted at Dec 2 14:03: <reason>", or ""
// when none did. The server clears the record once the discobox runs again.
func poolRestartSentence(sandbox apimodel.Sandbox) string {
	if cause := poolRestartCause(sandbox); cause != "" {
		return "stopped: " + cause
	}
	return ""
}

// poolRestartCause is the restart of the discobox's pool's host that stopped
// it, in words that follow "stopped: ": when, and why. It says what the
// server observed, and guesses at no cause the server did not see.
func poolRestartCause(sandbox apimodel.Sandbox) string {
	restart, ok := sandbox.Runtime.PoolRestart.Get()
	if !ok {
		return ""
	}
	cause := "its pool's VM was restarted at " + formatClockTime(restart.At)
	if reason := sandboxcreate.OneLine(restart.Reason); reason != "" {
		cause += ": " + reason
	}
	return cause
}

// formatClockTime is a moment on this machine's clock, to the minute, for a
// sentence that says when something happened: "Dec 2 14:03".
func formatClockTime(at time.Time) string {
	return at.Local().Format("Jan 2 15:04")
}

// downSentence is why a stopped or paused discobox is down, for the console's
// row under the cursor: the power-down it asked for itself, or the pool
// restart that stopped it, whichever came last, then when the server will
// start it again. The wake is said with no reason too: a box a use started
// early and that then crashed still holds one. "" when it is none of them.
func downSentence(sandbox apimodel.Sandbox) string {
	sentence := downReasonSentence(sandbox)
	wake := sandboxWakeSentence(sandbox)
	switch {
	case sentence == "":
		return wake
	case wake == "":
		return sentence
	}
	return sentence + ", " + wake
}

func downReasonSentence(sandbox apimodel.Sandbox) string {
	restart, restarted := sandbox.Runtime.PoolRestart.Get()
	if !restarted {
		return powerDownSentence(sandbox)
	}
	if powerDown, ok := sandbox.Runtime.PowerDown.Get(); ok && powerDown.At.After(restart.At) {
		return powerDownSentence(sandbox)
	}
	return poolRestartSentence(sandbox)
}

// sandboxErrorColumn is what a box's ERROR column says, everywhere it is
// shown: first what a person can act on in discobox (a reconcile failure, a
// repair's cause, then a feature's provisioning), and only then the box's
// last out-of-memory kill (ADR 26-12-01-242 §4). oomKill is whether the text
// is the kill, which the console draws only for a running box.
func sandboxErrorColumn(sandbox apimodel.Sandbox) (text string, oomKill bool) {
	if message := sandboxMessage(sandbox); message != "" {
		return message, false
	}
	if provisioning, _ := sandboxProvisioning(sandbox); provisioning != "" {
		return provisioning, false
	}
	text = sandboxOOMKillSentence(sandbox)
	return text, text != ""
}

// sandboxOOMKillSentence says the last out-of-memory kill in a box: "out of
// memory: killed node in the primary terminal (the box's 2.0GiB of memory)".
// sandboxErrorColumn decides when it is said. Only what the box could
// attribute is said. Empty when there has been none. The command is the
// process's own name, so it is escaped for the terminal.
func sandboxOOMKillSentence(sandbox apimodel.Sandbox) string {
	kill, ok := sandbox.Runtime.OomKill.Get()
	if !ok {
		return ""
	}
	sentence := "out of memory: a process was killed"
	if command := strings.TrimSpace(terminalSafe(kill.Command.Or(""))); command != "" {
		sentence = "out of memory: killed " + command
	}
	if terminal := kill.TerminalId.Or(""); terminal != "" {
		if primary, ok := sandboxPrimarySession(sandbox); ok && primary.TerminalID == terminal {
			sentence += " in the primary terminal"
		} else {
			sentence += " in terminal " + terminalSafe(terminal)
		}
	}
	size := ""
	if bytes := kill.LimitBytes.Or(0); bytes > 0 {
		size = formatBytes(bytes) + " "
	}
	// No limit is a limit on a group inside the box, a container run in it,
	// say, or one the box could not attribute: nothing is said of it.
	switch limit, _ := kill.Limit.Get(); limit {
	case apiclientgen.SandboxOOMKillLimitBox:
		sentence += " (the box's " + size + "of memory)"
	case apiclientgen.SandboxOOMKillLimitHost:
		sentence += " (the " + size + "of memory it shares with other boxes)"
	}
	return sentence
}

// sandboxDisplayState is a sandbox's displayState in the CLI's words, for a
// person to read: tables, the picker, completion and the console. -o json and
// events print the API's record instead, which keeps the API's word.
//
// A sandbox down from a power-down it asked for itself says why, so an idle
// stop reads differently from a person's stop or a crash: "stopped (idle)".
func sandboxDisplayState(sandbox apimodel.Sandbox) string {
	state, ok := sandbox.Runtime.DisplayState.Get()
	if !ok {
		return "-"
	}
	word := stateWord(state)
	switch state {
	case "stopping", "stopped", "suspended":
		var notes []string
		if powerDown, ok := sandbox.Runtime.PowerDown.Get(); ok {
			if why := powerDownWord(powerDown.Reason); why != "" {
				notes = append(notes, why)
			}
		}
		if wake := sandboxWakeSentence(sandbox); wake != "" {
			notes = append(notes, wake)
		}
		if len(notes) > 0 {
			word += " (" + strings.Join(notes, ", ") + ")"
		}
	}
	return word
}

// sandboxWakeSentence is when the server will start a sandbox again, in the
// server's own reckoning (the API's wake.inSeconds, never the wake's time
// against this machine's clock, which can differ from the server's): "wakes
// in 1h59m". "" when the server holds no wake.
func sandboxWakeSentence(sandbox apimodel.Sandbox) string {
	wake, ok := sandbox.Runtime.Wake.Get()
	if !ok {
		return ""
	}
	if wake.InSeconds <= 0 {
		return "wake due"
	}
	// Whole seconds, never a Duration: a wake a box named centuries ahead
	// is a count that overflows one.
	seconds := wake.InSeconds
	switch {
	case seconds >= 365*24*3600:
		return "wakes in over a year"
	case seconds < 60:
		return fmt.Sprintf("wakes in %ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("wakes in %dm", seconds/60)
	case seconds%3600 == 0:
		return fmt.Sprintf("wakes in %dh", seconds/3600)
	}
	return fmt.Sprintf("wakes in %dh%dm", seconds/3600, seconds%3600/60)
}

// powerDownSentence is why a sandbox powered itself down, for the console's
// row under the cursor, where it takes the name's place and so is kept as
// short as a name: "" when it did not, or for a reason this CLI does not know.
func powerDownSentence(sandbox apimodel.Sandbox) string {
	powerDown, ok := sandbox.Runtime.PowerDown.Get()
	if !ok {
		return ""
	}
	switch powerDown.Reason {
	case "idle":
		return "stopped while idle"
	case "sleep":
		return "put to sleep"
	case "exit":
		return "stopped: shell exited"
	case "blocked":
		return "down: waiting on you"
	}
	return ""
}

// powerDownWord is why a sandbox powered itself down, in the CLI's words: ""
// for a reason this CLI does not know, which is then left unsaid.
func powerDownWord[S ~string](reason S) string {
	switch reason {
	case "idle":
		return "idle"
	case "sleep":
		return "asleep"
	case "exit":
		return "shell exited"
	case "blocked":
		return "waiting on you"
	}
	return ""
}

// stateWord turns a state the API names into the word the CLI shows a person.
// They differ in one place: the API's `suspended` is what `discobox pause`
// leaves, and the CLI calls it `paused`, so that the command and the state it
// lists read as one word (ADR 26-10-20-317 §4). Every other state reads as
// the API names it.
func stateWord[S ~string](state S) string {
	if state == "suspended" {
		return "paused"
	}
	return string(state)
}

// sandboxUpgradeState marks sandboxes running an older image than their harness
// config now resolves to. "-" covers both up-to-date and unpinned sandboxes:
// neither has anything to act on, and distinguishing them in a table column
// would explain image pinning to everyone who runs ls.
func sandboxUpgradeState(sandbox apimodel.Sandbox) string {
	upgrade, ok := sandbox.Runtime.Upgrade.Get()
	if !ok || !upgrade.Available {
		return "-"
	}
	return "available"
}

func (a *App) writeProviderCatalog(cmd *cobra.Command, providers []apimodel.SandboxProviderCatalogItem) error {
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), providers, func(provider apimodel.SandboxProviderCatalogItem) string { return provider.ID })
	}
	if a.output == "json" {
		return writeJSON(cmd.OutOrStdout(), map[string]any{"providers": providers})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tDESCRIPTION")
	for _, provider := range providers {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", provider.ID, provider.Name, provider.Description.Or(""))
	}
	return tw.Flush()
}

func (a *App) writeProvider(cmd *cobra.Command, provider *apimodel.SandboxProviderInstance) error {
	if provider == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), provider)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "ID\t%s\n", provider.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", terminalSafe(provider.Name))
	fmt.Fprintf(tw, "TYPE\t%s\n", provider.Type)
	fmt.Fprintf(tw, "DISABLED\t%t\n", provider.Disabled)
	if provider.DefaultForNewProjects.Or(false) {
		fmt.Fprintf(tw, "DEFAULT FOR NEW PROJECTS\ttrue\n")
	}
	fmt.Fprintf(tw, "MANAGED BY\t%s\n", providerManagedBy(provider))
	// The server's own words, and one cell, as a check's message is.
	if conflict, ok := provider.ConfigConflict.Get(); ok && conflict != "" {
		fmt.Fprintf(tw, "CONFIG CONFLICT\t%s\n", terminalSafe(conflict))
	}
	fmt.Fprintf(tw, "UPDATED\t%s\n", formatTime(provider.UpdatedAt))
	fmt.Fprintf(tw, "CONFIG\t%s\n", terminalSafe(formatRawJSON(provider.GetConfig())))
	// A secret field's value is never returned (ADR 26-10-31-694 §2): what
	// is shown is that it is set.
	for _, key := range provider.SecretFields.Or(nil) {
		fmt.Fprintf(tw, "%s\t(set)\n", key)
	}
	return tw.Flush()
}

// writeWarnings says what the server answered a successful write with, on
// stderr so it stays out of what a script reads.
func writeWarnings(cmd *cobra.Command, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+terminalSafe(warning))
	}
}

func (a *App) writeProviderCheck(cmd *cobra.Command, check *apimodel.ProviderCheck) error {
	// The message is a service's own words in both forms (cli/REVIEW.md).
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), check)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "OUTCOME\t%s\n", check.Outcome)
	// The provider's error is one cell: a service's own words can hold line
	// breaks (boxd joins one dial error per address) and control runes.
	if message, ok := check.Message.Get(); ok {
		fmt.Fprintf(tw, "MESSAGE\t%s\n", terminalSafe(message))
	}
	fmt.Fprintf(tw, "CHECKED\t%s\n", formatTime(check.CheckedAt))
	return tw.Flush()
}

func (a *App) writeProviders(cmd *cobra.Command, providers []apimodel.SandboxProviderInstance) error {
	providers = sortedByRecency(providers, func(provider apimodel.SandboxProviderInstance) time.Time {
		return recencyTime(provider.UpdatedAt, provider.CreatedAt)
	})
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), providers, func(provider apimodel.SandboxProviderInstance) string { return provider.ID })
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"providers": providers})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tTYPE\tDISABLED\tMANAGED BY\tUPDATED")
	for _, provider := range providers {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\t%s\n",
			provider.ID,
			terminalSafe(provider.Name),
			provider.Type,
			provider.Disabled,
			providerManagedBy(&provider),
			formatTime(provider.UpdatedAt),
		)
	}
	return tw.Flush()
}

// providerManagedBy is what changes a provider: the API, or the server
// configuration file. A server from before the file could name providers
// says nothing, and its providers are all the API's.
func providerManagedBy(provider *apimodel.SandboxProviderInstance) string {
	if managedBy, ok := provider.ManagedBy.Get(); ok {
		return string(managedBy)
	}
	return "api"
}

func (a *App) writeProjects(cmd *cobra.Command, projects []apimodel.Project) error {
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), projects, func(project apimodel.Project) string { return project.ID })
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"projects": projects})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tDEFAULT\tCREATED")
	for _, project := range projects {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
			project.ID,
			terminalSafe(project.Name),
			formatDefaultMarker(project.Default),
			formatTime(project.CreatedAt),
		)
	}
	return tw.Flush()
}

func (a *App) writeProject(cmd *cobra.Command, project *apimodel.Project) error {
	if project == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), project)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "ID\t%s\n", project.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", terminalSafe(project.Name))
	fmt.Fprintf(tw, "DEFAULT\t%t\n", project.Default)
	if poolID := project.DefaultPoolId.Or(""); poolID != "" {
		fmt.Fprintf(tw, "DEFAULT POOL\t%s\n", poolID)
	}
	if harnessID := project.DefaultHarnessConfigId.Or(""); harnessID != "" {
		fmt.Fprintf(tw, "DEFAULT HARNESS\t%s\n", harnessID)
	}
	fmt.Fprintf(tw, "CREATED\t%s\n", formatTime(project.CreatedAt))
	fmt.Fprintf(tw, "UPDATED\t%s\n", formatTime(project.UpdatedAt))
	return tw.Flush()
}

func (a *App) writePool(cmd *cobra.Command, pool *apimodel.Pool) error {
	if pool == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), pool)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "ID\t%s\n", terminalSafe(pool.ID))
	fmt.Fprintf(tw, "NAME\t%s\n", terminalSafe(pool.Name))
	fmt.Fprintf(tw, "PROVIDER\t%s\n", terminalSafe(pool.ProviderInstanceId))
	fmt.Fprintf(tw, "CPU\t%s\n", formatPoolCPU(pool.CpuVcpus))
	fmt.Fprintf(tw, "MEMORY\t%s\n", formatPoolBytes(pool.MemoryBytes))
	fmt.Fprintf(tw, "STORAGE\t%s\n", formatPoolBytes(pool.StorageBytes))
	if machine, ok := formatPoolMachine(*pool); ok {
		fmt.Fprintf(tw, "POOL MACHINE\t%s\n", machine)
	}
	// A pool made before pools named their OS hosts linux.
	fmt.Fprintf(tw, "SANDBOX OS\t%s\n", pool.SandboxOs.Or(apiclientgen.PoolSandboxOsLinux))
	fmt.Fprintf(tw, "STATE\t%s\n", terminalSafe(string(pool.State)))
	fmt.Fprintf(tw, "HEALTH\t%s\n", terminalSafe(string(pool.Health.Or("unknown"))))
	fmt.Fprintf(tw, "READY\t%t\n", pool.Ready)
	fmt.Fprintf(tw, "SCHEDULABLE\t%t\n", pool.Schedulable)
	fmt.Fprintf(tw, "CAPACITY\t%s\n", formatPoolCapacity(*pool))
	fmt.Fprintf(tw, "AGENT TLS\t%s\n", formatPoolAgentTLS(*pool))
	fmt.Fprintf(tw, "PROFILING\t%s\n", formatPoolProfiling(*pool))
	fmt.Fprintf(tw, "TELEMETRY\t%s\n", terminalSafe(formatPoolTelemetry(*pool)))
	if credential, ok := pool.HostCredential.Get(); ok {
		fmt.Fprintf(tw, "HOST CREDENTIAL\t%s\n", terminalSafe(formatPoolHostCredential(credential, time.Now())))
	}
	if restart, ok := pool.LastRestart.Get(); ok {
		fmt.Fprintf(tw, "LAST RESTART\t%s\n", truncateTableValue(formatPoolRestart(restart, time.Now()), 160))
	}
	if failure, ok := pool.ApplyFailure.Get(); ok {
		fmt.Fprintf(tw, "APPLY FAILING\t%s\n", truncateTableValue(formatPoolApplyFailure(failure, time.Now()), 160))
	}
	fmt.Fprintf(tw, "UPDATED\t%s\n", formatTime(pool.UpdatedAt))
	for _, condition := range poolWrongConditions(*pool) {
		fmt.Fprintf(tw, "CONDITION\t%s\n", truncateTableValue(formatPoolHealthCondition(condition), 120))
	}
	if message := poolStateMessage(*pool); message != "" {
		fmt.Fprintf(tw, "MESSAGE\t%s\n", truncateTableValue(sandboxcreate.OneLine(message), 120))
	}
	summary, snapshots := poolSnapshotsSummary(*pool)
	fmt.Fprintf(tw, "SNAPSHOTS\t%s\n", summary)
	if err := tw.Flush(); err != nil {
		return err
	}
	if snapshots == nil || summary == "none" {
		return nil
	}
	fmt.Fprintln(cmd.OutOrStdout())
	return writePoolSnapshots(cmd.OutOrStdout(), *snapshots, time.Now())
}

func (a *App) writePools(cmd *cobra.Command, pools []apimodel.Pool, defaultPoolID ...string) error {
	pools = sortedByRecency(pools, func(pool apimodel.Pool) time.Time { return recencyTime(pool.UpdatedAt, pool.CreatedAt) })
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), pools, func(pool apimodel.Pool) string { return pool.ID })
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"pools": pools})
	}
	defaultID := ""
	if len(defaultPoolID) > 0 {
		defaultID = defaultPoolID[0]
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tPROVIDER\tDEFAULT\tSTATE\tHEALTH\tREADY\tCPU\tMEMORY\tSTORAGE\tUPDATED\tMESSAGE")
	for _, pool := range pools {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%t\t%s\t%s\t%s\t%s\t%s\n",
			// A pool's name and message are written by whoever made the pool
			// or by its agent, so they are escaped before they reach a
			// terminal (REVIEW.md).
			terminalSafe(pool.ID),
			terminalSafe(pool.Name),
			terminalSafe(pool.ProviderInstanceId),
			formatDefaultMarker(pool.ID == defaultID),
			terminalSafe(string(pool.State)),
			terminalSafe(string(pool.Health.Or("unknown"))),
			pool.Ready,
			formatPoolCPU(pool.CpuVcpus),
			formatPoolBytes(pool.MemoryBytes),
			formatPoolBytes(pool.StorageBytes),
			formatTime(pool.UpdatedAt),
			truncateTableValue(sandboxcreate.OneLine(poolMessage(pool)), 80),
		)
	}
	return tw.Flush()
}

// formatPoolHostCredential says which provider credential a pool's host
// holds and how far it reaches (ADR 26-10-23-551 §4, ADR 26-11-11-080 §9):
// the machine's own in-machine credential, for which nothing is placed; an
// issued key, which expires and discobox renews; a sentinel, which the pool's
// proxy swaps for the provider's key; or the provider's own, which
// an older server placed and the next reconcile takes off; and the driver's
// machine token beside a key.
func formatPoolHostCredential(credential apimodel.PoolHostCredential, now time.Time) string {
	var parts []string
	switch credential.Key.Or("") {
	case apiclientgen.PoolHostCredentialKeyInMachine:
		// The machine token is the credential itself: said once.
		return "its machine's own in-machine credential, which reaches the org as the machine's owner; nothing is placed, and it ends with the machine"
	case apiclientgen.PoolHostCredentialKeyIssued:
		what := "an issued key"
		if id := credential.KeyId.Or(""); id != "" {
			what += " " + id
		}
		if expires, ok := credential.ExpiresAt.Get(); ok {
			if in := formatFutureTime(now, expires); in != "" {
				what += ", expiring " + in
			} else {
				what += ", expired"
			}
		}
		parts = append(parts, what)
	case apiclientgen.PoolHostCredentialKeySentinel:
		parts = append(parts, "a sentinel for the provider's key, which the pool's proxy swaps for the key only where the provider's driver sends it; the key is never on the host's disk")
	case apiclientgen.PoolHostCredentialKeyProvider:
		parts = append(parts, "the provider's own key, which an older server placed and the pool's next reconcile takes off")
	}
	if len(parts) > 0 {
		if scope := credential.Scope.Or(""); scope != "" {
			parts[0] += ", reaching the " + scope
		}
	}
	if credential.MachineToken.Or(false) {
		reach := "the org"
		// A sentinel's machine is shared, and so is its token's reach.
		if credential.Key.Or("") == apiclientgen.PoolHostCredentialKeySentinel {
			reach = "every shared machine of the org"
		}
		parts = append(parts, "the driver's machine token, which reaches "+reach)
	}
	return strings.Join(parts, "; and ")
}

// formatPoolApplyFailure says since when, and how many times, the pool's
// box has failed to take what moved in it, since when its host has been the
// cause, and why the latest attempt failed (ADR 26-12-08-241 §§1–2).
func formatPoolApplyFailure(failure apimodel.PoolApplyFailure, now time.Time) string {
	text := "since " + formatClockTime(failure.Since) + " (" + formatRelativeTime(now, failure.Since) + "), " +
		pluralCount(int64(failure.Failures), "attempt", "attempts")
	if hostSince, ok := failure.HostSince.Get(); ok {
		text += ", on its host since " + formatClockTime(hostSince)
	}
	if reason := sandboxcreate.OneLine(failure.Reason); reason != "" {
		text += ": " + reason
	}
	return text
}

// formatPoolRestart is the last restart of a pool's host that stopped its
// discoboxes (ADR 26-12-02-200 §5): when, why, and how many it stopped.
func formatPoolRestart(restart apimodel.PoolRestart, now time.Time) string {
	text := formatClockTime(restart.At) + " (" + formatRelativeTime(now, restart.At) + ")"
	if reason := sandboxcreate.OneLine(restart.Reason); reason != "" {
		text += ": " + reason
	}
	return text + "; it stopped " + pluralCount(int64(len(restart.SandboxIds)), "discobox", "discoboxes")
}

// formatPoolCPU renders a pool's CPU size, where zero means it is left to the
// provider and the host.
func formatPoolCPU(value float64) string {
	if value <= 0 {
		return "host"
	}
	return fmt.Sprintf("%.2f", value)
}

// formatPoolBytes renders a pool's memory or storage size, where zero means it
// is left to the provider and the host.
func formatPoolBytes(value int64) string {
	if value <= 0 {
		return "host"
	}
	return formatBytes(value)
}

// formatPoolMachine says the size a pool asks of its own machine and the
// size that machine was made at, on a provider that runs each pool in one
// (ADR 26-11-23-445 §8). The size asked is the server's resolution,
// poolMachineAskedSize, which falls back to the pool's own size where a
// pool-machine field is unset (ADR 26-11-29-024 §§1, 3); a server older
// than that resolves to the pool-machine fields alone, rounded up to whole
// vCPUs, and sends none, so those stand in for it. A size asked that the
// machine does not run at is waiting for the pool's next machine, since a
// running one is never replaced to resize it, and says so. False is a pool
// that asks no size and whose server records none: one on any other
// provider, or at the default.
func formatPoolMachine(pool apimodel.Pool) (string, bool) {
	var askedCPUs, askedMemory int64
	if size, ok := pool.PoolMachineAskedSize.Get(); ok {
		askedCPUs, askedMemory = max(size.Cpus.Or(0), 0), max(size.MemoryBytes.Or(0), 0)
	} else {
		if cpus := pool.PoolMachineCpuVcpus.Or(0); cpus > 0 {
			askedCPUs = int64(math.Ceil(cpus))
		}
		askedMemory = max(pool.PoolMachineMemoryBytes.Or(0), 0)
	}
	running, made := pool.PoolMachineSize.Get()
	if askedCPUs == 0 && askedMemory == 0 && !made {
		return "", false
	}
	runCPUs, runMemory := running.Cpus.Or(0), running.MemoryBytes.Or(0)
	asked := formatPoolMachineSize(askedCPUs, askedMemory)
	runs := formatPoolMachineSize(runCPUs, runMemory)
	switch {
	case (askedCPUs > 0 && runCPUs != askedCPUs) || (askedMemory > 0 && runMemory != askedMemory):
		return asked + "; runs at " + runs + " until the pool's machine is next made (recreate the pool to have it now)", true
	case runs != asked:
		return asked + "; runs at " + runs, true
	}
	return asked, true
}

// formatPoolMachineSize renders a pool machine's vCPUs and memory, where zero
// is the provider's default.
func formatPoolMachineSize(cpus, memoryBytes int64) string {
	cpu, memory := "default vCPUs", "default memory"
	if cpus > 0 {
		cpu = fmt.Sprintf("%d vCPU", cpus)
	}
	if memoryBytes > 0 {
		memory = formatBytes(memoryBytes) + " memory"
	}
	return cpu + ", " + memory
}

// formatPoolCapacity renders agent-reported available capacity.
func formatPoolCapacity(pool apimodel.Pool) string {
	return fmt.Sprintf("%.2f vCPU, %s memory, %s storage", pool.AvailableCpuVcpus, formatBytes(pool.AvailableMemoryBytes), formatBytes(pool.AvailableStorageBytes))
}

// poolMessage surfaces the most relevant human-readable detail on the pool.
//
// It is the error, or a condition the pool is held in: not yet up, its box
// not taking what moved in it, or its agent taking no new boxes for a reason
// it gives, such as a nearly full disk, or saying what it is impaired by. A status message
// would be narration of an operation in flight, and operations are not a thing
// the control plane records (ADR 0017 §2).
func poolMessage(pool apimodel.Pool) string {
	if message := poolStateMessage(pool); message != "" {
		return message
	}
	// A box that keeps what it last provisioned, because what moved did not
	// apply: the pool still serves, and says why it has not moved (ADR
	// 26-12-08-241 §2).
	if failure, ok := pool.ApplyFailure.Get(); ok {
		return "not updated: " + sandboxcreate.OneLine(failure.Reason)
	}
	if wrong := poolWrongConditions(pool); len(wrong) > 0 {
		c := wrong[0]
		return terminalSafe(poolhealth.Text(c.Type, c.Status, c.Message.Or("")))
	}
	return ""
}

// poolStateMessage is the pool's own error, or that it is not up yet: what
// poolMessage says before any health condition its agent reports.
func poolStateMessage(pool apimodel.Pool) string {
	if message, ok := pool.ErrorMessage.Get(); ok && strings.TrimSpace(message) != "" {
		return message
	}
	if !pool.Ready && pool.DesiredState == apiclientgen.PoolDesiredStatePresent {
		if step := sandboxcreate.PoolProvisionStatus(&pool); step != "" {
			return string(step)
		}
		return string(sandboxcreate.StepWaitingForPool)
	}
	return ""
}

// poolWrongConditions is the health conditions the pool's agent reports that
// say something is wrong (ADR 26-11-26-003, ADR 26-12-10-928): first those
// that keep it from taking boxes, then those it is impaired by and still
// takes them, each saying its own message. Ok and unmeasured ones are left
// out.
func poolWrongConditions(pool apimodel.Pool) []apimodel.PoolHealthCondition {
	var holding, impaired []apimodel.PoolHealthCondition
	for _, c := range pool.HealthConditions {
		switch {
		case !poolhealth.HealthyStatus(c.Status):
			holding = append(holding, c)
		case poolhealth.Wrong(c.Status):
			impaired = append(impaired, c)
		}
	}
	return append(holding, impaired...)
}

// formatPoolHealthCondition is one condition as `pool get` prints it: its
// type and status, since when, and its message. The agent's words are
// printed as text, never as terminal control.
func formatPoolHealthCondition(c apimodel.PoolHealthCondition) string {
	head := terminalSafe(c.Type + " " + c.Status)
	if since, ok := c.Since.Get(); ok {
		head += " since " + formatTime(since)
	}
	if message := c.Message.Or(""); message != "" {
		return head + ": " + terminalSafe(message)
	}
	return head
}

func (a *App) writeSecret(cmd *cobra.Command, secret *apimodel.Secret) error {
	if secret == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), secret)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "ID\t%s\n", secret.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", terminalSafe(secret.Name))
	fmt.Fprintf(tw, "TYPE\t%s\n", secret.Type)
	fmt.Fprintf(tw, "SENT TO\t%s\n", routesText(secret.Routes.Or(nil)))
	fmt.Fprintf(tw, "MAX BINDING TTL\t%s\n", formatBindingLimit(secret.MaxBindingTTLSeconds))
	if secret.AllowRaw.Or(false) {
		fmt.Fprintf(tw, "RAW\tallowed: a person, or a lead under a delegation passing it on raw, may hand a discobox the value itself\n")
	}
	// The sentinel shape, and whether somebody chose it: a set one is kept
	// when the value changes, a read one is re-read.
	if format := secret.Format.Or(""); format != "" {
		source := "read from the value"
		if secret.FormatSet.Or(false) {
			source = "set"
		}
		fmt.Fprintf(tw, "FORMAT\t%s (%s)\n", terminalSafe(format), source)
	}
	// What an OAuth credential is, which is the half of it that can be shown:
	// where it renews, what it may do, and when the access token goes stale.
	if oauth, ok := secret.OAuth.Get(); ok {
		if url := strings.TrimSpace(oauth.TokenUrl.Or("")); url != "" {
			fmt.Fprintf(tw, "RENEWS AT\t%s\n", terminalSafe(url))
		}
		if client := strings.TrimSpace(oauth.ClientId.Or("")); client != "" {
			fmt.Fprintf(tw, "CLIENT\t%s\n", terminalSafe(client))
		}
		if scopes, ok := oauth.Scopes.Get(); ok && len(scopes) > 0 {
			fmt.Fprintf(tw, "SCOPES\t%s\n", terminalSafe(strings.Join(scopes, " ")))
		}
		if plan := strings.TrimSpace(oauth.SubscriptionType.Or("")); plan != "" {
			fmt.Fprintf(tw, "PLAN\t%s\n", terminalSafe(plan))
		}
		if expires := oauth.AccessTokenExpiresAt.Or(0); expires > 0 {
			fmt.Fprintf(tw, "TOKEN EXPIRES\t%s\n", formatTime(time.UnixMilli(expires).UTC()))
		}
		// Whether it can renew itself at all: an OAuth credential that cannot
		// is one that will expire and stay expired.
		fmt.Fprintf(tw, "REFRESHABLE\t%t\n", oauth.Refreshable.Or(false))
	}
	// The account's plan windows, as the newest response that spent the
	// secret reported them.
	if _, ok := secret.PlanUsage.Get(); ok {
		fmt.Fprintf(tw, "PLAN USAGE\t%s\n", secretPlanColumn(*secret, time.Now()))
	}
	// A token's lifetime and how it is renewed (ADR 26-09-25-122): the
	// command is advice to whoever renews it, shown as they would type it.
	if command, ok := secret.RefreshCommand.Get(); ok && len(command) > 0 {
		fmt.Fprintf(tw, "REFRESH COMMAND\t%s\n", terminalSafe(refreshcmd.Join(command)))
	}
	if ttl := secret.TtlSeconds.Or(0); ttl > 0 {
		fmt.Fprintf(tw, "VALUE LIFETIME\t%s\n", formatSeconds(ttl))
	}
	if staleAt, ok := secret.StaleAt.Get(); ok {
		fmt.Fprintf(tw, "STALE AT\t%s\n", formatTime(staleAt))
	}
	fmt.Fprintf(tw, "CREATED\t%s\n", formatTime(secret.CreatedAt))
	fmt.Fprintf(tw, "UPDATED\t%s\n", formatTime(secret.UpdatedAt))
	return tw.Flush()
}

func (a *App) writeSecrets(cmd *cobra.Command, secrets []apimodel.Secret) error {
	secrets = sortedByRecency(secrets, func(secret apimodel.Secret) time.Time { return recencyTime(secret.UpdatedAt, secret.CreatedAt) })
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), secrets, func(secret apimodel.Secret) string { return secret.ID })
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"secrets": secrets})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tTYPE\tSENT TO\tMAX BINDING TTL\tPLAN USAGE\tUPDATED")
	now := time.Now()
	for _, secret := range secrets {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			secret.ID,
			terminalSafe(secret.Name),
			secret.Type,
			routesText(secret.Routes.Or(nil)),
			formatBindingLimit(secret.MaxBindingTTLSeconds),
			secretPlanColumn(secret, now),
			formatTime(secret.UpdatedAt),
		)
	}
	return tw.Flush()
}

func (a *App) writeSSHKey(cmd *cobra.Command, key *apimodel.SSHKey) error {
	if key == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), key)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "ID\t%s\n", key.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", terminalSafe(key.Name.Or("")))
	fmt.Fprintf(tw, "FINGERPRINT\t%s\n", key.Fingerprint)
	fmt.Fprintf(tw, "COMMENT\t%s\n", terminalSafe(key.Comment.Or("")))
	fmt.Fprintf(tw, "CREATED\t%s\n", formatTime(key.CreatedAt))
	return tw.Flush()
}

func (a *App) writeSSHKeys(cmd *cobra.Command, keys []apimodel.SSHKey) error {
	keys = sortedByRecency(keys, func(key apimodel.SSHKey) time.Time { return recencyTime(key.UpdatedAt, key.CreatedAt) })
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), keys, func(key apimodel.SSHKey) string { return key.ID })
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"sshKeys": keys})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tFINGERPRINT\tCOMMENT\tCREATED")
	for _, key := range keys {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			key.ID,
			terminalSafe(key.Name.Or("")),
			key.Fingerprint,
			terminalSafe(key.Comment.Or("")),
			formatTime(key.CreatedAt),
		)
	}
	return tw.Flush()
}

func (a *App) writePeer(cmd *cobra.Command, enrolled *apimodel.Peer) error {
	if enrolled == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), enrolled)
	}
	fmt.Fprintln(cmd.OutOrStdout(), enrolled.ID)
	return nil
}

func (a *App) writePeers(cmd *cobra.Command, ids []apimodel.Peer) error {
	ids = sortedByRecency(ids, func(id apimodel.Peer) time.Time { return recencyTime(id.UpdatedAt, id.CreatedAt) })
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), ids, func(id apimodel.Peer) string { return id.ID })
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"peers": ids})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PEER ID\tNAME\tCREATED")
	for _, id := range ids {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", id.ID, terminalSafe(id.Name.Or("")), formatTime(id.CreatedAt))
	}
	return tw.Flush()
}

// replacements, when given, are what approving each part would do to what
// the asking discobox already holds of the secret (ADR 26-11-02-022 §5).
func (a *App) writeSecretRequest(cmd *cobra.Command, request *apimodel.SecretRequest, replacements []partReplacement, grants *useGrants) error {
	if request == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), request)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "ID\t%s\n", request.ID)
	fmt.Fprintf(tw, "REQUESTED BY\t%s\n", request.RequestedBy)
	fmt.Fprintf(tw, "STATUS\t%s\n", request.Status)
	// What an agent asked for and why is the whole basis for approving it, so it
	// belongs in the detail view rather than only in the JSON.
	if name, ok := request.Name.Get(); ok && name != "" {
		fmt.Fprintf(tw, "CREDENTIAL\t%s\n", terminalSafe(name))
	}
	if envName, ok := request.EnvName.Get(); ok && envName != "" {
		fmt.Fprintf(tw, "ENV VAR\t%s\n", terminalSafe(envName))
	}
	if justification, ok := request.Justification.Get(); ok && justification != "" {
		fmt.Fprintf(tw, "WHY\t%s\n", terminalSafe(justification))
	}
	if asked := agentcreds.AskedGrantTTL(request.TtlSeconds.Or(0)); asked > 0 {
		fmt.Fprintf(tw, "WANTED FOR\t%s\n", lifetime.Label(asked))
	}
	// Each part, with its roles beside what their routes grant: a role's
	// name and description are the asking discobox's words, so the summary
	// worked out from its routes is never left out (ADR 26-11-02-022 §3).
	for _, part := range requestParts(request) {
		label := strings.ToUpper(part.label)
		fmt.Fprintf(tw, "%s\t%s\n", label, part.statusText(request.Status))
		fmt.Fprintf(tw, "%s ROUTES\t%s\n", label, routesText(part.part.Routes))
		if scope := part.part.ApprovedScope.Or(""); scope != "" {
			fmt.Fprintf(tw, "%s APPROVED SCOPE\t%s\n", label, scope)
		}
		if grant, ok := part.part.Grant.Get(); ok {
			fmt.Fprintf(tw, "%s CREDENTIAL REVISION\t%s / %d\n", label, terminalSafe(grant.SecretId), grant.SecretRevision)
			fmt.Fprintf(tw, "%s DELIVERY / MODE\t%s / %s\n", label, terminalSafe(grant.Delivery), terminalSafe(grant.Mode))
			if parent := grant.ParentBindingId.Or(""); parent != "" {
				fmt.Fprintf(tw, "%s PARENT\t%s\n", label, terminalSafe(parent))
			}
			if expiry, ok := grant.ExpiresAt.Get(); ok {
				fmt.Fprintf(tw, "%s GRANTED UNTIL\t%s\n", label, formatTime(expiry))
			}
			for _, list := range grant.RouteLists {
				restriction := routesText(list.Routes)
				if len(list.Routes) == 0 && (list.Source == "binding" || list.Source == "parent") {
					restriction = "No grant restriction"
				}
				fmt.Fprintf(tw, "%s GRANTED %s %s\t%s\n", label, terminalSafe(list.Source), terminalSafe(list.SourceId), restriction)
			}
		}
		for _, role := range partRoles(part.part) {
			fmt.Fprintf(tw, "%s ROLE\t%s\n", label, roleText(role))
			fmt.Fprintf(tw, "  GRANTS\t%s\n", terminalSafe(requestrole.Summary(role.Routes)))
			for _, note := range role.Notes() {
				fmt.Fprintf(tw, "  NOTE\t%s\n", terminalSafe(note))
			}
		}
		if !part.delegate {
			fmt.Fprintf(tw, "%s ASKED AS\t%s\n", label, askedAsText(part.part))
			if approvedAs := part.part.ApprovedAs.Or(""); approvedAs != "" {
				fmt.Fprintf(tw, "%s GRANTED AS\t%s\n", label, approvedAs)
			}
		}
		if bindingID := part.part.BindingId.Or(""); bindingID != "" {
			fmt.Fprintf(tw, "%s BINDING\t%s\n", label, bindingID)
		}
	}
	writeUseGrants(tw, grants, askedAs(request), approvalLifetime(request), time.Now())
	writeReplacements(tw, replacements, false)
	if secretID, ok := request.SecretId.Get(); ok && secretID != "" {
		fmt.Fprintf(tw, "SECRET\t%s\n", secretID)
	}
	if decidedBy, ok := request.DecidedBy.Get(); ok && decidedBy != "" {
		fmt.Fprintf(tw, "DECIDED BY\t%s\n", decidedBy)
	}
	if message := request.Message.Or(""); message != "" {
		fmt.Fprintf(tw, "MESSAGE\t%s\n", terminalSafe(message))
	}
	fmt.Fprintf(tw, "CREATED\t%s\n", formatTime(request.CreatedAt))
	fmt.Fprintf(tw, "UPDATED\t%s\n", formatTime(request.UpdatedAt))
	return tw.Flush()
}

// askedAsText is how a use part asks to be granted (ADR 26-11-03-329 §4).
func askedAsText(part apimodel.SecretRequestPart) string {
	if part.Add.Or(false) {
		return "add · in addition to what the discobox holds, for its own lifetime"
	}
	return "replace · the discobox's whole use of the credential"
}

// requestPart is one part of a request, as the CLI says it.
type requestPart struct {
	label    string
	delegate bool
	part     apimodel.SecretRequestPart
}

func (p requestPart) outcome() apiclientgen.SecretRequestPartOutcome {
	return p.part.Outcome.Or("")
}

// statusText is the part's answer, and what approving it lets the discobox
// do, which for the delegate part is not the thing a reader would assume.
func (p requestPart) statusText(requestStatus apiclientgen.SecretRequestStatus) string {
	status := string(p.outcome())
	if status == "" {
		status = string(requestStatus)
		if requestStatus != apiclientgen.SecretRequestStatusPending {
			status = "unanswered"
		}
	}
	if p.delegate {
		return status + " · to give the credential to the discoboxes it leads, not to use it"
	}
	return status + " · to use the credential itself"
}

// requestParts is the parts a request has, use first.
func requestParts(request *apimodel.SecretRequest) []requestPart {
	var parts []requestPart
	if use, ok := request.Use.Get(); ok {
		parts = append(parts, requestPart{label: "use", part: use})
	}
	if delegate, ok := request.Delegate.Get(); ok {
		parts = append(parts, requestPart{label: "delegate", delegate: true, part: delegate})
	}
	return parts
}

// partRoles is a part's policy files grouped by document.
func partRoles(part apimodel.SecretRequestPart) []requestrole.Role {
	policies := make([]requestrole.Policy, 0, len(part.Policies))
	for _, policy := range part.Policies {
		policies = append(policies, requestrole.Policy{
			File:        policy.File,
			Name:        policy.Name,
			Description: policy.Description.Or(""),
			Args:        policy.Args.Or(nil),
			Digest:      policy.Digest,
			UnusedArgs:  policy.UnusedArgs,
			Routes:      apiroute.Routes(policy.Routes),
		})
	}
	return requestrole.Group(policies)
}

// roleText is a role as one line: its name, its description marked as the
// asking discobox's words, and each occurrence's arguments. All of it is the
// discobox's, so it is escaped here.
func roleText(role requestrole.Role) string {
	text := role.Name
	if role.Description != "" {
		text += fmt.Sprintf(" — %q (the discobox's words)", role.Description)
	}
	if args := role.ArgsText(); args != "" {
		text += ": " + args
	}
	return terminalSafe(text)
}

// partsText is the compact list of a request's parts: "use, delegate".
func partsText(request apimodel.SecretRequest) string {
	var out []string
	for _, part := range requestParts(&request) {
		text := part.label
		if outcome := part.outcome(); outcome != "" {
			text += " " + string(outcome)
		}
		if len(part.part.Policies) > 0 {
			text += fmt.Sprintf(" (%d roles)", len(partRoles(part.part)))
		}
		out = append(out, text)
	}
	return strings.Join(out, ", ")
}

func (a *App) writeSecretRequests(cmd *cobra.Command, requests []apimodel.SecretRequest) error {
	requests = sortedByRecency(requests, func(request apimodel.SecretRequest) time.Time {
		return recencyTime(request.UpdatedAt, request.CreatedAt)
	})
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), requests, func(request apimodel.SecretRequest) string { return request.ID })
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"secretRequests": requests})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tCREDENTIAL\tVARIABLE\tPARTS\tSTATUS\tDISCOBOX\tREQUESTED BY\tUPDATED\tDECIDED BY\tMESSAGE")
	for _, request := range requests {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			request.ID,
			terminalSafe(request.Name.Or("")),
			// The variable is the asking discobox's own word, escaped as the
			// name beside it is (cli/REVIEW.md).
			terminalSafe(request.EnvName.Or("")),
			partsText(request),
			request.Status,
			request.SandboxId.Or(""),
			request.RequestedBy,
			formatTime(request.UpdatedAt),
			terminalSafe(request.DecidedBy.Or("")),
			terminalSafe(request.Message.Or("")),
		)
	}
	return tw.Flush()
}

func (a *App) writeHarness(cmd *cobra.Command, harness *apimodel.HarnessConfig) error {
	if harness == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), harness)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSLUG\tNAME\tEXTENDS\tBUNDLE\tBUNDLE DIGEST\tMANIFEST DIGEST\tRUN COMMAND\tSECRETS\tUPDATED")
	fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", harness.ID, harness.Slug, terminalSafe(harness.Name), harness.Extends.Or(""), terminalSafe(harness.Bundle.Or("")), harness.BundleDigest.Or(""), harness.ManifestDigest.Or(""), terminalSafe(strings.Join(harness.RunCommand, " ")), formatHarnessSecrets(harness.Secrets.Or(nil)), formatTime(harness.UpdatedAt))
	if err := tw.Flush(); err != nil {
		return err
	}
	if err := writeHarnessEnv(cmd, harness); err != nil {
		return err
	}
	files := harnessEffectiveFiles(harness)
	if len(files) == 0 {
		return nil
	}
	// Each path once, as a discobox is given it, and which set it comes from:
	// what --remove-file can take back is what says "yours".
	fmt.Fprintln(cmd.OutOrStdout())
	tw = tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FILE\tFROM\tCREATE-ONLY")
	for _, file := range files {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", terminalSafe(file.Path), formatHarnessFileSource(file), formatRequired(file.CreateOnly.Or(false)))
	}
	return tw.Flush()
}

// writeHarnessEnv lists the environment a new discobox on harness gets, each
// variable once, and whether it is the bundle's or one the person set: what
// --remove-env can take back is what says "yours". A value the person set
// that the server holds back — at a variable the discobox runs on, or one the
// harness has since declared for a credential — is listed as not delivered,
// with the bundle's value, if any, that a discobox gets instead.
func writeHarnessEnv(cmd *cobra.Command, harness *apimodel.HarnessConfig) error {
	bundle, overrides := harness.Env.Or(nil), harness.EnvOverrides.Or(nil)
	if len(bundle) == 0 && len(overrides) == 0 {
		return nil
	}
	var declared []string
	for _, secret := range harness.Secrets.Or(nil) {
		declared = append(declared, secret.Name)
	}
	for _, provider := range harness.Providers {
		declared = append(declared, provider.EnvName)
	}
	names := slices.Sorted(maps.Keys(bundle))
	for name := range overrides {
		if _, ok := bundle[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	fmt.Fprintln(cmd.OutOrStdout())
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ENV\tVALUE\tFROM")
	for _, name := range names {
		bundleValue, inBundle := bundle[name]
		override, overridden := overrides[name]
		_, credential := harnesscred.CredentialVariable(name, declared)
		switch {
		case overridden && (credential || sandboxconfig.RuntimeEnvVar(name)):
			fmt.Fprintf(tw, "%s\t%s\t%s\n", terminalSafe(name), terminalSafe(override), "yours, not delivered: the harness holds this variable for a credential or the discobox runs on it")
			if inBundle {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", terminalSafe(name), terminalSafe(bundleValue), "bundle")
			}
		case overridden && inBundle:
			fmt.Fprintf(tw, "%s\t%s\t%s\n", terminalSafe(name), terminalSafe(override), "yours (over bundle)")
		case overridden:
			fmt.Fprintf(tw, "%s\t%s\t%s\n", terminalSafe(name), terminalSafe(override), "yours")
		default:
			fmt.Fprintf(tw, "%s\t%s\t%s\n", terminalSafe(name), terminalSafe(bundleValue), "bundle")
		}
	}
	return tw.Flush()
}

// formatHarnessFileSource names the set a harness file comes from, and the
// one beneath it that it overrides.
func formatHarnessFileSource(file harnessFile) string {
	name := func(source tui.HarnessFileSource) string {
		switch source {
		case tui.HarnessFileOverride:
			return "yours"
		default:
			return "bundle"
		}
	}
	from := name(file.Source)
	if len(file.Shadows) > 0 {
		from += " (over " + name(file.Shadows[0]) + ")"
	}
	return from
}

// writeHarnesses lists the harness configs. signIns is each one's sign-in
// state by ID, nil from a server that does not say.
func (a *App) writeHarnesses(cmd *cobra.Command, harnesses []apimodel.HarnessConfig, defaultID string, signIns map[string]sandboxcreate.SignInState) error {
	harnesses = sortedByRecency(harnesses, func(harness apimodel.HarnessConfig) time.Time {
		return recencyTime(harness.UpdatedAt, harness.CreatedAt)
	})
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), harnesses, func(harness apimodel.HarnessConfig) string { return harness.ID })
	}
	if a.output == "json" {
		out := map[string]any{"harnessConfigs": harnesses}
		if signIns != nil {
			states := make(map[string]sandboxcreate.SignInStatus, len(signIns))
			for id, state := range signIns {
				states[id] = state.State
			}
			out["signInStates"] = states
		}
		return writeTerminalSafeJSON(cmd.OutOrStdout(), out)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSLUG\tNAME\tDEFAULT\tSIGN-IN\tRUN COMMAND\tUPDATED\tEXTENDS")
	for _, harness := range harnesses {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", harness.ID, harness.Slug, terminalSafe(harness.Name), formatDefaultMarker(harness.ID == defaultID), cmp.Or(signIns[harness.ID].Label(), "-"), terminalSafe(strings.Join(harness.RunCommand, " ")), formatTime(harness.UpdatedAt), harness.Extends.Or(""))
	}
	return tw.Flush()
}

func (a *App) writeHarnessSecretBindings(cmd *cobra.Command, declarations []apimodel.HarnessConfigSecret, bindings []apimodel.SecretBinding) error {
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"secrets": declarations, "secretBindings": bindings})
	}
	boundByEnv := make(map[string]string, len(bindings))
	for _, b := range bindings {
		if env := b.EnvVar.Or(""); env != "" {
			boundByEnv[env] = b.SecretName.Or(b.SecretId)
		}
	}
	// Show every declared env var, then any binding for an env the definition
	// didn't declare (e.g. a custom secret the user added). -q prints the env
	// names alone.
	seen := map[string]struct{}{}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	if !a.quiet {
		fmt.Fprintln(tw, "ENV\tREQUIRED\tONE-OF GROUP\tBOUND SECRET")
	}
	for _, decl := range declarations {
		seen[decl.Name] = struct{}{}
		if a.quiet {
			fmt.Fprintln(tw, decl.Name)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", terminalSafe(decl.Name), formatRequired(decl.Required.Or(false)), formatOneOfGroup(decl.OneOfGroup.Or("")), formatBoundSecret(boundByEnv[decl.Name]))
	}
	for _, b := range bindings {
		env := b.EnvVar.Or("")
		if env == "" {
			continue
		}
		if _, ok := seen[env]; ok {
			continue
		}
		if a.quiet {
			fmt.Fprintln(tw, env)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", env, "-", "-", formatBoundSecret(b.SecretName.Or(b.SecretId)))
	}
	return tw.Flush()
}

func formatRequired(required bool) string {
	if required {
		return "yes"
	}
	return "no"
}

func formatOneOfGroup(group string) string {
	if group == "" {
		return "-"
	}
	return group
}

func formatBoundSecret(secretID string) string {
	if secretID == "" {
		return "—"
	}
	return terminalSafe(secretID)
}

func formatHarnessSecrets(secrets []apimodel.HarnessConfigSecret) string {
	if len(secrets) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if secret.Required.Or(false) {
			parts = append(parts, terminalSafe(secret.Name)+" (required)")
		} else {
			parts = append(parts, terminalSafe(secret.Name)+" (optional)")
		}
	}
	return strings.Join(parts, ", ")
}

func formatDefaultMarker(isDefault bool) string {
	if isDefault {
		return "yes"
	}
	return ""
}

func (a *App) writeJobs(cmd *cobra.Command, jobs []apimodel.Job) error {
	jobs = sortedByRecency(jobs, func(job apimodel.Job) time.Time { return recencyTime(job.UpdatedAt, job.CreatedAt) })
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), jobs, func(job apimodel.Job) string { return job.ID })
	}
	if a.output == "json" {
		return writeJSON(cmd.OutOrStdout(), map[string]any{"jobs": jobs})
	}
	now := time.Now()
	rows := make([][]string, 0, len(jobs))
	errors := make([]string, 0, len(jobs))
	for _, job := range jobs {
		message := truncateTableValue(job.Message.Or(""), 40)
		rows = append(rows, []string{
			job.ID,
			job.Type,
			string(job.Status),
			strconv.Itoa(job.Attempts),
			job.ResourceType + "/" + job.ResourceId,
			formatTime(job.CreatedAt),
			formatFutureTime(now, job.ScheduledAt),
			message,
		})
		errors = append(errors, compactTableValue(job.Error.Or("")))
	}
	errorWidth := jobsTableErrorWidth(terminalWidth(cmd.OutOrStdout()), rows)
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTYPE\tSTATUS\tATTEMPTS\tRESOURCE\tCREATED\tNEXT\tMESSAGE\tERROR")
	for i, row := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			row[0],
			row[1],
			row[2],
			row[3],
			row[4],
			row[5],
			row[6],
			row[7],
			truncateTableValue(errors[i], errorWidth),
		)
	}
	return tw.Flush()
}

// sortedByRecency orders a listing most-recently-touched first, the default for
// every CLI listing. recency reports the time a value was last touched; use
// recencyTime to fall back to the creation time for resources that do not track
// an update time. It is never nil, so an empty listing is [] in JSON.
func sortedByRecency[T any](values []T, recency func(T) time.Time) []T {
	out := append([]T{}, values...)
	sort.SliceStable(out, func(i, j int) bool {
		return recency(out[i]).After(recency(out[j]))
	})
	return out
}

// recencyTime is the time a resource was last touched: its update time, or its
// creation time when the resource has no update time (either unset or not
// tracked at all).
func recencyTime(updatedAt, createdAt time.Time) time.Time {
	if updatedAt.IsZero() {
		return createdAt
	}
	return updatedAt
}

func (a *App) writeJob(cmd *cobra.Command, job *apimodel.Job) error {
	if a.output == "json" {
		return writeJSON(cmd.OutOrStdout(), job)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintf(tw, "ID\t%s\n", job.ID)
	fmt.Fprintf(tw, "TYPE\t%s\n", job.Type)
	fmt.Fprintf(tw, "STATUS\t%s\n", job.Status)
	fmt.Fprintf(tw, "ATTEMPTS\t%d\n", job.Attempts)
	if job.WorkerId.Set && job.WorkerId.Value != "" {
		fmt.Fprintf(tw, "WORKER\t%s\n", job.WorkerId.Value)
	}
	fmt.Fprintf(tw, "RESOURCE\t%s\n", shortResourceID(job.ResourceType, job.ResourceId))
	fmt.Fprintf(tw, "SCHEDULED\t%s\n", formatTime(job.ScheduledAt))
	if job.StartedAt.Set && !job.StartedAt.Value.IsZero() {
		fmt.Fprintf(tw, "STARTED\t%s\n", formatTime(job.StartedAt.Value))
	}
	if job.CompletedAt.Set && !job.CompletedAt.Value.IsZero() {
		fmt.Fprintf(tw, "COMPLETED\t%s\n", formatTime(job.CompletedAt.Value))
	}
	fmt.Fprintf(tw, "CREATED\t%s\n", formatTime(job.CreatedAt))
	fmt.Fprintf(tw, "UPDATED\t%s\n", formatTime(job.UpdatedAt))
	if job.Message.Set && job.Message.Value != "" {
		fmt.Fprintf(tw, "MESSAGE\t%s\n", job.Message.Value)
	}
	if metadata := rawTableValue(job.Metadata); metadata != "" {
		fmt.Fprintf(tw, "METADATA\t%s\n", metadata)
	}
	if job.Error.Set && job.Error.Value != "" {
		fmt.Fprintf(tw, "ERROR\t%s\n", job.Error.Value)
	}
	return tw.Flush()
}

func parseIDArg(value, name string) (string, error) {
	id := strings.TrimSpace(value)
	if id == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return id, nil
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return formatRelativeTime(time.Now(), value)
}

func formatFutureTime(now, value time.Time) string {
	if value.IsZero() || !value.After(now) {
		return ""
	}
	return formatRelativeTime(now, value)
}

func formatBytes(value int64) string {
	const unit = 1024
	if value < unit {
		return fmt.Sprintf("%dB", value)
	}
	div := int64(unit)
	exp := 0
	for n := value / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(value)/float64(div), "KMGTPE"[exp])
}

// formatBindingLimit says a secret's ceiling on binding lifetimes. Zero is not
// absence here — it is the meaningful answer "no limit", so it is spelled out
// rather than left blank the way an unset duration is.
func formatBindingLimit(seconds int64) string {
	if seconds <= 0 {
		return "forever"
	}
	return formatSeconds(seconds)
}

// formatSeconds spells a duration the way a flag takes one, without the zero
// units time.Duration.String adds: 24h, not 24h0m0s.
func formatSeconds(value int64) string {
	if value <= 0 {
		return ""
	}
	s := (time.Duration(value) * time.Second).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func formatRelativeTime(now, value time.Time) string {
	if value.IsZero() {
		return ""
	}
	d := now.Sub(value)
	suffix := "ago"
	if d < 0 {
		d = -d
		suffix = "from now"
	}
	unit := "second"
	amount := int64(d.Round(time.Second) / time.Second)
	switch {
	case amount < 60:
		if amount < 1 {
			amount = 1
		}
	case amount < 60*60:
		unit = "minute"
		amount = int64(d.Round(time.Minute) / time.Minute)
	case amount < 24*60*60:
		unit = "hour"
		amount = int64(d.Round(time.Hour) / time.Hour)
	case amount < 30*24*60*60:
		unit = "day"
		amount = int64(d.Round(24*time.Hour) / (24 * time.Hour))
	case amount < 365*24*60*60:
		unit = "month"
		amount = int64(d.Round(30*24*time.Hour) / (30 * 24 * time.Hour))
	default:
		unit = "year"
		amount = int64(d.Round(365*24*time.Hour) / (365 * 24 * time.Hour))
	}
	if amount < 1 {
		amount = 1
	}
	plural := ""
	if amount != 1 {
		plural = "s"
	}
	return fmt.Sprintf("%d %s%s %s", amount, unit, plural, suffix)
}

func compactTableValue(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\n", " ")
	return strings.Join(strings.Fields(value), " ")
}

// sandboxNameColumnWidth is how much of a discobox's name every rendering that
// names a discobox to be read prints: the listing, the single-discobox view,
// and the per-discobox header the resources view writes above a process table.
// It is shared with the matching in sandboxListedAs, so a name typed back off
// any of them resolves at exactly the width it was shown at, and widening the
// column cannot quietly stop the longer names it now prints from resolving.
//
// The one rendering left out is the resources table itself (`resources.go`),
// which prints the same field narrower because its other columns are numbers. A
// name cut at that width is not one this resolves — that table leads with the
// discobox ID, which is what it expects to be named from.
const sandboxNameColumnWidth = 40

func truncateTableValue(value string, maxTableValueLength int) string {
	value = compactTableValue(value)
	runes := []rune(value)
	if len(runes) <= maxTableValueLength {
		return value
	}
	if maxTableValueLength <= 1 {
		return string(runes[:maxTableValueLength])
	}
	return string(runes[:maxTableValueLength-1]) + "…"
}

func rawTableValue(value []byte) string {
	value = []byte(strings.TrimSpace(string(value)))
	if len(value) == 0 || string(value) == "null" {
		return ""
	}
	return string(value)
}

func jobsTableErrorWidth(terminalColumns int, rows [][]string) int {
	const (
		defaultErrorWidth = 80
		minErrorWidth     = 20
		separatorWidth    = 2
	)
	if terminalColumns <= 0 {
		return defaultErrorWidth
	}
	widths := []int{
		len("ID"),
		len("TYPE"),
		len("STATUS"),
		len("ATTEMPTS"),
		len("RESOURCE"),
		len("CREATED"),
		len("NEXT"),
		len("MESSAGE"),
	}
	for _, row := range rows {
		for i, value := range row {
			if width := runeLen(value); width > widths[i] {
				widths[i] = width
			}
		}
	}
	used := 0
	for _, width := range widths {
		used += width
	}
	// Nine table columns produce eight gaps in tabwriter's padded output.
	used += separatorWidth * 8
	available := terminalColumns - used
	if available < minErrorWidth {
		return minErrorWidth
	}
	return available
}

func terminalWidth(w io.Writer) int {
	file, ok := w.(*os.File)
	if !ok {
		return 0
	}
	width, _, err := term.GetSize(int(file.Fd()))
	if err != nil || width <= 0 {
		return 0
	}
	return width
}

func terminalHeight(w io.Writer) int {
	file, ok := w.(*os.File)
	if !ok {
		return 0
	}
	_, height, err := term.GetSize(int(file.Fd()))
	if err != nil || height <= 0 {
		return 0
	}
	return height
}

// formatRawJSON is a JSON value on one line.
func formatRawJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return string(raw)
	}
	return compact.String()
}

func runeLen(value string) int {
	return len([]rune(value))
}

func optString(value string) apiclientgen.OptString {
	if strings.TrimSpace(value) == "" {
		return apiclientgen.OptString{}
	}
	return apiclientgen.NewOptString(value)
}

// routesText is where a credential may be sent, as a table says it: each
// route as it is typed, or "nowhere" for none (ADR 26-10-27-880 §1).
func routesText(routes []apimodel.SecretRoute) string {
	if len(routes) == 0 {
		return "nowhere"
	}
	out := make([]string, 0, len(routes))
	for _, route := range apiroute.Routes(routes) {
		out = append(out, secretroute.Format(route))
	}
	// Joined by "; ", since a comma is part of a route. Escaped here, for
	// every caller: a request's routes and a child binding's are a
	// discobox's own words (cli/REVIEW.md).
	return terminalSafe(strings.Join(out, "; "))
}

// formatPoolProfiling is whether the pool's processes serve pprof profiles.
// A server from before the setting says nothing, and its pools serve none.
func formatPoolProfiling(pool apimodel.Pool) string {
	if pool.Profiling.Or(false) {
		return "on"
	}
	return "off"
}

// formatPoolAgentTLS is how the pool reaches its discoboxes' agents (ADR
// 26-10-29-481 §3). A server from before the setting says nothing, and its
// pools reach them over plain HTTP.
func formatPoolAgentTLS(pool apimodel.Pool) string {
	disabled, ok := pool.DisableAgentEndpointTls.Get()
	if !ok || disabled {
		return "off"
	}
	return "on"
}
