package cli

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/spf13/cobra"
)

// newServersCommand implements `discobox admin remote`: the servers this client
// lists discoboxes from beside its primary (ADR 0116 §3).
func (a *App) newServersCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "remote",
		Aliases: []string{"remotes"},
		Short:   "List and manage the servers discoboxes are listed from",
		Long: `List and manage the servers this client lists discoboxes from.

There is always a primary server: the one --server names, else the one
"discobox admin remote primary" chose, else the local one. Discoboxes are
created there unless you choose otherwise, and it is the only one started for
you.

Registered servers are listed beside it. "discobox ls" and "discobox console" list
every server's discoboxes, a command given a discobox ID finds it on whichever
server has it, and the console's run options can create one on any of them.
--server takes a registered server's name as well as an address.

A server's address is one of:

  discobox://<peer-id>        a peer, reached over iroh
  discobox://<host>:<port>    an https server, by IP or name
  discobox://<host>           a peer when a _discobox.<host> TXT record names
                              one, and an https server when none does
  discobox+http://<host>:<port>   a plain-http server, said outright

A discobox's address is its server's with the discobox after it,
discobox://<server>/<discobox>. Attaching to one registers the server it names.
discobox:///<discobox>, with no server, is a discobox on the primary server.

With no subcommand, this lists the servers.`,
		Example: `  discobox admin remote
  discobox admin remote add discobox://box.example.com
  discobox admin remote add discobox://10.0.0.5:8443 --name lab
  discobox admin remote rename lab workstation
  discobox admin remote primary workstation
  discobox admin remote primary --unset
  discobox admin remote rm workstation`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.listServers(cmd)
		},
	}
	cmd.AddCommand(a.newServersListCommand())
	cmd.AddCommand(a.newServersAddCommand())
	cmd.AddCommand(a.newServersRenameCommand())
	cmd.AddCommand(a.newServersPrimaryCommand())
	cmd.AddCommand(a.newServersRemoveCommand())
	return cmd
}

func (a *App) newServersListCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the primary server and the registered ones",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.listServers(cmd)
		},
	}
	a.addQuietFlag(cmd)
	return cmd
}

// serverRow is one server as `discobox admin remote` prints it.
type serverRow struct {
	Name       string `json:"name"`
	Address    string `json:"address"`
	ID         string `json:"id,omitempty"`
	Primary    bool   `json:"primary"`
	Registered bool   `json:"registered"`
}

func (a *App) listServers(cmd *cobra.Command) error {
	set, err := a.servers()
	if err != nil {
		return err
	}
	// A primary nobody registered goes by the name and the peer ID it gives
	// when it answers; a registered server by what was recorded when it was
	// registered. Listing servers is not a reason to start one, so the primary
	// is asked only if it is already running.
	if primary := set[0]; !primary.registered {
		if baseURL, httpClient, err := a.httpClientWithAutoStart(false); err == nil {
			if client, err := apiclientgen.NewClient(baseURL, apiclientgen.WithClient(httpClient)); err == nil {
				if name := offeredName(cmd.Context(), client); name != "" {
					primary.name = name
				}
			}
		}
		primary.id = a.peerID(cmd.Context())
	}
	rows := make([]serverRow, 0, len(set))
	for _, s := range set {
		rows = append(rows, serverRow{Name: s.name, Address: s.address, ID: s.id, Primary: s.primary, Registered: s.registered})
	}
	if a.output == "json" {
		return writeJSON(cmd.OutOrStdout(), map[string]any{"servers": rows})
	}
	// A server is named, not numbered, by every other verb here.
	if a.quiet {
		return writeResourceIDs(cmd.OutOrStdout(), rows, func(row serverRow) string { return row.Name })
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tADDRESS\tPRIMARY\tID")
	for _, row := range rows {
		primary := ""
		if row.Primary {
			primary = "yes"
		}
		id := row.ID
		if id == "" {
			id = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", row.Name, row.Address, primary, id)
	}
	return tw.Flush()
}

// serverAddTimeout bounds reaching a server being registered. It is longer than
// a listing's bound because this is the whole of what the command does, and a
// first dial through a relay can take several round trips.
const serverAddTimeout = 30 * time.Second

func (a *App) newServersAddCommand() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "add ADDRESS",
		Short: "Register a server, under the name it offers unless --name gives one",
		Long: `Register a server, so "discobox ls" and "discobox console" list its discoboxes.

The server is reached before anything is written down, so what gets registered
is a server that answered rather than a typo. It is registered under the name it
offers — its name setting, or its hostname — unless --name says otherwise, and
with its peer ID, which "discobox admin remote" lists and which recognizes the same
server registered again under another address.`,
		Example: `  discobox admin remote add discobox://box.example.com
  discobox admin remote add discobox://10.0.0.5:8443 --name lab`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.addServer(cmd, strings.TrimSpace(args[0]), strings.TrimSpace(name))
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Name to register the server under; defaults to the name the server offers")
	return cmd
}

func (a *App) addServer(cmd *cobra.Command, address, name string) error {
	if _, err := endpoint.Parse(address); err != nil {
		return err
	}
	reg, err := loadServerRegistry()
	if err != nil {
		return err
	}
	if i, ok := reg.byServer(address, ""); ok {
		return fmt.Errorf("%s is already registered, as %s", address, reg.Servers[i].Name)
	}
	if name != "" {
		if err := validServerName(name); err != nil {
			return err
		}
		if _, taken := reg.byName(name); taken {
			return fmt.Errorf("a server named %s is already registered", name)
		}
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), serverAddTimeout)
	defer cancel()
	target := a.forServer(address)
	client, err := target.apiClient()
	if err != nil {
		return err
	}
	res, err := client.ListProjects(ctx)
	if err == nil {
		_, err = expectResponse[apimodel.ListProjectsBody](res)
	}
	if err != nil {
		return fmt.Errorf("reach %s: %w", address, err)
	}
	// The peer ID is what makes this address one more way to reach a server
	// already registered under another, which only the server can say.
	peerID := target.peerID(ctx)
	// Both answers the server owes are collected before the lock, so the
	// registry is held for no longer than the edit takes.
	offered := ""
	if name == "" {
		offered = offeredName(ctx, client)
	}
	// Checked again here, against the registry as it is under the lock: the
	// checks above ran before two round trips, and are there to fail early
	// rather than to decide.
	if err := withServerRegistry(func(reg *serverRegistry) (bool, error) {
		if i, ok := reg.byServer(address, peerID); ok {
			return false, fmt.Errorf("%s is peer %s, already registered as %s", address, peerID, reg.Servers[i].Name)
		}
		if i, ok := reg.byServer(address, ""); ok {
			return false, fmt.Errorf("%s is already registered, as %s", address, reg.Servers[i].Name)
		}
		if name == "" {
			name = uniqueServerName(*reg, registrationName(offered, address))
		} else if _, taken := reg.byName(name); taken {
			return false, fmt.Errorf("a server named %s is already registered", name)
		}
		reg.Servers = append(reg.Servers, registeredServer{Name: name, Address: address, ID: peerID})
		return true, nil
	}); err != nil {
		return err
	}
	// Its discoboxes are listed from here now, so ssh reaches them from here
	// too: the same sync a create on that server does. A failure is a note
	// rather than the command's, since the server is registered either way and
	// `discobox admin ssh-config --write` is the way to try again.
	notes := printedNotes(cmd.ErrOrStderr())
	registered := &server{name: name, address: address, registered: true, app: a.forServer(address)}
	if err := registered.writeSSHConfig(ctx, "", inlineSSHIncludePrompt(cmd, nil, notes), notes); err != nil {
		notes("could not sync the SSH config for %s: %v", name, err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), name)
	return nil
}

func (a *App) newServersRenameCommand() *cobra.Command {
	return &cobra.Command{
		Use:               "rename NAME NEW_NAME",
		Short:             "Rename a registered server",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeServerNames(1),
		RunE: func(_ *cobra.Command, args []string) error {
			from, to := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
			if err := validServerName(to); err != nil {
				return err
			}
			return withServerRegistry(func(reg *serverRegistry) (bool, error) {
				i, ok := reg.byName(from)
				if !ok {
					return false, fmt.Errorf("no server named %s is registered", from)
				}
				if j, taken := reg.byName(to); taken && j != i {
					return false, fmt.Errorf("a server named %s is already registered", to)
				}
				reg.Servers[i].Name = to
				return true, nil
			})
		},
	}
}

func (a *App) newServersRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:               "rm NAME...",
		Aliases:           []string{"delete", "remove"},
		Short:             "Unregister a server; the server itself is not touched",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeServerNames(-1),
		RunE: func(_ *cobra.Command, args []string) error {
			return withServerRegistry(func(reg *serverRegistry) (bool, error) {
				for _, name := range args {
					i, ok := reg.byName(strings.TrimSpace(name))
					if !ok {
						return false, fmt.Errorf("no server named %s is registered", name)
					}
					// Removing the recorded primary would leave every command
					// aimed at a server nothing lists; which one takes its place
					// is the user's to say.
					if reg.Primary != "" && serverKey(reg.Servers[i].Address) == serverKey(reg.Primary) {
						return false, fmt.Errorf("%s is the primary server; make another one primary with `discobox admin remote primary`, or the local server with `discobox admin remote primary --unset`, first", name)
					}
					reg.Servers = append(reg.Servers[:i], reg.Servers[i+1:]...)
				}
				return true, nil
			})
		},
	}
}

func (a *App) newServersPrimaryCommand() *cobra.Command {
	var registerCurrent, unset bool
	cmd := &cobra.Command{
		Use:   "primary [NAME | --unset]",
		Short: "Print the primary server, or make a registered server or the local one the primary",
		Long: `Print the primary server, or make a registered server or the local one the
primary.

The primary is where discoboxes are created unless you choose otherwise, and
what every command talks to when --server and DISCOBOX_SERVER name no server.
Both still win for the command they are given to.

--unset clears the recorded primary, so the local server is the primary again,
as it is when none was ever chosen. The server that was the primary stays
registered, and "discobox admin remote rm" can then remove it.

The primary being replaced is not registered unless --register-current says
so: a server only --server named, or the local one, is otherwise no longer
listed until "discobox admin remote add" registers it. As with add, it has to
answer to be registered, and nothing is changed when it does not.`,
		Example: `  discobox admin remote primary
  discobox admin remote primary workstation
  discobox admin remote primary --unset
  discobox --server discobox://10.0.0.5:8443 admin remote primary workstation --register-current`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServerNames(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if unset {
				if len(args) > 0 {
					return fmt.Errorf("--unset makes the local server the primary; it takes no server name")
				}
				return a.setPrimaryServer(cmd, "", registerCurrent)
			}
			if len(args) == 0 {
				if registerCurrent {
					return fmt.Errorf("--register-current needs a server to make the primary")
				}
				return a.printPrimaryServer(cmd)
			}
			return a.setPrimaryServer(cmd, strings.TrimSpace(args[0]), registerCurrent)
		},
	}
	cmd.Flags().BoolVar(&registerCurrent, "register-current", false, "Register the primary being replaced, under the name it offers, when it is not registered already")
	cmd.Flags().BoolVar(&unset, "unset", false, "Clear the recorded primary, so the local server is the primary again")
	return cmd
}

func (a *App) printPrimaryServer(cmd *cobra.Command) error {
	set, err := a.servers()
	if err != nil {
		return err
	}
	primary := set[0]
	if a.output == "json" {
		return writeJSON(cmd.OutOrStdout(), serverRow{Name: primary.name, Address: primary.address, ID: primary.id, Primary: true, Registered: primary.registered})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", primary.name, primary.address)
	return nil
}

// setPrimaryServer records the registered server name as the primary (ADR
// 0135), or, when name is empty, clears the recorded primary so the local
// server is the primary again, as it is when none was ever recorded: the
// person saying which server replaces it, as 0135 §3 asks before rm removes
// the old one. registerCurrent also registers the primary it replaces — this
// invocation's, however it was named — in the same write, when nothing
// registered is that server and it is not the local server being made the
// primary again; without it, one nobody registered is listed no longer.
func (a *App) setPrimaryServer(cmd *cobra.Command, name string, registerCurrent bool) error {
	notes := printedNotes(cmd.ErrOrStderr())
	// Checked before the current primary is asked anything, so a mistyped name
	// is said to be one rather than waiting out a server that is down; the
	// check under the lock below is the one that decides.
	if name != "" {
		reg, err := loadServerRegistry()
		if err != nil {
			return err
		}
		if _, ok := reg.byName(name); !ok {
			return fmt.Errorf("no server named %s is registered; `discobox admin remote add` registers one", name)
		}
	}
	var current *server
	var offered, peerID string
	if registerCurrent {
		set, err := a.servers()
		if err != nil {
			return err
		}
		replacingLocal := name == "" && serverKey(set[0].address) == serverKey(endpoint.DefaultEndpoint())
		if !set[0].registered && !replacingLocal {
			current = set[0]
			// Asked before the lock, and without being started, as add asks:
			// what gets registered is a server that answered, and one that
			// did not fails the command before anything is written.
			ctx, cancel := context.WithTimeout(cmd.Context(), serverAddTimeout)
			defer cancel()
			baseURL, httpClient, err := a.httpClientWithAutoStart(false)
			if err != nil {
				return err
			}
			client, err := apiclientgen.NewClient(baseURL, apiclientgen.WithClient(httpClient))
			if err != nil {
				return err
			}
			res, err := client.ListProjects(ctx)
			if err == nil {
				_, err = expectResponse[apimodel.ListProjectsBody](res)
			}
			if err != nil {
				return fmt.Errorf("reach %s to register it: %w", current.address, err)
			}
			offered = offeredName(ctx, client)
			peerID = a.peerID(ctx)
		}
	}
	var registered string
	if err := withServerRegistry(func(reg *serverRegistry) (bool, error) {
		// The local server is the primary when none is recorded, so choosing
		// it records nothing, and a later release that moves its socket moves
		// the primary with it.
		primary := ""
		if name != "" {
			i, ok := reg.byName(name)
			if !ok {
				return false, fmt.Errorf("no server named %s is registered; `discobox admin remote add` registers one", name)
			}
			if serverKey(reg.Servers[i].Address) != serverKey(endpoint.DefaultEndpoint()) {
				primary = reg.Servers[i].Address
			}
		}
		changed := false
		if current != nil {
			if _, ok := reg.byServer(current.address, peerID); !ok {
				registered = uniqueServerName(*reg, registrationName(offered, current.address))
				reg.Servers = append(reg.Servers, registeredServer{Name: registered, Address: current.address, ID: peerID})
				changed = true
			}
		}
		if reg.Primary != primary {
			reg.Primary = primary
			changed = true
		}
		return changed, nil
	}); err != nil {
		return err
	}
	if registered != "" {
		notes("Registered %s as %s", current.address, registered)
	}
	// A recorded primary is the fallback, so where --server or
	// DISCOBOX_SERVER names a server the switch does not take, and saying
	// nothing would look like it had.
	if serverChosen(cmd) {
		if name == "" {
			name = "The local server"
		}
		notes("%s is the primary wherever --server and %s name no server; here they still do", name, serverEnv)
	}
	return nil
}

// completeServerNames offers the registered servers' names for the first
// positions arguments, or every argument when positions is negative.
func completeServerNames(positions int) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if positions >= 0 && len(args) >= positions {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		reg, err := loadServerRegistry()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		names := make([]string, 0, len(reg.Servers))
		for _, entry := range reg.Servers {
			names = append(names, entry.Name)
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
}
