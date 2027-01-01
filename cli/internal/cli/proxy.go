package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/portforward"
	"github.com/discobox-ai/discobox/pkg/sandboxservices"
)

// proxyPollInterval is how often the sandbox is asked what it is listening on.
// The listing is pushed to the control plane by the sandbox-agent's own
// watcher (ADR 0046), so this only bounds how late a new port shows up here.
const proxyPollInterval = 2 * time.Second

type proxyOptions struct {
	address  string
	interval time.Duration
	ports    []string
}

// newProxyCommand implements `discobox proxy`: hold a local port open for every
// port the sandbox reports, for as long as the command runs.
func (a *App) newProxyCommand() *cobra.Command {
	var opts proxyOptions
	cmd := &cobra.Command{
		Use:   "proxy [DISCOBOX]",
		Short: "Forward a discobox's listening ports to local ports",
		Long: `Forward the ports a discobox's own processes listen on to local ports — the
TCP ports they listen on, and the UDP ports they have bound.

Without DISCOBOX the discobox is taken from the ones "discobox ls" shows: the
only one when there is one, otherwise you are asked to pick.

The discobox reports what its own processes are serving, and each port is bound
locally at the same number when it is free and at the nearest one above it when
it is not — a discobox serving 8080 is http://localhost:8081 when something else
already has 8080. Ports that appear while the command runs are bound as they
appear, and the command prints every bind and every connection it forwards. A
port a service under .discobox/services declares is printed with that service's
name and id, so the list says what each port is.

The discobox's desktop is forwarded like any other port, but it only opens
with its access key, which the discobox makes anew each time it boots. Once
the desktop's port is bound the command prints the link that opens it, key
included. Anyone who has that link can use the desktop, so share it as you
would a password.

Only ports the discobox's user holds are found on their own. A port held by
root — a server started with sudo, a nested Docker container's published port,
a systemd unit — is not reported, so it is forwarded only once a service under
.discobox/services declares it under ports:, or when --port names it.

A port below 1024 that this machine does not let you bind is searched for from
its number plus 8000 instead, so the discobox's 80 is http://localhost:8080
when 8080 is free.

A UDP port is bound locally by the same rule, independently of the TCP port of
the same number. Each local address that sends it datagrams gets its own tunnel,
closed after a minute with nothing sent either way.

--port narrows that to the ports you name, and forwards them whether or not the
discobox has reported them yet — the report is a poll behind, and a port you just
started is one you want now. A bare number is a TCP port; write 5353/udp for a
UDP one.

A local port stays bound once it has been given out, even if what was behind it
in the discobox restarts and drops off the listing for a moment, so a URL you
have open keeps working. Forwarding stops when the command does.`,
		Example: `  discobox proxy
  discobox proxy sbx_01hq
  discobox proxy --port 8080 --port 5432
  discobox proxy --port 5353/udp
  discobox proxy --address 0.0.0.0`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			requested, err := parseProxyPorts(opts.ports)
			if err != nil {
				return err
			}
			// Forwarded from the server the discobox is on.
			a, projectID, sandboxID, client, err := a.selectOptionalSandbox(cmd, args)
			if err != nil {
				return err
			}
			return a.runProxy(cmd.Context(), client, projectID, sandboxID, opts, requested, cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&opts.address, "address", portforward.DefaultBindAddress, "Local address to bind forwarded ports on")
	cmd.Flags().DurationVar(&opts.interval, "interval", proxyPollInterval, "How often to ask the discobox what it is listening on")
	cmd.Flags().StringSliceVar(&opts.ports, "port", nil, "Discobox port to forward whether or not it has been reported, as 8080 or 5353/udp; repeatable, and forwards every reported port when unset")
	return cmd
}

// proxyStatusLines is how `discobox proxy` writes a line to status: a forward
// event, or why the listing failed.
//
// Events arrive from every accept loop and every forwarded connection at once;
// the writer behind them is one terminal. And nearly every value in a line is
// the box's: a port's service name and ID, the address it reported to dial,
// and a refused tunnel's message, which the in-box hop writes and the dial
// error carries. So each line is made terminal-safe whole, as it is written,
// rather than field by field: an error built from a field nobody escaped
// would still reach the terminal raw.
func proxyStatusLines(status io.Writer) func(string) {
	var mu sync.Mutex
	return func(line string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(status, terminalSafe(line))
	}
}

func (a *App) runProxy(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string, opts proxyOptions, requested []portforward.Target, status io.Writer) error {
	dialer, err := a.sandboxPortDialer(projectID, sandboxID)
	if err != nil {
		return err
	}

	say := proxyStatusLines(status)
	forwarder := portforward.New(ctx, portforward.Options{
		Dialer:      dialer,
		BindAddress: opts.address,
		Observe: func(event portforward.Event) {
			say(event.String())
			// The desktop refuses a browser without its access token, so
			// the port alone does not open it: the link that does is said
			// once it is bound. Off the forwarder's goroutine, because it
			// asks the server.
			if event.Kind == portforward.Bound && event.Target.ServiceID == sandboxservices.DesktopID {
				go func() {
					link, err := proxyDesktopLink(ctx, client, projectID, sandboxID, opts.address, event.Target, event.Local)
					if err != nil {
						say(fmt.Sprintf("the desktop cannot be linked: %v", err))
						return
					}
					say("open the desktop at " + link)
				}()
			}
		},
	})
	defer forwarder.Close()

	fmt.Fprintf(status, "Forwarding ports from %s (Ctrl-C to stop)\n", sandboxID)

	interval := opts.interval
	if interval <= 0 {
		interval = proxyPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// reported is the last listing that arrived. A failed one leaves it as it
	// was rather than empty: a named port's dial host, protocol and service
	// come from the listing, and a blip in the API is not the sandbox
	// forgetting them.
	var reported []portforward.Target
	// failure is the last listing's failure, said once while it stays the same:
	// a pool can be away for minutes, and it is asked every few seconds.
	var failure string
	for {
		listed, err := a.fetchSandboxPortTargets(ctx, client, projectID, sandboxID)
		if err != nil {
			// The sandbox is asked again on the next tick. A listing that
			// failed is not a reason to drop the ports already bound: the
			// tunnels through them are still good, and named ports do not
			// depend on the listing at all.
			if text := err.Error(); text != failure {
				failure = text
				say("listing ports: " + text)
			}
		} else {
			failure = ""
			reported = listed
		}
		if err == nil || len(requested) > 0 {
			forwarder.Set(proxyTargets(reported, requested))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// proxyTargets is what to forward: everything the sandbox reports, or exactly
// the ports --port named.
//
// A named port is forwarded whether or not it has been reported yet. Naming
// one is a statement that it is there, and the report is behind by up to the
// agent's own poll (ADR 0046) — waiting for the listing to agree would make
// the flag useless in the minute after a server starts, which is the minute
// someone reaches for it. What is reported about a named port is still used:
// it carries the address to dial, what the port speaks, and the service it
// belongs to.
func proxyTargets(reported, requested []portforward.Target) []portforward.Target {
	if len(requested) == 0 {
		return reported
	}
	type key struct {
		network portforward.Network
		port    int
	}
	byPort := make(map[key]portforward.Target, len(reported))
	for _, target := range reported {
		byPort[key{target.Network, target.Port}] = target
	}
	out := make([]portforward.Target, 0, len(requested))
	for _, named := range requested {
		if target, ok := byPort[key{named.Network, named.Port}]; ok {
			out = append(out, target)
			continue
		}
		out = append(out, named)
	}
	return out
}

// parseProxyPorts reads --port: a port number for a TCP port, and the number
// with a /udp or /tcp suffix to say which, the way a Docker publish does. Each
// comes back as a target with the host a port nothing has reported is dialed
// at.
func parseProxyPorts(values []string) ([]portforward.Target, error) {
	out := make([]portforward.Target, 0, len(values))
	for _, value := range values {
		number, suffix, _ := strings.Cut(strings.TrimSpace(value), "/")
		network := portforward.TCP
		switch strings.ToLower(suffix) {
		case "", "tcp":
		case "udp":
			network = portforward.UDP
		default:
			return nil, fmt.Errorf("--port %q: %q is not tcp or udp", value, suffix)
		}
		port, err := strconv.Atoi(number)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("--port %q: %q is not a port number", value, number)
		}
		out = append(out, portforward.Target{Network: network, Host: dialHostForPort(nil, network), Port: port})
	}
	return out, nil
}

// proxyDesktopLink is the URL that opens a discobox's desktop through the local
// end of its forward: the desktop refuses a request without its access token,
// which the discobox reports on its desktop's service, so the link carries it.
// A desktop that reported none, as one whose agent predates the token, opens
// without it, and its link carries none.
func proxyDesktopLink(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID, address string, target portforward.Target, local int) (string, error) {
	services, _, err := listSandboxServices(ctx, client, projectID, sandboxID)
	if err != nil {
		return "", err
	}
	for _, service := range services {
		if service.ID != sandboxservices.DesktopID {
			continue
		}
		scheme := "http"
		if target.Protocol == "https" {
			scheme = "https"
		}
		return sandboxservices.DesktopURL(scheme, linkHost(address), local, service.AccessToken.Or("")), nil
	}
	return "", errors.New("the discobox lists no desktop service")
}

// linkHost is the host a browser on this machine reaches a forward bound at
// address by: localhost for a loopback or wildcard bind — the name, which
// under WSL2 Windows' browser also resolves to the forward — and the address
// itself otherwise.
func linkHost(address string) string {
	ip := net.ParseIP(address)
	if address == "" || strings.EqualFold(address, "localhost") || ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return "localhost"
	}
	return address
}

// fetchSandboxPortTargets reads the sandbox and returns what it says its own
// processes are serving, as forward targets.
func (a *App) fetchSandboxPortTargets(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) ([]portforward.Target, error) {
	res, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return nil, err
	}
	sandbox, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return nil, err
	}
	if sandbox == nil {
		return nil, nil
	}
	if err := a.withLivePorts(ctx, projectID, sandbox); err != nil {
		return nil, err
	}
	return sandboxPortTargets(*sandbox), nil
}
