package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/execstream/client"
	"github.com/discobox-ai/discobox/pkg/programstatus"
)

// send, send-key, capture and wait drive a discobox's terminal from the top
// level, named as rex names them (ADR 26-11-04-204 §§2-5). A rex block is a
// discobox terminal and a rex session a discobox. Each takes its DISCOBOX
// first and always — a script that drove the wrong box because only one was
// running is worse than one that fails — and the terminal by -t, primary by
// default. The raw forms stay under `admin terminal`.

// defaultIdle is how long `--until idle` waits for the terminal to be quiet
// when it names no duration.
const defaultIdle = 5 * time.Second

// terminalFlag adds -t/--terminal to cmd, primary by default, completed from
// the terminals of the discobox already named.
func (a *App) terminalFlag(cmd *cobra.Command, terminal *string) {
	cmd.Flags().StringVarP(terminal, "terminal", "t", primaryExecID, "use `TERMINAL`")
	_ = cmd.RegisterFlagCompletionFunc("terminal", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return a.completeTerminals(cmd, args[:1], toComplete)
	})
}

// completeDiscoboxFirst completes a DISCOBOX first, and nothing after it.
func (a *App) completeDiscoboxFirst(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return a.completeSandboxes(cmd, args, toComplete)
}

// driveTerminal resolves the discobox and terminal one of these commands
// names, and gives the App aimed at the discobox's server.
func (a *App) driveTerminal(cmd *cobra.Command, discobox, terminal string) (*App, string, string, string, *apiclientgen.Client, error) {
	a, projectID, sandboxID, api, err := a.selectSandbox(cmd, discobox)
	if err != nil {
		return nil, "", "", "", nil, err
	}
	terminalID, err := a.resolveSandboxExecID(cmd.Context(), projectID, sandboxID, terminal)
	if err != nil {
		return nil, "", "", "", nil, err
	}
	return a, projectID, sandboxID, terminalID, api, nil
}

// sendTerminalInput types parts into the terminal, printing nothing unless
// -o json asks for the route's answer, as rex's send prints nothing.
func (a *App) sendTerminalInput(cmd *cobra.Command, discobox, terminal string, parts []apimodel.SandboxExecInputPart) error {
	a, projectID, sandboxID, terminalID, api, err := a.driveTerminal(cmd, discobox, terminal)
	if err != nil {
		return err
	}
	res, err := api.SendSandboxExecInput(cmd.Context(), &apimodel.SandboxExecInputBody{Input: parts},
		apiclientgen.SendSandboxExecInputParams{ProjectId: projectID, SandboxId: sandboxID, ExecId: terminalID})
	if err != nil {
		return err
	}
	result, err := expectResponse[apimodel.SandboxExecInputResult](res)
	if err != nil {
		return err
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), result)
	}
	return nil
}

func (a *App) newSendCommand() *cobra.Command {
	var terminal string
	cmd := &cobra.Command{
		Use:   "send DISCOBOX TEXT...",
		Short: "Send text to a discobox's terminal",
		Long: `Type TEXT into a discobox's terminal without attaching: the words, joined by
single spaces, all of them text. It arrives as a paste when the program asked
for bracketed paste, so a message with newlines in it stays one message.

It never presses Enter: submit with "discobox send-key DISCOBOX Enter". Then
"discobox wait" counts from this input, so it never misses the answer. It
prints nothing; -o json prints the resume point.`,
		Example: `  discobox send mybox 'run the tests again' && discobox send-key mybox Enter
  discobox send mybox -t term_1 'ls -la'`,
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: a.completeDiscoboxFirst,
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args[1:], " ")
			if text == "" {
				return fmt.Errorf("nothing to send")
			}
			return a.sendTerminalInput(cmd, args[0], terminal, []apimodel.SandboxExecInputPart{{Text: apiclientgen.NewOptString(text)}})
		},
	}
	a.terminalFlag(cmd, &terminal)
	return cmd
}

// sendKeyNames is the key names send-key's help lists, in tmux's spelling
// first (terminalKeyNames takes the API's own beside them).
const sendKeyNames = `Enter, Tab, Escape (Esc), BSpace, DC (Delete), Up, Down, Left, Right, Home,
End, PPage (PageUp), NPage (PageDown), Space, and C-a through C-z (^A too)`

func (a *App) newSendKeyCommand() *cobra.Command {
	var terminal string
	cmd := &cobra.Command{
		Use:   "send-key DISCOBOX KEY...",
		Short: "Send key presses to a discobox's terminal",
		Long: `Press each KEY in a discobox's terminal, in order, without attaching. Keys are
named as tmux names them:

  ` + strings.ReplaceAll(sendKeyNames, "\n", "\n  ") + `

A word that names no key is refused, never typed: text is "discobox send". It
prints nothing; -o json prints the resume point.`,
		Example: `  discobox send-key mybox Enter
  discobox send-key mybox C-c
  discobox send-key mybox Escape Up Enter`,
		Args: cobra.MinimumNArgs(2),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return a.completeSandboxes(cmd, args, toComplete)
			}
			keys := []string{"Space"}
			for key := range terminalKeyNames {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			return keys, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			parts, err := terminalKeyParts(args[1:])
			if err != nil {
				return err
			}
			return a.sendTerminalInput(cmd, args[0], terminal, parts)
		},
	}
	a.terminalFlag(cmd, &terminal)
	return cmd
}

// terminalKeyParts is each key name as the input route takes it, refusing a
// word that names no key.
func terminalKeyParts(keys []string) ([]apimodel.SandboxExecInputPart, error) {
	parts := make([]apimodel.SandboxExecInputPart, 0, len(keys))
	for _, key := range keys {
		// Space is a key here, never a pasted " " (admin terminal input's
		// reading of it), which a program in bracketed paste takes as text.
		name, ok := terminalKeyNames[key]
		if key == "Space" {
			name, ok = key, true
		}
		if !ok {
			return nil, fmt.Errorf("%q names no key; keys are %s. Text is \"discobox send\"", key, strings.ReplaceAll(sendKeyNames, "\n", " "))
		}
		parts = append(parts, apimodel.SandboxExecInputPart{Key: apiclientgen.NewOptString(name)})
	}
	return parts, nil
}

// terminalExitedNote tells a person reading a capture that the terminal's
// program has exited: its screen is the last it drew, and nothing typed into
// it is read. It goes to stderr, so what is piped on is still only the screen.
const terminalExitedNote = "The terminal's program has exited: this is its last screen, and it takes no more input."

func (a *App) newCaptureCommand() *cobra.Command {
	var terminal string
	var scrollback int64
	var trim bool
	cmd := &cobra.Command{
		Use:   "capture DISCOBOX",
		Short: "Print a discobox's screen and scrollback",
		Long: `Print what a discobox's terminal shows, as a person looking at it would read it:
the rendered screen, not the escape sequences that drew it. Reading does not
attach, resize the terminal, or count as activity.

Every row of the screen is printed, blank ones included, so a row can be found
by its place on the screen; --trim drops the blank rows below the last line
written. A discobox that is not running is read from the screen it last
posted, and says so on stderr. One still starting, or being repaired, has no
screen yet: capture says so on stderr and exits 124, without waiting for it.
A terminal whose program has exited shows its last screen for a while, and
says so on stderr too.`,
		Example: `  discobox capture mybox
  discobox capture mybox --scrollback 200 --trim`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeDiscoboxFirst,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, terminalID, api, err := a.driveTerminal(cmd, args[0], terminal)
			if err != nil {
				return err
			}
			params := apiclientgen.GetSandboxExecScreenParams{ProjectId: projectID, SandboxId: sandboxID, ExecId: terminalID}
			if scrollback > 0 {
				params.Scrollback = apiclientgen.NewOptInt64(scrollback)
			}
			screen, status, _, refused := refusal[apimodel.SandboxExecScreen](api.GetSandboxExecScreen(cmd.Context(), params))
			if refused != nil {
				if status == 0 {
					return refused
				}
				return captureRefused(cmd.Context(), cmd.ErrOrStderr(), api, projectID, sandboxID, refused)
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), screen)
			}
			noteStoredAnswer(cmd, screen.ObservedAt.Or(time.Time{}))
			if screen.Exited {
				fmt.Fprintln(cmd.ErrOrStderr(), terminalExitedNote)
			}
			text := screenText(screen)
			if !trim {
				text = strings.Join(append(slices.Clone(screen.Scrollback), screen.Lines...), "\n") + "\n"
			}
			_, err = io.WriteString(cmd.OutOrStdout(), text)
			return err
		},
	}
	a.terminalFlag(cmd, &terminal)
	cmd.Flags().Int64Var(&scrollback, "scrollback", 0, "also print up to `N` lines above the screen")
	cmd.Flags().BoolVar(&trim, "trim", false, "drop the blank rows below the last line written")
	return cmd
}

// waitUntil is what `wait --until` asked for, as the wait route takes it.
type waitUntil struct {
	hooks []string
	// bare are the hooks named by a bare word, which the box's harness must
	// publish; one written hook:NAME is not checked (ADR 26-12-01-879 §3).
	bare    []string
	program []apimodel.SandboxExecWaitProgramState
	quiet   time.Duration
	exit    bool
}

// The kinds a blocked program may be waiting on: the three it reports over
// OSC 7501, and the two its box's waiting tags give a primary terminal whose
// program has ended its turn (ADR 26-12-04-064).
var blockedKinds = []string{
	string(programstatus.Permission), string(programstatus.Question), string(programstatus.Auth),
	string(programstatus.NeedsInput), string(programstatus.TaggedBlocked),
}

// parseWaitUntil reads each --until: blocked[:KIND], done, error, idle[=DURATION],
// exit, or a hook by name, hook:NAME for one named like a keyword or one the
// box's harness does not publish (ADR 26-11-04-204 §3, ADR 26-12-01-879 §3).
// A word that looks like a misspelled keyword is refused rather than waited
// on as a hook (nearWaitKeyword).
func parseWaitUntil(values []string) (waitUntil, error) {
	var until waitUntil
	if len(values) == 0 {
		return until, fmt.Errorf("nothing to wait for: give --until blocked, done, error, idle, exit, or a hook")
	}
	for _, value := range values {
		switch {
		case value == "blocked":
			until.program = append(until.program, apimodel.SandboxExecWaitProgramState{State: apiclientgen.SandboxExecWaitProgramStateStateBlocked})
		case strings.HasPrefix(value, "blocked:"):
			kind := strings.TrimPrefix(value, "blocked:")
			if !slices.Contains(blockedKinds, kind) {
				return until, fmt.Errorf("--until %s: a blocked kind is %s", value, strings.Join(blockedKinds, ", "))
			}
			until.program = append(until.program, apimodel.SandboxExecWaitProgramState{
				State: apiclientgen.SandboxExecWaitProgramStateStateBlocked,
				Kind:  apiclientgen.NewOptSandboxExecWaitProgramStateKind(apiclientgen.SandboxExecWaitProgramStateKind(kind)),
			})
		case value == "finished":
			return until, fmt.Errorf("--until finished was removed; use --until done --until idle --until error (hook:finished for a hook of that name)")
		case value == "done" || value == "error":
			until.program = append(until.program, apimodel.SandboxExecWaitProgramState{
				State: apiclientgen.SandboxExecWaitProgramStateState(value),
			})
		case value == "idle" || strings.HasPrefix(value, "idle="):
			if until.quiet == 0 {
				until.program = append(until.program, apimodel.SandboxExecWaitProgramState{
					State: apiclientgen.SandboxExecWaitProgramStateStateIdle,
				})
			}
			quiet := defaultIdle
			if text, ok := strings.CutPrefix(value, "idle="); ok {
				parsed, err := time.ParseDuration(text)
				if err != nil || parsed < time.Second || parsed%time.Second != 0 {
					return until, fmt.Errorf("--until %s: idle is a whole number of seconds, such as idle=10s", value)
				}
				quiet = parsed
			}
			if until.quiet == 0 || quiet < until.quiet {
				until.quiet = quiet
			}
		case value == "exit":
			until.exit = true
		case strings.HasPrefix(value, "hook:"):
			hook := strings.TrimPrefix(value, "hook:")
			if hook == "" {
				return until, fmt.Errorf("--until %s names no hook", value)
			}
			until.hooks = append(until.hooks, hook)
		default:
			if suggestion, ok := nearWaitKeyword(value); ok {
				return until, fmt.Errorf("unknown --until %q; did you mean %q? (hook:%s for a hook of that name)", value, suggestion, value)
			}
			until.hooks = append(until.hooks, value)
			until.bare = append(until.bare, value)
		}
	}
	// An agent failure ends any wait on an agent state (ADR 26-12-01-895 §3).
	if len(until.program) > 0 && !slices.ContainsFunc(until.program, func(state apimodel.SandboxExecWaitProgramState) bool {
		return state.State == apiclientgen.SandboxExecWaitProgramStateStateError
	}) {
		until.program = append(until.program, apimodel.SandboxExecWaitProgramState{State: apiclientgen.SandboxExecWaitProgramStateStateError})
	}
	return until, nil
}

// waitKeywords are the --until words that are not hook names.
var waitKeywords = []string{"blocked", "done", "error", "idle", "exit"}

// nearWaitKeyword reports the --until a hook-name word is most likely a
// misspelling of. The word, or its part before a ":" or "=" (blocked:KIND,
// idle=DURATION), is one edit (a letter added, dropped, changed or two
// swapped) from a keyword, or the keyword with up to two letters added after
// it ("exited"), ignoring case. A hook no harness emits never fires, so a
// misspelled keyword read as one would wait until --for runs out; a real hook
// named like this is still written hook:NAME, as one named like a keyword is.
func nearWaitKeyword(word string) (string, bool) {
	head, rest, hasArgument := strings.Cut(word, ":")
	if eq := strings.IndexByte(word, '='); eq >= 0 && (!hasArgument || eq < len(head)) {
		head, rest, hasArgument = word[:eq], word[eq+1:], true
	}
	lower := strings.ToLower(head)
	for _, keyword := range waitKeywords {
		extra, isPrefix := strings.CutPrefix(lower, keyword)
		if osaDistance(lower, keyword) > 1 && (!isPrefix || len(extra) > 2) {
			continue
		}
		switch {
		case !hasArgument:
			return keyword, true
		case keyword == "blocked":
			return "blocked:" + rest, true
		case keyword == "idle":
			return "idle=" + rest, true
		default:
			return keyword, true
		}
	}
	return "", false
}

// osaDistance is the optimal string alignment distance between a and b: the
// fewest single-byte insertions, deletions, substitutions and adjacent
// transpositions that turn one into the other.
func osaDistance(a, b string) int {
	// rows[i][j] is the distance between a[:i] and b[:j].
	rows := make([][]int, len(a)+1)
	for i := range rows {
		rows[i] = make([]int, len(b)+1)
		rows[i][0] = i
	}
	for j := range rows[0] {
		rows[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			rows[i][j] = min(rows[i-1][j]+1, rows[i][j-1]+1, rows[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				rows[i][j] = min(rows[i][j], rows[i-2][j-2]+1)
			}
		}
	}
	return rows[len(a)][len(b)]
}

func (a *App) newWaitCommand() *cobra.Command {
	var terminal, after string
	var untils []string
	var limit time.Duration
	cmd := &cobra.Command{
		Use:   "wait DISCOBOX",
		Short: "Wait for an agent state, a hook, or terminal exit",
		Long: `Wait until something happens in a discobox's terminal, and say what.

UNTIL is one of:
  blocked[:KIND]   the agent is waiting on a person (KIND: permission, question,
                   auth, or needs-input or blocked for a discobox tagged so
                   whose agent ended its turn)
  done             the agent reports a completed result
  error            the agent reports a failure
  idle[=DURATION]  the agent reports idle, or the terminal is quiet for
                   DURATION (default 5s) while the agent's current state
                   is neither working nor blocked
  exit             the terminal's program exited
  HOOK             a hook the discobox's harness publishes, such as Stop or
                   Notification; a word a letter or two from one of the
                   words above is refused as a typo
  hook:NAME        any hook, unchecked: one named like a word above or finished, or one
                   something other than the harness publishes

A discobox tagged needs-input or blocked whose agent ended its turn is
blocked with that tag as its kind. A harness that reports no agent state
can be waited on by a HOOK, idle or exit. An error the agent reports, or its
harness ending with a failure, ends a wait on an agent state. Wait prints
"error" and exits 1 with what the agent said. Repeat --until to wait
for whichever comes first. A terminal whose program has exited ends any wait
with exit. By default only what happens after the last input sent to the
terminal counts, so "send" then "wait" never misses the answer.
Without --for, wait has no time limit; with it, wait exits 124 when DURATION
passes, and --for 0s checks once. It prints what held, or timeout, then the
point a later --after resumes from.

A discobox still starting is waited on until it runs, within --for, and one
whose start fails ends the wait with why. wait never starts a stopped one.
A pool that cannot be reached for a while, as while its VM is restarted, is
waited out within --for; if the restart stops the discobox, wait says so.`,
		Example: `  discobox send mybox 'run the tests again' && discobox send-key mybox Enter
  discobox wait mybox --until done --until idle --until error --until blocked
  discobox wait mybox --until idle=10s --for 5m || echo timed out
  discobox send-key mybox C-c`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeDiscoboxFirst,
		RunE: func(cmd *cobra.Command, args []string) error {
			until, err := parseWaitUntil(untils)
			if err != nil {
				return err
			}
			if limit < 0 {
				return fmt.Errorf("--for is a length of time, such as 5m")
			}
			a, projectID, sandboxID, terminalID, api, err := a.driveTerminal(cmd, args[0], terminal)
			if err != nil {
				return err
			}
			if err := checkHarnessHooks(cmd.Context(), api, projectID, sandboxID, until.bare); err != nil {
				return err
			}
			// A --for given, even 0s, is a limit: 0s makes one call of the
			// route (its shortest, 1s) and then gives up. Only leaving --for
			// out waits without one.
			var deadline time.Time
			if cmd.Flags().Changed("for") {
				deadline = time.Now().Add(limit)
			}
			result, err := a.waitTerminal(cmd.Context(), cmd.ErrOrStderr(), api, apiclientgen.WaitSandboxExecParams{ProjectId: projectID, SandboxId: sandboxID, ExecId: terminalID}, until, after, deadline)
			if err != nil {
				return err
			}
			if a.output == "json" {
				if err := writeTerminalSafeJSON(cmd.OutOrStdout(), result); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintln(cmd.OutOrStdout(), waitAnswer(result)); err != nil {
				return err
			}
			if result.Reason == apiclientgen.SandboxExecWaitResultReasonTimeout {
				return client.ExitError{Code: 124}
			}
			return waitError(result)
		},
	}
	a.terminalFlag(cmd, &terminal)
	cmd.Flags().StringArrayVar(&untils, "until", nil, "wait for `UNTIL` (repeatable)")
	cmd.Flags().DurationVar(&limit, "for", 0, "give up after `DURATION`")
	cmd.Flags().StringVar(&after, "after", "", "count only what happens after resume `POINT`")
	return cmd
}

// checkHarnessHooks refuses a hook named by a bare --until word that the
// box's harness does not publish, by its own name or its canonical one, so
// a typo or a hook the shell harness never sends fails now rather than at
// --for (ADR 26-12-01-879 §3). The list is the box's harness's, whatever the
// terminal: its wiring is box-wide. A harness whose bundle declares no list is
// not checked, and hook:NAME never reaches here.
func checkHarnessHooks(ctx context.Context, api *apiclientgen.Client, projectID, sandboxID string, hooks []string) error {
	if len(hooks) == 0 {
		return nil
	}
	res, err := api.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return err
	}
	sandbox, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return err
	}
	config, ok := sandbox.HarnessConfig.Get()
	if !ok {
		return nil
	}
	declared, ok := config.HookEvents.Get()
	if !ok {
		return nil
	}
	for _, hook := range hooks {
		if slices.ContainsFunc(declared, func(event apimodel.HarnessHookEvent) bool {
			return event.Name == hook || event.CanonicalName.Or("") == hook
		}) {
			continue
		}
		harnessName := cmp.Or(config.Name, config.Slug)
		if len(declared) == 0 {
			return fmt.Errorf("--until %s: this discobox's harness, %s, publishes no hooks; wait on done, error, blocked, idle or exit, or write hook:%s for a hook something else in the discobox publishes",
				terminalSafe(hook), terminalSafe(harnessName), terminalSafe(hook))
		}
		names := make([]string, 0, len(declared))
		for _, event := range declared {
			names = append(names, event.Name)
		}
		return fmt.Errorf("--until %s: this discobox's harness, %s, publishes no hook by that name; it publishes %s. Write hook:%s for a hook something else in the discobox publishes",
			terminalSafe(hook), terminalSafe(harnessName), terminalSafe(strings.Join(names, ", ")), terminalSafe(hook))
	}
	return nil
}

// waitTerminal waits on the terminal until something in until holds or the
// deadline passes, calling the route again as often as its 60s bound needs
// (ADR 0137 §3), each call resuming where the last left off. The first call
// counts from the terminal's last input unless after names a point
// (ADR 26-11-04-204 §4). A zero deadline waits without limit.
func (a *App) waitTerminal(ctx context.Context, stderr io.Writer, api *apiclientgen.Client, params apiclientgen.WaitSandboxExecParams, until waitUntil, after string, deadline time.Time) (*apimodel.SandboxExecWaitResult, error) {
	body := &apimodel.SandboxExecWaitBody{Until: apimodel.SandboxExecWaitUntil{
		HookEvents:    until.hooks,
		ProgramStates: until.program,
	}}
	if until.quiet > 0 {
		body.Until.QuietSeconds = apiclientgen.NewOptInt64(int64(until.quiet / time.Second))
	}
	if until.exit {
		body.Until.Exit = apiclientgen.NewOptBool(true)
	}
	if after != "" {
		body.Until.After = apiclientgen.NewOptString(after)
	} else {
		body.Until.FromLastInput = apiclientgen.NewOptBool(true)
	}
	var notUpSince time.Time
	// outage is the pool not being reached, which a wait rides out
	// (ADR 26-12-02-200 §6): zero while the pool answers, and otherwise the
	// pause before the next call.
	var outage time.Duration
	for {
		timeout := maxTerminalWait
		if !deadline.IsZero() {
			// What is left of --for, rounded up to the route's whole seconds.
			left := (time.Until(deadline) + time.Second - 1).Truncate(time.Second)
			timeout = min(timeout, max(time.Second, left))
		}
		body.TimeoutSeconds = int64(timeout / time.Second)
		result, status, unreached, refused := refusal[apimodel.SandboxExecWaitResult](api.WaitSandboxExec(ctx, body, params))
		if refused != nil {
			if status == 0 {
				return nil, refused
			}
			started, poolDown, err := a.awaitTerminalBox(ctx, stderr, api, params, deadline, refused)
			if err != nil {
				return nil, err
			}
			if started {
				notUpSince = time.Time{} // a new start: its terminal gets its own grace
				continue
			}
			// The discobox reads running and its pool cannot be reached: the
			// pool is being restarted, or a hop on the way to it dropped.
			// The wait is made again until the pool answers, the discobox
			// reads otherwise, or --for runs out. It has no bound of its own:
			// a broken pool host is restarted only after minutes of silence,
			// and a wait without --for waits without limit already. Either
			// the refusal says the pool was not reached, or the discobox's
			// pool reads not ready: then the server refuses with a 409 of its
			// own, whose words depend on which of its checks found it down.
			if unreached || (poolDown && poolDownRefusal(status)) {
				if outage == 0 {
					fmt.Fprintln(stderr, "the discobox's pool could not be reached; waiting")
					outage = poolOutageRetryFirst
				}
				if !deadline.IsZero() {
					left := time.Until(deadline)
					if left <= 0 {
						fmt.Fprintf(stderr, "the pool of discobox %s still could not be reached\n", params.SandboxId)
						return nil, client.ExitError{Code: 124}
					}
					outage = min(outage, left)
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(outage):
				}
				outage = min(outage*2, poolOutageRetryMax)
				continue
			}
			// The discobox runs. Its agent starts the primary terminal once
			// provisioning is ready, which is also when the discobox first
			// reads running, and refuses the terminal (409, "retry") until it
			// is up. That gap is waited out, for terminalStartGrace at most.
			if !primaryTerminalNotUp(status, params) {
				return nil, refused
			}
			if notUpSince.IsZero() {
				notUpSince = time.Now()
			}
			if time.Since(notUpSince) >= terminalStartGrace || (!deadline.IsZero() && !time.Now().Before(deadline)) {
				return nil, refused
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
			continue
		}
		outage = 0
		if result.Reason != apiclientgen.SandboxExecWaitResultReasonTimeout {
			return result, nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return result, nil
		}
		body.Until.After = apiclientgen.NewOptString(result.ResumeAfter)
		body.Until.FromLastInput = apiclientgen.OptBool{}
	}
}

// refusal reads a terminal route's answer, or its refusal with its HTTP
// status, whichever way it was answered: the agent's or server's JSON error,
// or plain text from a hop on the way — the pool's 404 for a box it has not
// made is plain, and the transport hands that back as an error, escaped here
// since anything on the way may have written it. Status 0 is no answer at all,
// the transport's own failure. The boolean reports that the pool was not reached.
func refusal[T any](res any, err error) (*T, int, bool, error) {
	if err != nil {
		var plain *plainStatusError
		if errors.As(err, &plain) {
			return nil, plain.code, poolNotReached(plain.code, true, ""), errors.New(terminalSafe(plain.Error()))
		}
		return nil, 0, false, err
	}
	answer, err := expectResponse[T](res)
	if problem, ok := res.(*apiclientgen.ErrorResponseStatusCode); ok {
		return nil, problem.StatusCode, poolNotReached(problem.StatusCode, false, problem.Response.Error), err
	}
	return answer, 0, false, err
}

// The pause between waits made again while a discobox's pool cannot be
// reached: a second at first, doubling to five (ADR 26-12-02-200 §6).
const (
	poolOutageRetryFirst = time.Second
	poolOutageRetryMax   = 5 * time.Second
)

// poolNotReached reports whether a refused terminal wait is the discobox's
// pool not being reached rather than an answer about the terminal: the
// server's 409 while its pool's agent is not there to ask (which comes while
// the pool still reads ready, its last heartbeat fresh), the server's 502 for
// a pool it cannot reach, or a 502, 503 or 504 from a hop on the way, which
// answers in plain text, as the pool agent still starting does. The status
// alone does not say so: the terminal's agent answers a lasting failure with
// a 502 or 503 of its own, as the API's JSON error, and calling that again
// would never end.
func poolNotReached(status int, plain bool, message string) bool {
	if status == http.StatusConflict {
		return !plain && sandboxcreate.PoolNotReachable(message)
	}
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
	default:
		return false
	}
	return plain || (status == http.StatusBadGateway && strings.HasPrefix(message, poolNotReachedRefusal))
}

// poolDownRefusal reports whether a refusal is one a discobox whose pool reads
// not ready is answered with: the server's 409 for a pool that is not up, or
// the pool not reached on the way.
func poolDownRefusal(status int) bool {
	switch status {
	case http.StatusConflict, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// poolNotReachedRefusal begins the server's answer to a call into a discobox
// whose pool it cannot reach.
const poolNotReachedRefusal = "the discobox's pool could not be reached"

// terminalStartGrace is how long wait keeps calling a primary terminal its
// agent says is not up yet, on a discobox that runs.
const terminalStartGrace = 30 * time.Second

// primaryTerminalNotUp reports whether a refused terminal wait on a running
// discobox may be its primary terminal not started yet: the agent's 409 for
// the primary. A terminal whose program exited in this boot is answered exit,
// not refused; but the agent also answers 409 for a primary lost with an
// earlier boot, which a restarted box revives in place, and for a terminal
// lost for good, and nothing it answers tells those apart. So every such 409
// is called again, for terminalStartGrace at most: a terminal lost for good
// costs that long before its refusal, where taking the not-yet-started one
// for final is the very failure of a wait right after a start.
func primaryTerminalNotUp(status int, params apiclientgen.WaitSandboxExecParams) bool {
	return status == http.StatusConflict && params.ExecId == primaryExecID
}

// awaitTerminalBox answers a terminal wait the pool refused, from the
// discobox's own state. The terminal's wait is an observe, and an observe
// neither starts a discobox nor waits out its start (ADR 26-10-12-711 §1): the
// pool refuses it with "sandbox not found" until the box is made. So a
// discobox still starting, or being repaired, is waited on until it runs,
// within the deadline, and started is true: make the wait again. One that
// fails says why; one in any other state that is not running says that state,
// and is not started, since wait only observes. A running discobox, or one
// that cannot be read, returns neither: the box is not why. poolDown is a
// running discobox whose pool reads not ready, which the server refuses
// calls into until its pool is back (ADR 26-12-02-200 §6).
func (a *App) awaitTerminalBox(ctx context.Context, stderr io.Writer, api *apiclientgen.Client, params apiclientgen.WaitSandboxExecParams, deadline time.Time, refused error) (started, poolDown bool, err error) {
	if ctx.Err() != nil {
		return false, false, refused
	}
	sandbox, state, err := refusedTerminalBox(ctx, api, params.ProjectId, params.SandboxId, refused)
	if err != nil {
		return false, false, err
	}
	switch state {
	case "running", "":
		pool, ok := sandbox.Pool.Get()
		return false, ok && !pool.Ready, nil
	case "starting", "repairing":
	default:
		refusal := fmt.Sprintf("discobox %s is %s; wait does not start it", params.SandboxId, stateWord(state))
		// Why it stopped, when a restart of its pool's host did it
		// (ADR 26-12-02-200 §5).
		if cause := poolRestartCause(*sandbox); cause != "" {
			refusal += " (" + cause + ")"
		}
		return false, false, errors.New(refusal)
	}
	var limit time.Duration
	if !deadline.IsZero() {
		if limit = time.Until(deadline); limit <= 0 {
			return false, false, stillStarting(stderr, sandbox)
		}
	}
	waited, err := a.waitForSandboxCtx(ctx, api, params.ProjectId, params.SandboxId, limit)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return false, false, stillStarting(stderr, cmp.Or(waited, sandbox))
	}
	return err == nil, false, err
}

// refusedTerminalBox reads the discobox behind a refused terminal route, for
// the command to answer the refusal from its state: the box, and its display
// state. One that cannot be read ends with the refusal as it was answered —
// the box is not why — and one that failed ends with why, whichever command
// asked.
func refusedTerminalBox(ctx context.Context, api *apiclientgen.Client, projectID, sandboxID string, refused error) (*apimodel.Sandbox, string, error) {
	res, err := api.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return nil, "", refused
	}
	sandbox, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return nil, "", refused
	}
	state := string(sandbox.Runtime.DisplayState.Or(""))
	if state == "error" {
		return sandbox, state, fmt.Errorf("discobox failed: %s", sandboxFailureReason(sandbox))
	}
	return sandbox, state, nil
}

// captureRefused answers a screen read that was refused, from the discobox's
// own state (refusedTerminalBox). A box still starting, or being repaired, has
// posted no screen yet: capture says it is still starting (or repairing) and
// exits 124, as a wait that ran out does, and does not wait, since it is a
// snapshot. One that failed says why. Any other refusal stands as answered.
func captureRefused(ctx context.Context, stderr io.Writer, api *apiclientgen.Client, projectID, sandboxID string, refused error) error {
	sandbox, state, err := refusedTerminalBox(ctx, api, projectID, sandboxID, refused)
	if err != nil {
		return err
	}
	if state == "starting" || state == "repairing" {
		return stillStarting(stderr, sandbox)
	}
	return refused
}

// stillStarting is the end of a wait whose --for passed before its discobox
// started, or of a capture of one with no screen yet: said on stderr, since
// there is nothing to print, and exit 124 as for any wait that ran out.
func stillStarting(stderr io.Writer, sandbox *apimodel.Sandbox) error {
	fmt.Fprintf(stderr, "discobox %s is still %s\n", sandbox.ID, stateWord(sandbox.Runtime.DisplayState.Or("starting")))
	return client.ExitError{Code: 124}
}

// waitAnswer is the line wait prints: what held, written as --until would
// write it, then the resume point.
func waitAnswer(result *apimodel.SandboxExecWaitResult) string {
	var held string
	switch result.Reason {
	case apiclientgen.SandboxExecWaitResultReasonHook:
		hook, _ := result.Hook.Get()
		// The canonical name where the hook has one (ADR 0146 §6). Both are
		// the box's words.
		held = "hook:" + terminalSafe(hook.CanonicalEvent.Or(hook.Event)) + " " + terminalSafe(hook.ID)
	case apiclientgen.SandboxExecWaitResultReasonProgram:
		status, _ := result.ProgramStatus.Get()
		held = terminalSafe(string(status.State))
		if status.State == apiclientgen.SandboxAgentProgramStatusStateBlocked {
			if kind, ok := status.Kind.Get(); ok {
				held += ":" + terminalSafe(string(kind))
			}
		}
	case apiclientgen.SandboxExecWaitResultReasonQuiet:
		held = "idle"
	default:
		held = string(result.Reason)
	}
	return held + " " + terminalSafe(result.ResumeAfter)
}

// waitError is how a wait that held on the agent's error fails: exit 1, with
// what the agent said, such as how its harness ended (ADR 26-12-01-895 §3).
// Any other wait that held succeeds.
func waitError(result *apimodel.SandboxExecWaitResult) error {
	status, ok := result.ProgramStatus.Get()
	if result.Reason != apiclientgen.SandboxExecWaitResultReasonProgram || !ok || status.State != apiclientgen.SandboxAgentProgramStatusStateError {
		return nil
	}
	if msg := terminalSafe(programstatus.Displayable(status.Msg.Or(""), programstatus.MaxMsg)); msg != "" {
		return fmt.Errorf("the agent reported an error: %s", msg)
	}
	return errors.New("the agent reported an error")
}
