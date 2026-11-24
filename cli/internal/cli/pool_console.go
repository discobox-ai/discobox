package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/pkg/execstream/client"
)

// newPoolConsoleCommand implements `discobox admin pool console`: a root shell on
// the machine hosting a pool's runtime, for debugging the backend itself.
//
// The console is not a sandbox and not the pool agent. It is a privileged
// container in the pool host's own namespaces, opened straight against that
// host's Docker daemon, so it answers even when the pool agent never came up.
func (a *App) newPoolConsoleCommand() *cobra.Command {
	var forceTTY bool
	command := &cobra.Command{
		Use:   "console [POOL] [--] [CMD...]",
		Short: "Open an admin console on a pool's host",
		Long: `Open an administrative console on the machine hosting a pool's runtime.

The console is a privileged container in the pool host's PID, IPC, network,
UTS, and cgroup namespaces, running as root with the host filesystem at /host
and the host's Docker socket in place. It runs the pool image, so docker, git,
and curl are already there.

It is meant for debugging a backend — a WSL or macOS VM that will not boot
Docker, an agent that never registers — and reaches the host through the
provider driver rather than through the pool agent, so it still answers when
the agent does not.

A vm pool has no such container: on a remote driver the console is a login shell
in the pool's machine, and on a local one there is none to open, because the
pool agent runs on this machine itself — read its log with "discobox admin pool
logs" instead.

One console container is kept per pool host and reattached, so a capture or a
trace started in it survives a detach. In a terminal that resumes programs (OSC
7577), the shell's console tells it the command that reattaches it, so
restarting that terminal brings the console back; detaching, or the shell
exiting, takes it back. A one-off command tells it nothing, since running it
again would be another run. The shell exits when you type exit, and the next
console starts a fresh one.

The command follows POOL; an optional -- separates them explicitly.
Use a leading -- to omit POOL and use the default pool.
CLI flags go before POOL; everything after it is passed to the command.
Stdin is attached, stdout and stderr stay separate without a TTY, and the
command's exit status is returned.
A TTY is allocated when stdin is a terminal, or with -t; TTY output is merged.
One-off commands have the same host access and do not change the persistent shell.

Without POOL the project's default pool is used.`,
		Example: `  discobox admin pool console
  discobox admin pool console pool_01hq
  discobox admin pool console -- docker ps -a
  discobox admin pool console pool_01hq docker ps -a`,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: a.completePools,
		RunE: func(cmd *cobra.Command, args []string) error {
			line, err := splitTargetCommand(cmd, args)
			if err != nil {
				return err
			}
			projectID, err := a.projectIDValue()
			if err != nil {
				return err
			}
			apiClient, err := a.apiClient()
			if err != nil {
				return err
			}
			var poolID string
			if line.targeted {
				poolID, err = a.resolvePoolID(cmd.Context(), apiClient, projectID, line.target)
			} else {
				poolID, err = a.defaultPoolID(cmd.Context(), apiClient, projectID)
				if err == nil && strings.TrimSpace(poolID) == "" {
					err = errors.New("no default pool for this project; pass a pool ID")
				}
			}
			if err != nil {
				return err
			}
			if len(line.command) > 0 {
				tty := forceTTY || isTerminalStream(cmd.InOrStdin())
				return a.attachPoolExec(cmd.Context(), poolConsoleRoute(projectID, poolID), line.command, tty, nil, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Opening an admin console on pool %s's host (%s to detach)\n", poolID, a.detachHint())
			fmt.Fprintln(cmd.ErrOrStderr(), "If the screen stays blank, press Enter to redraw the prompt.")
			// The shell is kept and reattached, so it can be resumed; a
			// one-off command cannot, since running it again is another run.
			resume := a.resumeArgv(cmd, projectID, append(commandWords(cmd), poolID)...)
			err = a.attachPoolExec(cmd.Context(), poolConsoleRoute(projectID, poolID), nil, true, resume, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
			if errors.Is(err, errTerminalDetached) || errors.Is(err, client.ErrHungUp) {
				return nil
			}
			return err
		},
	}
	command.Flags().SetInterspersed(false)
	command.Flags().BoolVarP(&forceTTY, "tty", "t", false, "Allocate a TTY for a one-off command")
	return command
}

// poolExecRoute is a pool route that runs a command, or a shell, over a
// WebSocket of execstream frames: the pool host's console, or a snapshot
// build's box.
type poolExecRoute struct {
	// path is the route's path under the server's base URL.
	path string
	// kind names the session in what is said of it, and where its interrupt
	// lands.
	kind, where string
	// persistentShell indicates that a shell survives its client detaching.
	persistentShell bool
}

// poolConsoleRoute is the console of the host of pool poolID.
func poolConsoleRoute(projectID, poolID string) poolExecRoute {
	return poolExecRoute{
		path: "/api/projects/" + url.PathEscape(projectID) + "/pools/" + url.PathEscape(poolID) + "/console",
		kind: "pool console", where: "the pool host",
		persistentShell: true,
	}
}

// attachPoolExec holds a pool exec session until it ends. A non-nil resume
// is reported to a terminal that resumes programs.
func (a *App) attachPoolExec(ctx context.Context, route poolExecRoute, argv []string, tty bool, resume []string, stdin io.Reader, stdout, stderr io.Writer) error {
	console := client.NewOSConsole(stdin, stdout)
	var cols, rows int
	if console != nil {
		cols, rows, _ = console.Size()
	}
	frames, err := a.openPoolExecAttach(ctx, route, argv, tty, rows, cols)
	if err != nil {
		return err
	}
	defer frames.Close()

	// One filter for the whole session: the detach chord is a pair of
	// keystrokes and can land in separate reads.
	chord := newDetachFilter(a.leader())
	session := client.New(client.Options{
		Conn:        frames,
		Stdin:       stdin,
		Stdout:      stdout,
		Stderr:      stderr,
		Console:     console,
		Kind:        route.kind,
		Action:      "open " + route.kind,
		RequireExit: len(argv) > 0,
		ErrorFrame:  func(payload []byte) error { return fmt.Errorf("%s: %s", route.kind, terminalSafe(string(payload))) },
		RawMode:     tty,
		Terminal:    tty,
		// The shell outlives the attach, as a raw attach's terminal does, so
		// losing this terminal detaches from it. A one-off command keeps the
		// default, as exec does.
		DetachOnHangup: route.persistentShell && len(argv) == 0,
		CopyInput: func(ctx context.Context, s *client.Session) error {
			if len(argv) == 0 {
				return copyTerminalInput(ctx, s, chord, false)
			}
			return copySandboxExecInput(ctx, s, true)
		},
		InterruptNotice: interruptNotice(stderr, tty, route.where),
		OtherErr: func(err error) (bool, error) {
			if client.IsDone(err) {
				return true, nil
			}
			return false, err
		},
	})
	if err := session.WriteInitialResize(); err != nil {
		return err
	}
	// Told before the stream writes anything, so the report never lands
	// inside the shell's own output.
	reporter := a.programResume(stdout)
	reporter.report(resume)
	err = session.Run(ctx)
	reporter.settle(err, session.HungUp())
	if errors.Is(err, client.ErrInterrupted) {
		return interruptedExit()
	}
	return err
}

// openPoolExecAttach dials route's websocket. The size travels as query
// parameters so the shell's first prompt is already drawn at the caller's size,
// before the session's own resize tracking has said anything.
func (a *App) openPoolExecAttach(ctx context.Context, route poolExecRoute, argv []string, tty bool, rows, cols int) (*directAttachFrames, error) {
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
		return nil, fmt.Errorf("open %s: unsupported websocket base URL scheme %q", route.kind, u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + route.path
	query := url.Values{}
	for _, arg := range argv {
		query.Add("command", arg)
	}
	if len(argv) > 0 {
		query.Set("tty", strconv.FormatBool(tty))
	}
	if tty && rows > 0 && cols > 0 {
		query.Set("rows", strconv.Itoa(rows))
		query.Set("cols", strconv.Itoa(cols))
	}
	u.RawQuery = query.Encode()
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			if message := attachErrorMessage(body); message != "" {
				return nil, fmt.Errorf("open %s: %s", route.kind, message)
			}
		}
		return nil, fmt.Errorf("open %s: %w", route.kind, err)
	}
	return &directAttachFrames{conn: websocket.NetConn(ctx, conn, websocket.MessageBinary)}, nil
}
