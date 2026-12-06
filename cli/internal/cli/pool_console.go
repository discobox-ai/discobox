package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/pkg/execstream/client"
)

// newPoolConsoleCommand implements `discobox admin pool console`: one command,
// run as root on the machine hosting a pool's runtime, for debugging the
// backend itself.
//
// The console is not a sandbox and not the pool agent. It is reached through
// the provider driver, so it answers even when the pool agent never came up.
// It has no terminal (ADR 26-12-04-307): the command runs over pipes.
func (a *App) newPoolConsoleCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "console [POOL] [--] CMD...",
		Short: "Run a command on a pool's host",
		Long: `Run a command as root on the machine hosting a pool's runtime.

On a Docker pool the command runs in a privileged container in the pool host's
PID, IPC, network, UTS, and cgroup namespaces, with the host filesystem at
/host and the host's Docker socket in place. It runs the pool image, so docker,
git, and curl are already there. Each command gets a container of its own,
removed when the command ends.

On a vm pool with a remote driver the command runs through the login shell of
the pool's machine. A vm pool on a local driver has no console, because the
pool agent runs on this machine itself: read its log with "discobox admin pool
logs" instead.

It is meant for debugging a backend — a WSL or macOS VM that will not boot
Docker, an agent that never registers — and reaches the host through the
provider driver rather than through the pool agent, so it still answers when
the agent does not.

The console runs one command, with no terminal: there is no interactive shell,
and full-screen programs (top, vim, less) do not draw. Stdin is attached,
stdout and stderr stay separate, and the command's exit status is returned.

The command follows POOL; an optional -- separates them explicitly.
Use a leading -- to omit POOL and use the default pool.
CLI flags go before POOL; everything after it is passed to the command.

Without POOL the project's default pool is used.`,
		Example: `  discobox admin pool console -- docker ps -a
  discobox admin pool console pool_01hq -- ps aux
  discobox admin pool console pool_01hq df -h
  discobox admin pool console -- sh -c 'ip addr; ss -ltnp'`,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: a.completePools,
		RunE: func(cmd *cobra.Command, args []string) error {
			line, err := splitTargetCommand(cmd, args)
			if err != nil {
				return err
			}
			if len(line.command) == 0 {
				return fmt.Errorf("the pool console runs a command and has no interactive shell; give one after the pool: %s [POOL] -- CMD", cmd.CommandPath())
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
			if line.target != "" {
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
			return a.attachPoolConsole(cmd.Context(), projectID, poolID, line.command, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	command.Flags().SetInterspersed(false)
	return command
}

func (a *App) attachPoolConsole(ctx context.Context, projectID, poolID string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	frames, err := a.openPoolConsoleAttach(ctx, projectID, poolID, argv)
	if err != nil {
		return err
	}
	defer frames.Close()

	session := client.New(client.Options{
		Conn:        frames,
		Stdin:       stdin,
		Stdout:      stdout,
		Stderr:      stderr,
		Console:     client.NewOSConsole(stdin, stdout),
		Kind:        "pool console",
		Action:      "open pool console",
		RequireExit: true,
		ErrorFrame:  func(payload []byte) error { return fmt.Errorf("pool console: %s", terminalSafe(string(payload))) },
		CopyInput: func(ctx context.Context, s *client.Session) error {
			return copySandboxExecInput(ctx, s, true)
		},
		InterruptNotice: interruptNotice(stderr, false, "the pool host"),
		OtherErr: func(err error) (bool, error) {
			if client.IsDone(err) {
				return true, nil
			}
			return false, err
		},
	})
	err = session.Run(ctx)
	if errors.Is(err, client.ErrInterrupted) {
		return interruptedExit()
	}
	return err
}

// openPoolConsoleAttach dials the console websocket for one command.
func (a *App) openPoolConsoleAttach(ctx context.Context, projectID, poolID string, argv []string) (*directAttachFrames, error) {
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
		return nil, fmt.Errorf("open pool console: unsupported websocket base URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/projects/" + url.PathEscape(projectID) + "/pools/" + url.PathEscape(poolID) + "/console"
	query := url.Values{}
	for _, arg := range argv {
		query.Add("command", arg)
	}
	u.RawQuery = query.Encode()
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			if message := attachErrorMessage(body); message != "" {
				return nil, fmt.Errorf("open pool console: %s", message)
			}
		}
		return nil, fmt.Errorf("open pool console: %w", err)
	}
	return &directAttachFrames{conn: websocket.NetConn(ctx, conn, websocket.MessageBinary)}, nil
}
