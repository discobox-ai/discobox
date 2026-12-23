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
	"github.com/discobox-ai/discobox/pkg/execstream/inputwindow"
)

// newPoolConsoleCommand implements `discobox admin pool console`: a root shell,
// or one command, on the machine hosting a pool's runtime, for debugging the
// backend itself.
//
// The console is not a sandbox and not the pool agent. It is reached through
// the provider driver, so it answers even when the pool agent never came up.
// A command runs over pipes (ADR 26-12-04-307); the shell, and a command run
// with -t, run on a terminal the agent makes on the pool's host (ADR
// 26-12-11-469).
func (a *App) newPoolConsoleCommand() *cobra.Command {
	var forceTTY bool
	command := &cobra.Command{
		Use:   "console [POOL] [--] [CMD...]",
		Short: "Open a root shell, or run a command, on a pool's host",
		Long: `Open a root shell on the machine hosting a pool's runtime, or run one
command there as root.

On a Docker pool the console runs in a privileged container in the pool host's
PID, IPC, network, UTS, and cgroup namespaces, with the host filesystem at
/host and the host's Docker socket in place. It runs the pool image, so docker,
git, and curl are already there. Each console gets a container of its own,
removed when it ends.

On a vm pool with a remote driver the console runs in the pool's machine. A vm
pool on a local driver has no console, because the pool agent runs on this
machine itself: read its log with "discobox admin pool logs" instead.

It is meant for debugging a backend — a WSL or macOS VM that will not boot
Docker, an agent that never registers — and reaches the host through the
provider driver rather than through the pool agent, so it still answers when
the agent does not.

Without a command the console is an interactive login shell on a terminal:
line editing, job control, and full-screen programs (top, vim, less) work, and
the terminal follows this window's size. The terminal is made on the pool's
host by the discobox agent placed there, so a host whose provisioning never
placed the agent has no shell, nor -t; a command without -t still runs there.
Detaching (the leader key, then d), or losing this terminal, ends the shell:
nothing is kept to reattach to.

A command runs over pipes, with no terminal: stdin is attached, stdout and
stderr stay separate, and the command's exit status is returned. With -t it
runs on a terminal instead, as the shell does, with its output merged.

The command follows POOL; an optional -- separates them explicitly.
Use a leading -- to omit POOL and use the default pool.
CLI flags go before POOL; everything after it is passed to the command.

Without POOL the project's default pool is used.`,
		Example: `  discobox admin pool console
  discobox admin pool console pool_01hq
  discobox admin pool console -- docker ps -a
  discobox admin pool console pool_01hq df -h
  discobox admin pool console -t pool_01hq -- top`,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: a.completePools,
		RunE: func(cmd *cobra.Command, args []string) error {
			line, err := splitTargetCommand(cmd, args)
			if err != nil {
				return err
			}
			tty := forceTTY || len(line.command) == 0
			if tty && !isTerminalStream(cmd.InOrStdin()) {
				if len(line.command) == 0 {
					return fmt.Errorf("the pool console's shell needs a terminal, and stdin is not one; give a command to run without one: %s [POOL] -- CMD", cmd.CommandPath())
				}
				return errors.New("-t runs the command on a terminal, and stdin is not one")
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
			if len(line.command) == 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "Opening a root shell on pool %s's host (%s to detach, which ends it)\n", poolID, a.detachHint())
			}
			err = a.attachPoolExec(cmd.Context(), poolConsoleRoute(projectID, poolID), line.command, tty, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
			if tty && (errors.Is(err, errTerminalDetached) || errors.Is(err, client.ErrHungUp)) {
				return nil
			}
			return err
		},
	}
	command.Flags().SetInterspersed(false)
	command.Flags().BoolVarP(&forceTTY, "tty", "t", false, "Run the command on a terminal")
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
}

// poolConsoleRoute is the console of the host of pool poolID.
func poolConsoleRoute(projectID, poolID string) poolExecRoute {
	return poolExecRoute{
		path: "/api/projects/" + url.PathEscape(projectID) + "/pools/" + url.PathEscape(poolID) + "/console",
		kind: "pool console", where: "the pool host",
	}
}

// attachPoolExec opens route's session, running argv, or a shell when it is
// empty, on a terminal when tty says so, and holds it until it ends.
func (a *App) attachPoolExec(ctx context.Context, route poolExecRoute, argv []string, tty bool, stdin io.Reader, stdout, stderr io.Writer) error {
	console := client.NewOSConsole(stdin, stdout)
	var cols, rows int
	if tty && console != nil {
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
		InputWindow: frames.window,
		Kind:        route.kind,
		Action:      "open " + route.kind,
		RequireExit: true,
		ErrorFrame:  func(payload []byte) error { return fmt.Errorf("%s: %s", route.kind, terminalSafe(string(payload))) },
		RawMode:     tty,
		Terminal:    tty,
		// Nothing outlives the session to come back to: losing this
		// terminal ends it as a detach does.
		DetachOnHangup: tty,
		CopyInput: func(ctx context.Context, s *client.Session) error {
			if tty {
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
	if tty {
		if err := session.WriteInitialResize(); err != nil {
			return err
		}
	}
	err = session.Run(ctx)
	if errors.Is(err, client.ErrInterrupted) {
		return interruptedExit()
	}
	return err
}

// openPoolExecAttach dials route's websocket. A terminal's size travels as
// query parameters, so the shell's first prompt is drawn at the caller's size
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
	// A console with no command is a terminal already; a command asks.
	if tty && len(argv) > 0 {
		query.Set("tty", "true")
	}
	if tty && rows > 0 && cols > 0 {
		query.Set("rows", strconv.Itoa(rows))
		query.Set("cols", strconv.Itoa(cols))
	}
	u.RawQuery = query.Encode()
	options := &websocket.DialOptions{HTTPClient: httpClient}
	// A command with no terminal takes Ctrl-C as a frame, which must not wait
	// behind stdin the command is not reading. A server or route that agrees
	// no window is sent stdin as it comes.
	if !tty && len(argv) > 0 {
		options.Subprotocols = []string{inputwindow.Subprotocol}
	}
	conn, resp, err := websocket.Dial(ctx, u.String(), options)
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
	frames := &directAttachFrames{conn: websocket.NetConn(ctx, conn, websocket.MessageBinary)}
	if conn.Subprotocol() == inputwindow.Subprotocol {
		frames.window = inputwindow.New()
	}
	return frames, nil
}
