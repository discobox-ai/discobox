package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/client"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
	"github.com/discobox-ai/discobox/pkg/execstream/resume"
	"github.com/discobox-ai/discobox/pkg/wskeepalive"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/sandboxshell"
)

type sandboxExecCreateOptions struct {
	workdir     string
	env         []string
	user        string
	uid         string
	gid         []string
	tty         bool
	interactive bool
	detach      bool
	shell       bool
	// terminal creates a harness terminal rather than a plain exec: a session
	// of the sandbox's own configured harness, which is what the launcher's
	// workspace opens beside the primary. There is no flag for it — which
	// harness a sandbox runs is its own answer, so there is nothing to pass.
	terminal bool
	// metadata labels the exec for whoever lists it later. The sandbox stores
	// it and hands it back unread; it is how the launcher tells a tool session
	// from a shell (ADR 26-08-27-302 on tool sessions). There is no flag for it either:
	// a label nothing agrees on the meaning of is a label nothing can act on.
	metadata map[string]string
}

func (a *App) newSandboxExecCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "exec",
		Aliases: []string{"execs"},
		Short:   "Manage discobox execs",
	}
	cmd.AddCommand(a.newSandboxExecCreateCommand())
	cmd.AddCommand(a.newSandboxExecListCommand())
	cmd.AddCommand(a.newSandboxExecLogsCommand())
	return cmd
}

func (a *App) newSandboxExecCreateCommand() *cobra.Command {
	var opts sandboxExecCreateOptions
	cmd := &cobra.Command{
		Use:               "create [flags] [DISCOBOX] [--] [COMMAND [ARG...]]",
		Short:             "Create a discobox exec",
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, resolvedSandboxID, _, command, err := a.selectDiscoboxCommand(cmd, args)
			if err != nil {
				return err
			}
			if len(command) == 0 && !opts.shell {
				return fmt.Errorf("a command is required, as in %s DISCOBOX COMMAND, unless --shell is set", cmd.CommandPath())
			}
			body, err := createSandboxExecBody(opts, command)
			if err != nil {
				return err
			}
			exec, err := a.createSandboxExec(cmd.Context(), projectID, resolvedSandboxID, body, false)
			if err != nil {
				return err
			}
			if opts.detach || a.output == "json" {
				exec, err = a.startSandboxExec(cmd.Context(), projectID, resolvedSandboxID, exec.ID)
				if err != nil {
					return err
				}
				if err := a.writeSandboxExec(cmd, &exec); err != nil {
					return err
				}
				// A start whose command could not run is no success.
				if exec.Status == apiclientgen.SandboxExecStatusFailed {
					return startFailure(cmd.ErrOrStderr(), resolvedSandboxID, &exec)
				}
				return nil
			}
			if err := a.attachSandboxExec(cmd.Context(), projectID, resolvedSandboxID, exec.ID, opts.interactive, opts.tty, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
				return err
			}
			return a.returnSandboxExecStatus(cmd.Context(), projectID, resolvedSandboxID, exec.ID)
		},
	}
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().StringVar(&opts.workdir, "workdir", "", "Working directory inside the discobox")
	cmd.Flags().StringArrayVarP(&opts.env, "env", "e", nil, "Environment variable as KEY=VALUE or KEY from the local environment; repeat for multiple variables")
	cmd.Flags().StringVar(&opts.user, "user", "", "User name or UID[:GID] to run as inside the discobox")
	cmd.Flags().StringVar(&opts.uid, "uid", "", "User ID to run as inside the discobox")
	cmd.Flags().StringSliceVar(&opts.gid, "gid", nil, "Groups to run as inside the discobox, each a name or a numeric GID. The first is the primary group and the rest are supplementary; omit to inherit the discobox's own groups")
	cmd.Flags().BoolVar(&opts.shell, "shell", false, "Run the discobox user's login shell instead of a command; the discobox resolves which shell that is")
	cmd.Flags().BoolVarP(&opts.tty, "tty", "t", false, "Allocate a PTY")
	cmd.Flags().BoolVarP(&opts.interactive, "interactive", "i", false, "Send stdin to the command, which otherwise gets none; with -t, the local terminal goes raw")
	cmd.Flags().BoolVarP(&opts.detach, "detach", "d", false, "Start the exec and print its record without streaming logs; a command that could not run exits 127 or 126, as a shell's")
	return cmd
}

func (a *App) newSandboxExecListCommand() *cobra.Command {
	var caller string
	cmd := &cobra.Command{
		Use:     "ls [DISCOBOX]",
		Aliases: []string{"list"},
		Short:   "List discobox execs",
		Long: `List a discobox's execs, newest first, each with who created it.

CALLER is a user, another discobox, the server, or the discobox's own agent,
which starts the primary terminal, the services and the monitors. It is
recorded inside the discobox, where anything running in it can rewrite it. An
exec with no recorded caller is "unknown".`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, resolvedSandboxID, _, err := a.selectOptionalSandbox(cmd, args)
			if err != nil {
				return err
			}
			filter, err := callerFlag(cmd, caller)
			if err != nil {
				return err
			}
			listing, err := a.listSandboxExecs(cmd.Context(), projectID, resolvedSandboxID, filter)
			if err != nil {
				return err
			}
			names, err := a.execCallerNames(cmd.Context(), projectID, listing.execs)
			if err != nil {
				return err
			}
			return a.writeSandboxExecs(cmd, listing, names)
		},
	}
	addCallerFlag(cmd, &caller, fmt.Sprintf(callerFlagHelp, "execs created by"))
	a.addQuietFlag(cmd)
	return cmd
}

func (a *App) newSandboxExecLogsCommand() *cobra.Command {
	var includeInput bool
	cmd := &cobra.Command{
		Use:               "logs DISCOBOX EXEC_ID",
		Short:             "Print discobox exec logs",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: a.completeExecs,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, resolvedSandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			execID, err := a.resolveSandboxExecID(cmd.Context(), projectID, resolvedSandboxID, args[1])
			if err != nil {
				return err
			}
			res, err := client.ListSandboxExecLogs(cmd.Context(), apiclientgen.ListSandboxExecLogsParams{
				ProjectId: projectID,
				SandboxId: resolvedSandboxID,
				ExecId:    execID,
			})
			if err != nil {
				return err
			}
			body, err := expectResponse[apimodel.SandboxExecLogsResponse](res)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return writeJSON(cmd.OutOrStdout(), body)
			}
			return writeSandboxExecLogs(cmd.OutOrStdout(), cmd.ErrOrStderr(), body.GetEntries(), includeInput)
		},
	}
	cmd.Flags().BoolVar(&includeInput, "include-input", false, "Include input bytes as well as exec output")
	return cmd
}

func createSandboxExecBody(opts sandboxExecCreateOptions, command []string) (*apimodel.CreateSandboxExecRequest, error) {
	body := &apimodel.CreateSandboxExecRequest{}
	// Which shell to run is the sandbox's answer, not this machine's: the local
	// $SHELL says nothing about the run user inside the sandbox. A caller that
	// opens a shell for a person passes preferredShellEnv, which the sandbox
	// honors only when it has that shell (ADR 0138). Which harness
	// a terminal runs is the sandbox's answer for the same reason, and a
	// request that names neither a command nor a shell nor a harness is a
	// terminal on the one it is configured with.
	switch {
	case opts.terminal:
		if len(command) > 0 {
			return nil, fmt.Errorf("a command cannot be combined with a terminal")
		}
	case opts.shell:
		if len(command) > 0 {
			return nil, fmt.Errorf("a command cannot be combined with --shell")
		}
		body.SetShell(apiclientgen.NewOptBool(true))
	default:
		body.SetCommand(append([]string{}, command...))
	}
	body.SetWorkdir(optString(opts.workdir))
	env, err := keyValueMapFromShell(opts.env)
	if err != nil {
		return nil, err
	}
	if len(env) > 0 {
		body.SetEnv(apiclientgen.NewOptCreateSandboxExecRequestEnv(apiclientgen.CreateSandboxExecRequestEnv(env)))
	}
	user, err := sandboxExecUserFromOptions(opts)
	if err != nil {
		return nil, err
	}
	if user != nil {
		body.SetUser(apiclientgen.NewOptSandboxUser(*user))
	}
	if len(opts.metadata) > 0 {
		body.SetMetadata(apiclientgen.NewOptCreateSandboxExecRequestMetadata(
			apiclientgen.CreateSandboxExecRequestMetadata(opts.metadata)))
	}
	body.SetTty(apiclientgen.NewOptBool(opts.tty))
	if opts.tty {
		if cols, rows, ok := client.NewOSConsole(os.Stdin, os.Stdout).Size(); ok {
			body.SetCols(apiclientgen.NewOptInt(cols))
			body.SetRows(apiclientgen.NewOptInt(rows))
		}
	}
	return body, nil
}

// preferredShellEnv is the env entry that asks the sandbox for the shell this
// machine's user prefers, for an interactive shell a person is about to sit in
// (ADR 0138). A local DISCOBOX_SHELL comes first — the one way to want a
// different shell in a discobox than here — and $SHELL last. Between them, a
// NU_VERSION means this was run from nushell: nu sets that for everything it
// starts but leaves $SHELL naming the login shell it was launched from, so
// $SHELL would answer for a shell the person is not using. The name alone is
// enough; the sandbox looks it up on its PATH.
//
// It is read on every call and stored nowhere: it is the preference of whoever
// is at this keyboard, and the sandbox falls back to its user's login shell when
// it has no such shell. Empty when none is set, as on Windows usually, which
// leaves the choice to the sandbox as before.
func preferredShellEnv() []string {
	shell := strings.TrimSpace(os.Getenv(sandboxshell.PreferredEnv))
	if shell == "" && strings.TrimSpace(os.Getenv("NU_VERSION")) != "" {
		shell = "nu"
	}
	if shell == "" {
		shell = strings.TrimSpace(os.Getenv("SHELL"))
	}
	if shell == "" {
		return nil
	}
	return []string{sandboxshell.PreferredEnv + "=" + shell}
}

func sandboxExecUserFromOptions(opts sandboxExecCreateOptions) (*apimodel.SandboxUser, error) {
	user := &apimodel.SandboxUser{}
	if value := strings.TrimSpace(opts.user); value != "" {
		if err := applySandboxExecUserFlag(user, value); err != nil {
			return nil, err
		}
	}
	uid, err := parseOptionalInt64(opts.uid, "uid")
	if err != nil {
		return nil, err
	}
	if uid != nil {
		user.SetUID(apiclientgen.NewOptInt64(*uid))
	}
	if err := applySandboxExecGroups(user, opts.gid); err != nil {
		return nil, err
	}
	if !user.Name.Set && !user.UID.Set && !user.Gid.Set && !user.GroupName.Set &&
		!user.HomeDirectory.Set && len(user.AdditionalGroups) == 0 {
		return nil, nil
	}
	return user, nil
}

// applySandboxExecGroups splits --gid into the primary group and the
// supplementary ones. Each entry is a group name or a numeric GID; the sandbox
// resolves both the same way, since only it has the group file (ADR 0025 §3).
//
// An empty list means "inherit the sandbox's groups" -- groups are
// all-or-nothing, so naming any replaces them all (ADR 0025 §2).
func applySandboxExecGroups(user *apimodel.SandboxUser, values []string) error {
	groups := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			groups = append(groups, value)
		}
	}
	if len(groups) == 0 {
		return nil
	}
	primary := groups[0]
	if user.Gid.Set {
		return fmt.Errorf("group %q conflicts with the group already given by --user", primary)
	}
	if parsed, ok := parseOptionalUserID(primary); ok {
		user.SetGid(apiclientgen.NewOptInt64(parsed))
	} else {
		user.SetGroupName(apiclientgen.NewOptString(primary))
	}
	if len(groups) > 1 {
		user.SetAdditionalGroups(append([]string(nil), groups[1:]...))
	}
	return nil
}

func applySandboxExecUserFlag(user *apimodel.SandboxUser, value string) error {
	nameOrUID, group, hasGroup := strings.Cut(value, ":")
	nameOrUID = strings.TrimSpace(nameOrUID)
	if nameOrUID == "" {
		return fmt.Errorf("user must include a username or UID")
	}
	if parsed, ok := parseOptionalUserID(nameOrUID); ok {
		user.SetUID(apiclientgen.NewOptInt64(parsed))
	} else {
		user.SetName(apiclientgen.NewOptString(nameOrUID))
	}
	if hasGroup {
		group = strings.TrimSpace(group)
		if group == "" {
			return fmt.Errorf("user group must include a GID")
		}
		parsed, ok := parseOptionalUserID(group)
		if !ok {
			return fmt.Errorf("user group must be a numeric GID")
		}
		user.SetGid(apiclientgen.NewOptInt64(parsed))
	}
	return nil
}

func parseOptionalUserID(value string) (int64, bool) {
	parsed, err := strconv.ParseInt(value, 10, 64)
	return parsed, err == nil
}

func keyValueMapFromShell(values []string) (map[string]string, error) {
	out := make(map[string]string, len(values))
	for _, value := range values {
		key, val, ok := strings.Cut(value, "=")
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("env must be in KEY=VALUE or KEY form")
		}
		if ok {
			out[key] = val
			continue
		}
		if shellValue, exists := os.LookupEnv(key); exists {
			out[key] = shellValue
		}
	}
	return out, nil
}

func parseOptionalInt64(value, name string) (*int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s must be an integer", name)
	}
	return &parsed, nil
}

// primaryExecID is the virtual exec id that resolves, on the sandbox-agent, to
// the sandbox's current primary (default) terminal and relaunches it with the
// harness's relaunch command when it has stopped. It must match
// terminal.PrimaryExecID in the sandbox-agent; the control plane proxies exec
// ids opaquely, so the client just uses this value in place of a real id.
const primaryExecID = "primary"

func (a *App) resolveSandboxExecID(ctx context.Context, projectID, sandboxID, value string) (string, error) {
	id, err := parseIDArg(value, "exec ID")
	if err != nil || !isResolvableShortID(id) {
		return id, err
	}
	// The virtual primary id is resolved by the sandbox-agent, not here: it names
	// whichever exec is the current primary terminal, and attaching it relaunches
	// a stopped one. Matching it against the exec listing would only fail.
	if id == primaryExecID {
		return id, nil
	}
	// A stored listing resolves a short id as well as a live one: an exec's
	// id does not change when its discobox stops.
	listing, err := a.listSandboxExecs(ctx, projectID, sandboxID, "")
	if err != nil {
		return "", err
	}
	ids := make([]string, 0, len(listing.execs))
	for _, exec := range listing.execs {
		ids = append(ids, exec.ID)
	}
	return resolveShortID(id, "exec ID", ids)
}

func (a *App) writeSandboxExec(cmd *cobra.Command, exec *apimodel.SandboxExec) error {
	if exec == nil {
		return nil
	}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), exec)
	}
	// Its creator is whoever ran this command, so its caller's name is not
	// worth a lookup.
	return a.writeSandboxExecs(cmd, sandboxExecListing{execs: []apimodel.SandboxExec{*exec}, observedAt: exec.ObservedAt.Or(time.Time{})}, nil)
}

// execCallerNames looks up the names of who created execs, for a listing a
// person reads: what is piped as JSON or as IDs has no names in it.
func (a *App) execCallerNames(ctx context.Context, projectID string, execs []apimodel.SandboxExec) (*callerNames, error) {
	if a.quiet || a.output == "json" {
		return nil, nil
	}
	client, err := a.apiClient()
	if err != nil {
		return nil, err
	}
	names := newCallerNames(client, projectID)
	names.resolve(ctx, execCallers(execs))
	return names, nil
}

func (a *App) writeSandboxExecs(cmd *cobra.Command, listing sandboxExecListing, names *callerNames) error {
	execs := sortedByRecency(listing.execs, func(exec apimodel.SandboxExec) time.Time { return exec.CreatedAt })
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), execs, func(exec apimodel.SandboxExec) string { return terminalSafe(exec.ID) })
	}
	if a.output == "json" {
		out := storedAnswerJSON("execs", execs, listing.observedAt)
		if listing.callerFilter != "" {
			out["callerFilter"], out["unknownCallers"] = listing.callerFilter, listing.unknownCallers
		}
		return writeTerminalSafeJSON(cmd.OutOrStdout(), out)
	}
	defer noteStoredAnswer(cmd, listing.observedAt)
	defer noteUnknownCallers(cmd, listing)
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tPID\tEXIT\tTTY\tWORKDIR\tCOMMAND\tCALLER\tCREATED")
	for _, exec := range execs {
		pid := ""
		if value, ok := exec.Pid.Get(); ok {
			pid = fmt.Sprint(value)
		}
		exitCode := ""
		if value, ok := exec.ExitCode.Get(); ok {
			exitCode = fmt.Sprint(value)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%s\t%s\t%s\t%s\n",
			terminalSafe(exec.ID),
			terminalSafe(string(exec.Status)),
			pid,
			exitCode,
			exec.Tty,
			truncateTableValue(terminalSafe(exec.Workdir), 36),
			truncateTableValue(terminalSafe(strings.Join(exec.Command, " ")), 48),
			truncateTableValue(names.label(exec.Caller), execCallerWidth),
			formatTime(exec.CreatedAt),
		)
	}
	return tw.Flush()
}

// attachSandboxExec attaches to a plain (non-terminal) exec. A TTY exec
// reconnects on a dropped websocket exactly like a terminal attach does — the
// sandbox-agent's replay repaints the current screen, which is well-defined
// for a PTY. A non-TTY exec has no such buffer to replay (no byte-exact
// resumption of piped stdout), so it stays on the direct, fail-on-disconnect
// transport, and requires the exit frame: a stream that ends without one was
// cut (its pool agent went away, say), and the command may still be running,
// so it is reported as an error, never as the command's success.
func (a *App) attachSandboxExec(ctx context.Context, projectID, sandboxID, execID string, interactive, tty bool, stdin io.Reader, stdout, stderr io.Writer) error {
	conn, err := a.openExecAttachConn(ctx, projectID, sandboxID, execID, tty)
	if err != nil {
		return a.execAttachError(ctx, projectID, sandboxID, execID, err)
	}
	defer conn.Close()

	opts := client.Options{
		Conn:     conn,
		Stdin:    stdin,
		Stdout:   stdout,
		Stderr:   stderr,
		Console:  client.NewOSConsole(stdin, stdout),
		Kind:     "discobox exec",
		Action:   "attach exec",
		RawMode:  interactive && tty,
		Terminal: tty,
		CopyInput: func(ctx context.Context, s *client.Session) error {
			return copySandboxExecInput(ctx, s, interactive)
		},
		InterruptNotice: interruptNotice(stderr, interactive && tty, "the discobox"),
	}
	opts.RequireExit = !tty
	if tty {
		// SignalReady pairs with the replay this dial asked for: the remote must
		// not stream replay history before the output reader is running. OtherErr
		// keeps a transient close in the auxiliary goroutines (resize, signals,
		// input) from ending the session while the resumable Conn is still
		// reconnecting underneath them — only copyOutput's own read failure, via
		// the Done callback, gets to decide the attach is really over.
		opts.SignalReady = true
		opts.OtherErr = func(err error) (bool, error) {
			if client.IsDone(err) {
				return true, nil
			}
			return false, err
		}
	}
	session := client.New(opts)
	if tty {
		if err := session.WriteInitialResize(); err != nil {
			return err
		}
	}
	if _, err := a.startSandboxExec(ctx, projectID, sandboxID, execID); err != nil {
		return err
	}
	if err := session.Run(ctx); err != nil {
		if errors.Is(err, client.ErrInterrupted) {
			return interruptedExit()
		}
		if errors.Is(err, client.ErrNoExit) {
			return a.execStreamCutError(ctx, projectID, sandboxID, execID, err)
		}
		return err
	}
	return nil
}

// execStreamCutError reports a non-TTY exec whose stream ended without its
// exit status. The output printed is incomplete whatever the command did, so
// it is always an error; the exec's record says whether the command is still
// running or ended after the cut, and where the rest of its output is. The
// record and the exec ID are the box's own words, so the line is escaped
// whole, and the logs command is suggested only for an ID a shell reads as
// itself.
func (a *App) execStreamCutError(ctx context.Context, projectID, sandboxID, execID string, cut error) error {
	where := "its output is in its logs"
	if plainExecID(execID) {
		where = fmt.Sprintf("\"discobox admin exec logs %s %s\" prints its output", sandboxID, execID)
	}
	exec, err := a.getSandboxExec(ctx, projectID, sandboxID, execID)
	if err != nil {
		return errors.New(terminalSafe(fmt.Sprintf("%v, and exec %s could not be read: %v; %s", cut, execID, err, where)))
	}
	outcome := sandboxExecOutcome(sandboxID, exec)
	var exit client.ExitError
	if outcome == nil || errors.As(outcome, &exit) {
		outcome = errors.New(sandboxExecEnded(exec) + ", so the output above is incomplete")
	}
	return errors.New(terminalSafe(fmt.Sprintf("%v: %v; %s", cut, outcome, where)))
}

// plainExecID reports whether an exec ID is made only of letters, digits,
// '_' and '-', so a shell reads a command line holding it as written.
func plainExecID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// openExecAttachConn opens the attach connection for a plain exec: the
// reconnecting, replay transport for a TTY, the direct one otherwise.
func (a *App) openExecAttachConn(ctx context.Context, projectID, sandboxID, execID string, tty bool) (execstream.Conn, error) {
	if !tty {
		return a.openSandboxExecAttach(ctx, projectID, sandboxID, execID, false)
	}
	return a.openReconnectingSandboxExecAttach(ctx, projectID, sandboxID, execID, execAttachOptions{replay: true})
}

// attachRejectedError is an attach the sandbox-agent refused with an HTTP
// status. It carries the agent's own explanation, which for a terminal
// condition (an ended session, a missing exec) is more useful than anything the
// client can infer, so it is reported as-is.
type attachRejectedError struct {
	status     int
	statusText string
	message    string
}

func (e attachRejectedError) Error() string {
	if e.message == "" {
		return "attach exec: " + e.statusText
	}
	return "attach exec: " + e.message
}

// explained reports whether the agent gave a definitive reason, so the client
// does not append its own guess at what went wrong.
func (e attachRejectedError) explained() bool {
	return e.message != "" && (e.status == http.StatusConflict || e.status == http.StatusNotFound)
}

// attachErrorMessage unwraps the agent's JSON error envelope, falling back to
// the raw body for a response that is not one.
func attachErrorMessage(body []byte) string {
	var envelope struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && strings.TrimSpace(envelope.Error) != "" {
		return strings.TrimSpace(envelope.Error)
	}
	return strings.TrimSpace(string(body))
}

// execAttachError checks the authoritative exec record after an attach cannot
// be opened. A missing shim socket commonly means the command already exited;
// reporting only the transport error hides the command's actual result.
func (a *App) execAttachError(ctx context.Context, projectID, sandboxID, execID string, attachErr error) error {
	var rejected attachRejectedError
	if errors.As(attachErr, &rejected) && rejected.explained() {
		return attachErr
	}
	exec, err := a.getSandboxExec(ctx, projectID, sandboxID, execID)
	if err != nil {
		return attachErr
	}
	switch exec.Status {
	case apiclientgen.SandboxExecStatusExited, apiclientgen.SandboxExecStatusFailed, apiclientgen.SandboxExecStatusLost:
		return fmt.Errorf("%w; %s", attachErr, terminalSafe(sandboxExecEnded(exec)))
	default:
		return attachErr
	}
}

// sandboxExecEnded describes how a finished exec ended: its status, its exit
// code, and the error it recorded.
func sandboxExecEnded(exec *apimodel.SandboxExec) string {
	detail := fmt.Sprintf("exec %s is %s", exec.ID, exec.Status)
	if code, ok := exec.ExitCode.Get(); ok {
		detail += fmt.Sprintf(" with exit code %d", code)
	}
	if message := strings.TrimSpace(exec.Error.Or("")); message != "" {
		detail += ": " + message
	}
	return detail
}

func (a *App) openSandboxExecAttach(ctx context.Context, projectID, sandboxID, execID string, replay bool) (execstream.Conn, error) {
	baseURL, httpClient, err := a.httpClient()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return nil, fmt.Errorf("attach exec: unsupported websocket base URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/projects/" + url.PathEscape(projectID) + "/sandboxes/" + url.PathEscape(sandboxID) + "/execs/" + url.PathEscape(execID) + "/attach"
	if replay {
		u.RawQuery = "replay=true"
	}
	// The attach asks for the in-band keepalive (keepalive.Subprotocol). An
	// agent that does not agree it gets the websocket keepalive, which
	// answers no ping while an input write is pending: the write holds the
	// websocket's one writer behind a command not reading its stdin, and a
	// pong that cannot take it within five seconds fails the read. On an
	// attach that agreed it, no websocket ping is answered at all.
	watch := wskeepalive.NewWatch()
	var agreed atomic.Bool
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
		HTTPClient:   httpClient,
		Subprotocols: []string{keepalive.Subprotocol},
		OnPingReceived: func(ctx context.Context, payload []byte) bool {
			return !agreed.Load() && watch.AnswerPing(ctx, payload)
		},
	})
	if err != nil {
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			return nil, attachRejectedError{status: resp.StatusCode, statusText: resp.Status, message: attachErrorMessage(body)}
		}
		// A refusal in plain text never reaches the dialer as a response: the
		// transport has already turned it into an error (textPlainErrorTransport),
		// which is what a pool agent's own refusal is. It is the same rejection,
		// and reported as a failed dial it buried the one sentence that mattered
		// under the websocket's account of a handshake and a URL.
		var plain *plainStatusError
		if errors.As(err, &plain) {
			return nil, attachRejectedError{status: plain.code, statusText: plain.status, message: plain.body}
		}
		return nil, fmt.Errorf("attach exec: %w", err)
	}
	if conn.Subprotocol() == keepalive.Subprotocol {
		agreed.Store(true)
		return keepalive.New(ctx, websocket.NetConn(ctx, conn, websocket.MessageBinary), keepalive.Client, keepalive.DefaultTiming), nil
	}
	frames := newWebsocketAttachFrames(ctx, conn, watch)
	go func() {
		if err := watch.Keepalive(ctx, conn, attachPingInterval, attachPingTimeout); err != nil {
			// The server side is gone; close the conn so the attach session's
			// blocked reads and writes unblock instead of hanging forever.
			_ = frames.Close()
		}
	}()
	return frames, nil
}

// execAttachOptions tunes a reconnecting attach.
type execAttachOptions struct {
	// replay repaints the session's current screen on connect.
	replay bool
	// detachAtInputEnd makes the end of stdin a detach. The attach commands
	// ask for the terminal and nothing else, so input ending is the caller
	// letting go (a script's `attach --raw < <(sleep N)`); run is different,
	// since its stdin may already have given it the prompt and what is left
	// to do is watch the harness work on it.
	detachAtInputEnd bool
	// resume is the command that attaches this terminal again, told to a
	// terminal that resumes programs (OSC 7577; see programresume.go), or
	// nil to tell it nothing.
	resume []string
	// event receives transport lifecycle changes.
	event func(resume.Event)
	// timing receives transport heartbeat and positioned-action RTT samples from
	// the shared resumable stream.
	timing resume.TimingOptions
}

func (a *App) openReconnectingSandboxExecAttach(
	ctx context.Context,
	projectID, sandboxID, execID string,
	opts execAttachOptions,
) (*resume.Conn, error) {
	dial := func(ctx context.Context) (execstream.Conn, error) {
		conn, err := a.openSandboxExecAttach(ctx, projectID, sandboxID, execID, opts.replay)
		if err != nil {
			return nil, err
		}
		return conn, nil
	}
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	done := func(ctx context.Context) (bool, error) {
		return a.sandboxExecAttachDone(ctx, projectID, sandboxID, execID)
	}
	return resume.New(ctx, conn, resume.Options{
		Dial:   dial,
		Done:   done,
		Event:  opts.event,
		Timing: opts.timing,
	})
}

// sandboxExecAttachDone decides whether a broken attach should reconnect or end.
// The question it answers is whether the command itself finished or the runtime
// disappeared underneath it: a recorded exit is the command's own result and
// ends the session, while a lost unit is an ungraceful disappearance that the
// attach can recover from.
func (a *App) sandboxExecAttachDone(ctx context.Context, projectID, sandboxID, execID string) (bool, error) {
	exec, err := a.getSandboxExec(ctx, projectID, sandboxID, execID)
	if err != nil {
		// The exec read failed. A stopped or stopping sandbox took the terminal with
		// it, so end the attach instead of reconnecting forever; we never start the
		// sandbox back up here (a future `discobox attach` will own autostart). Any
		// other failure does not prove the terminal ended — a transient control-plane
		// blip — so keep retrying the websocket.
		if done, stopErr := a.sandboxStoppedAttachDone(ctx, projectID, sandboxID); done {
			return true, stopErr
		}
		return false, err
	}
	if _, stored := exec.ObservedAt.Get(); stored {
		// The discobox is not running, and its server, an older one, answers
		// with the record it last posted: it says what the exec was, not what it is, and may well say running.
		// A stopped discobox took the terminal with it, as above. One that is
		// on its way up has not answered yet, so ask again.
		if done, stopErr := a.sandboxStoppedAttachDone(ctx, projectID, sandboxID); done {
			return true, stopErr
		}
		return false, nil
	}
	switch exec.Status {
	case apiclientgen.SandboxExecStatusExited:
		if code, ok := exec.ExitCode.Get(); ok && code != 0 {
			return true, client.ExitError{Code: int(code)}
		}
		return true, nil
	case apiclientgen.SandboxExecStatusLost:
		// The unit vanished without the shim recording an exit — a killed or
		// restarted container, not a command that ended. Reconnecting relaunches it,
		// but only through the virtual primary id: a concrete exec id names one
		// session, and nothing will ever revive it.
		if execID == primaryExecID {
			return false, nil
		}
		return true, execAttachStatusError(exec)
	case apiclientgen.SandboxExecStatusFailed:
		// The launch itself failed, so retrying would fail identically.
		return true, execAttachStatusError(exec)
	default:
		return false, nil
	}
}

// sandboxStoppedAttachDone reports whether the sandbox itself has stopped (or is
// stopping or failed), which ends an attach: the terminal cannot outlive its
// sandbox, and reconnecting would loop against a runtime that is gone. A read
// that cannot establish this returns not-done, leaving the failure retriable,
// and so does a sandbox being repaired.
func (a *App) sandboxStoppedAttachDone(ctx context.Context, projectID, sandboxID string) (bool, error) {
	sandbox, ok := a.sandboxSnapshot(ctx, projectID, sandboxID)
	if !ok {
		return false, nil
	}
	// A repair in flight reads failed, with its container down or gone, until
	// it lands (ADR 26-10-12-711 §8). That is a rebuild to reconnect across,
	// not a runtime that is gone for good.
	if sandboxcreate.Repairing(sandbox) {
		return false, nil
	}
	switch sandbox.Runtime.RuntimeState.Or("") {
	case sandboxRuntimeStateStopped, sandboxRuntimeStateStopping, sandboxRuntimeStateSuspended:
		return true, fmt.Errorf("discobox %s is %s; detaching terminal", sandboxID, stateWord(sandbox.Runtime.RuntimeState.Or("")))
	}
	if sandbox.Runtime.State == sandboxStateFailed {
		return true, fmt.Errorf("discobox failed: %s", sandboxFailureReason(sandbox))
	}
	return false, nil
}

// sandboxSnapshot fetches the sandbox once, returning ok=false when its state
// cannot be read. Callers that only act on a definitive state treat an
// unreadable sandbox as "unknown" rather than any particular phase.
func (a *App) sandboxSnapshot(ctx context.Context, projectID, sandboxID string) (*apimodel.Sandbox, bool) {
	client, err := a.apiClient()
	if err != nil {
		return nil, false
	}
	res, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return nil, false
	}
	sandbox, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return nil, false
	}
	return sandbox, true
}

func execAttachStatusError(exec *apimodel.SandboxExec) error {
	if message := strings.TrimSpace(exec.Error.Or("")); message != "" {
		return errors.New(message)
	}
	return fmt.Errorf("terminal is %s", exec.Status)
}

const (
	// The container being down is a runtime fact and a sandbox that could not
	// be built is an existence one, so the two live on different fields
	// (ADR 0034).
	sandboxRuntimeStateStopped  = "stopped"
	sandboxRuntimeStateStopping = "stopping"
	// A suspended discobox is detached from as a stopped one is: a reconnect
	// would thaw what was just frozen (ADR 26-10-16-420 §5).
	sandboxRuntimeStateSuspended = "suspended"
	sandboxStateFailed           = "failed"
)

// attachPingInterval paces websocket keepalive pings on an exec attach whose
// agent did not agree the in-band keepalive. The pings keep an idle attach
// alive across NATs and proxies and detect a dead server, which an idle attach
// stream never would.
const attachPingInterval = 30 * time.Second

// attachPingTimeout bounds how long a ping waits for the server's pong before
// the connection is considered dead.
const attachPingTimeout = 10 * time.Second

type sandboxExecRecordResponse struct {
	Exec sandboxExecRecord `json:"exec"`
}

type sandboxExecRecordsResponse struct {
	Execs []sandboxExecRecord `json:"execs"`
	// ObservedAt is set by an older server that answered for a discobox that
	// was not running with what it last posted.
	ObservedAt *time.Time `json:"observedAt"`
	// CallerFilter is the caller filter the answer was narrowed by, and
	// UnknownCallers how many execs have no recorded caller.
	CallerFilter   string `json:"callerFilter"`
	UnknownCallers int    `json:"unknownCallers"`
}

type sandboxExecRecord struct {
	ID               string                         `json:"id"`
	Status           apiclientgen.SandboxExecStatus `json:"status"`
	Command          []string                       `json:"command"`
	Workdir          string                         `json:"workdir"`
	Env              map[string]string              `json:"env"`
	User             *sandboxExecUser               `json:"user"`
	Tty              bool                           `json:"tty"`
	Unit             *string                        `json:"unit"`
	Pid              *int64                         `json:"pid"`
	ExitCode         *int64                         `json:"exitCode"`
	Error            *string                        `json:"error"`
	CreatedAt        time.Time                      `json:"createdAt"`
	StartedAt        *time.Time                     `json:"startedAt"`
	ExitedAt         *time.Time                     `json:"exitedAt"`
	Metadata         map[string]string              `json:"metadata"`
	CurrentHarnessID *string                        `json:"currentHarnessId"`
	HarnessID        *string                        `json:"harnessId"`
	Primary          *bool                          `json:"primary"`
	Caller           *execcaller.Caller             `json:"caller"`
	// ObservedAt is set by an older server on a record read while the
	// discobox was not running: it is when the discobox last posted it.
	ObservedAt *time.Time `json:"observedAt"`
}

type sandboxExecUser struct {
	Name          *string `json:"name"`
	UID           *int64  `json:"uid"`
	Gid           *int64  `json:"gid"`
	HomeDirectory *string `json:"homeDirectory"`
}

// sandboxCommandOutput runs command inside the sandbox and returns everything
// it wrote once it exits, rather than streaming it.
//
// This is for the callers that have to read the output before they can act on
// it, such as looking up a branch or commit, where
// an attach would hand them bytes they can only buffer themselves. An exit code
// of -1 means the exec ended without recording one.
//
// The exec is deleted once its output is read, or once the run fails: a
// sandbox keeps an exec it has run, record and log, for 14 days unless it is
// deleted, and these are the CLI's own short asks — nobody lists or attaches
// to them — so one left behind per call is one more in every listing until
// then (ADR 26-11-10-203 §6).
func (a *App) sandboxCommandOutput(ctx context.Context, projectID, sandboxID, workdir string, command []string) (stdout, stderr string, exitCode int, err error) {
	body := &apimodel.CreateSandboxExecRequest{}
	body.SetCommand(append([]string{}, command...))
	body.SetWorkdir(optString(workdir))
	exec, err := a.createSandboxExec(ctx, projectID, sandboxID, body, false)
	if err != nil {
		return "", "", -1, err
	}
	defer func() {
		// On a context of its own: ctx may be what ended the run.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = a.deleteSandboxExec(cleanup, projectID, sandboxID, exec.ID)
	}()
	if _, err := a.startSandboxExec(ctx, projectID, sandboxID, exec.ID); err != nil {
		return "", "", -1, err
	}
	final, err := a.waitSandboxExecExit(ctx, projectID, sandboxID, exec.ID)
	if err != nil {
		return "", "", -1, err
	}
	stdout, stderr, err = a.sandboxExecOutput(ctx, projectID, sandboxID, exec.ID)
	if err != nil {
		return "", "", -1, err
	}
	exitCode = -1
	if code, ok := final.ExitCode.Get(); ok {
		exitCode = int(code)
	}
	return stdout, stderr, exitCode, nil
}

// waitSandboxExecExitPollInterval paces polling an exec's status. The commands
// that are captured rather than attached are short ones, so a short interval
// keeps their callers responsive without hammering the API.
const waitSandboxExecExitPollInterval = 150 * time.Millisecond

func (a *App) waitSandboxExecExit(ctx context.Context, projectID, sandboxID, execID string) (apimodel.SandboxExec, error) {
	for {
		exec, err := a.getSandboxExec(ctx, projectID, sandboxID, execID)
		if notRunning(err) {
			return apimodel.SandboxExec{}, fmt.Errorf("discobox %s stopped before exec %s finished", sandboxID, execID)
		}
		if err != nil {
			return apimodel.SandboxExec{}, err
		}
		switch exec.Status {
		case apiclientgen.SandboxExecStatusExited, apiclientgen.SandboxExecStatusFailed, apiclientgen.SandboxExecStatusLost:
			return *exec, nil
		}
		if observedAt, stored := exec.ObservedAt.Get(); stored {
			// The discobox stopped under the exec, and its server, an older
			// one, answers with the record it last posted. That will say this
			// forever: polling it would never end.
			return apimodel.SandboxExec{}, fmt.Errorf("discobox %s stopped before exec %s finished: it was last seen %s, %s", sandboxID, exec.ID, exec.Status, formatAge(observedAt))
		}
		select {
		case <-ctx.Done():
			return apimodel.SandboxExec{}, ctx.Err()
		case <-time.After(waitSandboxExecExitPollInterval):
		}
	}
}

// sandboxExecOutput replays an exited exec's recorded output, keeping the two
// streams apart: a caller that parses stdout must not have git's progress and
// warnings mixed into it.
func (a *App) sandboxExecOutput(ctx context.Context, projectID, sandboxID, execID string) (stdout, stderr string, err error) {
	client, err := a.apiClient()
	if err != nil {
		return "", "", err
	}
	res, err := client.ListSandboxExecLogs(ctx, apiclientgen.ListSandboxExecLogsParams{ProjectId: projectID, SandboxId: sandboxID, ExecId: execID})
	if err != nil {
		return "", "", err
	}
	body, err := expectResponse[apimodel.SandboxExecLogsResponse](res)
	if err != nil {
		return "", "", err
	}
	var out, errOut strings.Builder
	for _, entry := range body.GetEntries() {
		switch entry.Stream {
		case apiclientgen.SandboxExecLogEntryStreamStderr:
			errOut.Write(entry.Data)
		case apiclientgen.SandboxExecLogEntryStreamInput:
		default:
			out.Write(entry.Data)
		}
	}
	return out.String(), errOut.String(), nil
}

func (a *App) createSandboxExec(ctx context.Context, projectID, sandboxID string, body *apimodel.CreateSandboxExecRequest, wait bool) (apimodel.SandboxExec, error) {
	var response sandboxExecRecordResponse
	suffix := ""
	if wait {
		suffix = "?wait=ready"
	}
	if err := a.execJSON(ctx, http.MethodPost, projectID, sandboxID, suffix, body, &response); err != nil {
		return apimodel.SandboxExec{}, err
	}
	return response.Exec.model(), nil
}

func (a *App) getSandboxExec(ctx context.Context, projectID, sandboxID, execID string) (*apimodel.SandboxExec, error) {
	var response sandboxExecRecord
	if err := a.execJSON(ctx, http.MethodGet, projectID, sandboxID, "/"+url.PathEscape(execID), nil, &response); err != nil {
		return nil, err
	}
	exec := response.model()
	return &exec, nil
}

// deleteSandboxExec ends one exec session, killing what is running in it.
func (a *App) deleteSandboxExec(ctx context.Context, projectID, sandboxID, execID string) error {
	return a.execJSON(ctx, http.MethodDelete, projectID, sandboxID, "/"+url.PathEscape(execID), nil, nil)
}

// sandboxExecListing is a discobox's execs and what the answer said of itself.
type sandboxExecListing struct {
	execs []apimodel.SandboxExec
	// observedAt is zero for a live answer (listSandboxExecs).
	observedAt time.Time
	// callerFilter is the filter the listing was narrowed by, empty for none,
	// and unknownCallers how many of the discobox's execs have no recorded
	// caller, which only execcaller.Unknown shows.
	callerFilter   string
	unknownCallers int
}

// execCallerWidth is as much of a caller as a table shows, so a long one does
// not push every row past the terminal's edge. It holds a discobox's ID and a
// short name; -o json has a caller in full.
const execCallerWidth = 48

// noteUnknownCallers says how many execs a listing narrowed to a caller could
// not judge.
func noteUnknownCallers(cmd *cobra.Command, listing sandboxExecListing) {
	if listing.callerFilter == "" || listing.callerFilter == execcaller.Unknown || listing.unknownCallers == 0 {
		return
	}
	noun, verb := "execs", "have"
	if listing.unknownCallers == 1 {
		noun, verb = "exec", "has"
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "%d %s %s no recorded caller; --caller unknown lists them.\n", listing.unknownCallers, noun, verb)
}

// listSandboxExecs lists a discobox's execs, those caller created when it is
// not empty: a filter as execcaller.Caller.Matches reads it. A discobox that is
// not running is not started to answer: the server refuses (notRunning).
//
// A server of an earlier release answered with what the discobox last posted,
// and observedAt is then when it posted it. It is zero for a live answer. A
// caller that acts on a record, by attaching to it or waiting on it, has to
// look: a stored record can say running for a discobox that is down.
func (a *App) listSandboxExecs(ctx context.Context, projectID, sandboxID, caller string) (sandboxExecListing, error) {
	suffix := ""
	if caller != "" {
		suffix = "?" + url.Values{"caller": {caller}}.Encode()
	}
	var response sandboxExecRecordsResponse
	if err := a.execJSON(ctx, http.MethodGet, projectID, sandboxID, suffix, nil, &response); err != nil {
		return sandboxExecListing{}, err
	}
	if err := checkCallerFilter(caller, response.CallerFilter); err != nil {
		return sandboxExecListing{}, err
	}
	listing := sandboxExecListing{
		execs:          make([]apimodel.SandboxExec, 0, len(response.Execs)),
		callerFilter:   response.CallerFilter,
		unknownCallers: response.UnknownCallers,
	}
	for _, exec := range response.Execs {
		listing.execs = append(listing.execs, exec.model())
	}
	if response.ObservedAt != nil {
		listing.observedAt = *response.ObservedAt
	}
	return listing, nil
}

// notRunning reports whether a read was refused because its discobox is not
// running.
func notRunning(err error) bool {
	var refused *sandboxcreate.RequestError
	return errors.As(err, &refused) && sandboxcreate.NotRunning(refused.Status, refused.Message)
}

// storedAnswerNote is what a listing says under itself when the discobox was
// not running and the server, one of an earlier release, answered with what it
// last posted.
func storedAnswerNote(observedAt time.Time) string {
	return fmt.Sprintf("The discobox is not running: this is what it last reported, %s.", formatAge(observedAt))
}

// noteStoredAnswer tells a person reading a listing that it is not live. It
// goes to stderr, so what is piped on is still only the listing.
func noteStoredAnswer(cmd *cobra.Command, observedAt time.Time) {
	if !observedAt.IsZero() {
		fmt.Fprintln(cmd.ErrOrStderr(), storedAnswerNote(observedAt))
	}
}

// storedAnswerJSON is a listing's JSON document: the list under its own name,
// and observedAt beside it when the answer was not live.
func storedAnswerJSON(name string, list any, observedAt time.Time) map[string]any {
	out := map[string]any{name: list}
	if !observedAt.IsZero() {
		out["observedAt"] = observedAt
	}
	return out
}

func (a *App) startSandboxExec(ctx context.Context, projectID, sandboxID, execID string) (apimodel.SandboxExec, error) {
	var response sandboxExecRecord
	if err := a.execJSON(ctx, http.MethodPost, projectID, sandboxID, "/"+url.PathEscape(execID)+"/start", nil, &response); err != nil {
		// A started exec (notably a harness terminal) may return an empty or
		// truncated body; fall back to fetching its current state.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			exec, getErr := a.getSandboxExec(ctx, projectID, sandboxID, execID)
			if getErr != nil {
				return apimodel.SandboxExec{}, err
			}
			return *exec, nil
		}
		return apimodel.SandboxExec{}, err
	}
	return response.model(), nil
}

func (a *App) execJSON(ctx context.Context, method, projectID, sandboxID, suffix string, in, out any) error {
	baseURL, httpClient, err := a.httpClient()
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return err
	}
	pathSuffix, rawQuery, _ := strings.Cut(suffix, "?")
	u.Path = strings.TrimRight(u.Path, "/") + "/api/projects/" + url.PathEscape(projectID) + "/sandboxes/" + url.PathEscape(sandboxID) + "/execs" + pathSuffix
	if rawQuery != "" {
		u.RawQuery = rawQuery
	}

	var body io.Reader
	if in != nil {
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(in); err != nil {
			return err
		}
		body = &buf
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		message := strings.TrimSpace(string(data))
		var refusal struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &refusal) == nil && refusal.Error != "" {
			message = refusal.Error
		}
		return &sandboxcreate.RequestError{Status: resp.StatusCode, Message: message}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (r sandboxExecRecord) model() apimodel.SandboxExec {
	exec := apimodel.SandboxExec{
		ID:        r.ID,
		Status:    r.Status,
		Command:   append([]string{}, r.Command...),
		Workdir:   r.Workdir,
		Tty:       r.Tty,
		CreatedAt: r.CreatedAt,
	}
	if r.Env != nil {
		exec.SetEnv(apiclientgen.NewOptSandboxExecEnv(apiclientgen.SandboxExecEnv(r.Env)))
	}
	if r.User != nil {
		exec.SetUser(apiclientgen.NewOptSandboxUser(r.User.model()))
	}
	if r.Unit != nil {
		exec.SetUnit(apiclientgen.NewOptString(*r.Unit))
	}
	if r.Pid != nil {
		exec.SetPid(apiclientgen.NewOptInt64(*r.Pid))
	}
	if r.ExitCode != nil {
		exec.SetExitCode(apiclientgen.NewOptInt64(*r.ExitCode))
	}
	if r.Error != nil {
		exec.SetError(apiclientgen.NewOptString(*r.Error))
	}
	if r.StartedAt != nil {
		exec.SetStartedAt(apiclientgen.NewOptDateTime(*r.StartedAt))
	}
	if r.ExitedAt != nil {
		exec.SetExitedAt(apiclientgen.NewOptDateTime(*r.ExitedAt))
	}
	if r.Metadata != nil {
		exec.SetMetadata(apiclientgen.NewOptSandboxExecMetadata(apiclientgen.SandboxExecMetadata(r.Metadata)))
	}
	if r.CurrentHarnessID != nil {
		exec.SetCurrentHarnessId(apiclientgen.NewOptString(*r.CurrentHarnessID))
	}
	if r.HarnessID != nil {
		exec.SetHarnessId(apiclientgen.NewOptString(*r.HarnessID))
	}
	if r.Primary != nil {
		exec.SetPrimary(apiclientgen.NewOptBool(*r.Primary))
	}
	if r.Caller != nil {
		exec.SetCaller(apiclientgen.NewOptSandboxExecCaller(apimodel.SandboxExecCaller{
			Kind:       r.Caller.Kind,
			ID:         optString(r.Caller.ID),
			User:       optString(r.Caller.User),
			Credential: optString(r.Caller.Credential),
			Reason:     optString(r.Caller.Reason),
		}))
	}
	if r.ObservedAt != nil {
		exec.SetObservedAt(apiclientgen.NewOptDateTime(*r.ObservedAt))
	}
	return exec
}

func (u sandboxExecUser) model() apimodel.SandboxUser {
	out := apimodel.SandboxUser{}
	if u.Name != nil {
		out.SetName(apiclientgen.NewOptString(*u.Name))
	}
	if u.UID != nil {
		out.SetUID(apiclientgen.NewOptInt64(*u.UID))
	}
	if u.Gid != nil {
		out.SetGid(apiclientgen.NewOptInt64(*u.Gid))
	}
	if u.HomeDirectory != nil {
		out.SetHomeDirectory(apiclientgen.NewOptString(*u.HomeDirectory))
	}
	return out
}

func copySandboxExecInput(ctx context.Context, s *client.Session, interactive bool) error {
	if !interactive {
		return s.CloseInput()
	}
	buf := make([]byte, 32*1024)
	stdin := s.Stdin()
	for {
		n, err := stdin.Read(buf)
		if n > 0 {
			if writeErr := s.WriteFrame(frame.Input, buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			return s.CloseInput()
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		default:
		}
	}
}

func (a *App) returnSandboxExecStatus(ctx context.Context, projectID, sandboxID, execID string) error {
	exec, err := a.getSandboxExec(ctx, projectID, sandboxID, execID)
	if notRunning(err) {
		// How the command ended is not known, and saying nothing would report
		// it as a success.
		return fmt.Errorf("discobox %s stopped before exec %s reported a result", sandboxID, execID)
	}
	if err != nil {
		return err
	}
	return sandboxExecOutcome(sandboxID, exec)
}

// sandboxExecOutcome is what an exec's record says of how its command ended:
// nil for exit 0, an ExitError for another code, and an error for anything
// else, a command not yet finished included — a caller that got here without
// the exit has not seen the command end, and reporting nothing would report
// it as a success.
func sandboxExecOutcome(sandboxID string, exec *apimodel.SandboxExec) error {
	if code, ok := exec.ExitCode.Get(); ok && code != 0 {
		return client.ExitError{Code: int(code)}
	}
	var outcome string
	switch observedAt, stored := exec.ObservedAt.Get(); {
	case stored && !exec.ExitCode.Set &&
		exec.Status != apiclientgen.SandboxExecStatusFailed && exec.Status != apiclientgen.SandboxExecStatusLost:
		// The discobox is down, and the record it last posted has no result
		// in it: how the command ended is not known, and saying nothing
		// would report it as a success.
		outcome = fmt.Sprintf("discobox %s stopped before exec %s reported a result: it was last seen %s, %s", sandboxID, exec.ID, exec.Status, formatAge(observedAt))
	case exec.Status == apiclientgen.SandboxExecStatusExited:
		return nil
	case exec.Status == apiclientgen.SandboxExecStatusFailed:
		outcome = fmt.Sprintf("exec %s failed: %s", exec.ID, exec.Error.Or(""))
	case exec.Status == apiclientgen.SandboxExecStatusLost:
		outcome = fmt.Sprintf("exec %s lost: %s", exec.ID, exec.Error.Or(""))
	default:
		outcome = fmt.Sprintf("exec %s has not finished: it is %s", exec.ID, exec.Status)
	}
	// The record is the box's own words (cli/REVIEW.md).
	return errors.New(terminalSafe(outcome))
}

// startFailure is the outcome of starting an exec whose command could not be
// run (status failed): the reason on stderr and the exit the start gave it,
// 127 for a command the box does not have and 126 for one it cannot execute,
// as a shell's. A failure with no such exit is sandboxExecOutcome's. The
// reason is the box's own words, so it is escaped (cli/REVIEW.md).
func startFailure(stderr io.Writer, sandboxID string, exec *apimodel.SandboxExec) error {
	code, coded := exec.ExitCode.Get()
	if !coded || code == 0 {
		return sandboxExecOutcome(sandboxID, exec)
	}
	if reason := exec.Error.Or(""); reason != "" {
		fmt.Fprintln(stderr, terminalSafe(reason))
	}
	return client.ExitError{Code: int(code)}
}

func writeSandboxExecLogs(stdout, stderr io.Writer, entries []apimodel.SandboxExecLogEntry, includeInput bool) error {
	for _, entry := range entries {
		switch entry.Stream {
		case apiclientgen.SandboxExecLogEntryStreamInput:
			if !includeInput {
				continue
			}
			if _, err := stdout.Write(entry.Data); err != nil {
				return err
			}
		case apiclientgen.SandboxExecLogEntryStreamStderr:
			if _, err := stderr.Write(entry.Data); err != nil {
				return err
			}
		default:
			if _, err := stdout.Write(entry.Data); err != nil {
				return err
			}
		}
	}
	return nil
}

// directAttachFrames is an execstream.Conn over a single websocket, for attaches
// that do not reconnect.
type directAttachFrames struct {
	conn io.ReadWriteCloser
	mu   sync.Mutex
}

func (c *directAttachFrames) ReadFrame() (frame.Frame, error) { return frame.Read(c.conn) }

func (c *directAttachFrames) WriteFrame(typ byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return frame.Write(c.conn, typ, payload)
}

func (c *directAttachFrames) Close() error { return c.conn.Close() }

// websocketAttachFrames adds the websocket's native control ping/pong to the
// framed stream, marking its reads and input writes on the keepalive's watch
// (see pkg/wskeepalive). The resumable library consumes Probe for timing
// events without putting diagnostic bytes into the terminal protocol.
type websocketAttachFrames struct {
	*directAttachFrames
	socket *websocket.Conn
	watch  *wskeepalive.Watch
}

// newWebsocketAttachFrames frames socket, whose dial was given
// watch.AnswerPing as its OnPingReceived.
func newWebsocketAttachFrames(ctx context.Context, socket *websocket.Conn, watch *wskeepalive.Watch) *websocketAttachFrames {
	return &websocketAttachFrames{
		directAttachFrames: &directAttachFrames{conn: websocket.NetConn(ctx, socket, websocket.MessageBinary)},
		socket:             socket,
		watch:              watch,
	}
}

func (c *websocketAttachFrames) ReadFrame() (frame.Frame, error) {
	c.watch.ReadStarted()
	defer c.watch.ReadEnded()
	return c.directAttachFrames.ReadFrame()
}

func (c *websocketAttachFrames) WriteFrame(typ byte, payload []byte) error {
	c.watch.WriteStarted()
	defer c.watch.WriteEnded()
	return c.directAttachFrames.WriteFrame(typ, payload)
}

// Probe sends no ping while an input write is pending: the write holds the
// websocket's one writer behind a command not reading its stdin, so the ping
// could only fail, and one that took the writer and stalled past its context
// would close the connection.
func (c *websocketAttachFrames) Probe(ctx context.Context) error {
	if c.watch.Writing() {
		return execstream.ErrProbeSkipped
	}
	return c.socket.Ping(ctx)
}
