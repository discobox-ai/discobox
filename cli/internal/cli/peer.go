package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// newPeerCommand groups this machine's own identity and the peers a server
// admits.
//
// Nothing here says "iroh": managing who may reach a server is a thing an
// operator does about Discobox, not about the transport underneath it
// (ADR 0097 §7).
//
// Only `id` is local. It reads and generates this machine's key file and talks
// to no server, which is what makes it usable from a machine that has no access
// yet; everything else is an ordinary API call and so works over whatever
// transport --server names (ADR 0095 §5 on iroh IDs).
func (a *App) newPeerCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "peer",
		Aliases: []string{"peers"},
		Short:   "Manage this machine's peer ID and the peers this server admits",
		// Enrollments are server-wide; peer add names its project with
		// --in-project.
		Annotations: map[string]string{ignoresGlobalFlagsAnnotation: "project"},
	}
	cmd.AddCommand(a.newPeerIDCommand())
	cmd.AddCommand(a.newPeerListCommand())
	cmd.AddCommand(a.newPeerAddCommand())
	cmd.AddCommand(a.newPeerRemoveCommand())
	return cmd
}

func (a *App) newPeerIDCommand() *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "id",
		Short: "Print this machine's peer ID",
		Long: "Print this machine's peer ID, generating the identity on first use.\n\n" +
			"Enroll the printed ID on a server — `discobox admin peer add <id> --role <role>` there, or in\n" +
			"its authorized_ids file — to let this machine reach it. The ID is an address,\n" +
			"not a secret: it is disclosed to any relay that forwards for it, so enrolling\n" +
			"it is what grants access, and removing it is what revokes access.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := a.localPeerID(cmd, path)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), id)
			return nil
		},
	}
	cmd.Flags().StringVar(&path, "identity-file", "", "Path to the iroh identity key (default: the CLI state directory)")
	return cmd
}

func (a *App) newPeerListCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the peers enrolled on this server",
		Long: "List the peers enrolled on this server.\n\n" +
			"Entries in the server's authorized_ids file are a separate layer and do not\n" +
			"appear here: they are not API-managed, and `rm` cannot remove them.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			res, err := client.ListPeers(cmd.Context())
			if err != nil {
				return err
			}
			body, err := expectResponse[apimodel.ListPeersBody](res)
			if err != nil {
				return err
			}
			return a.writePeers(cmd, body.GetPeers())
		},
	}
	a.addQuietFlag(cmd)
	return cmd
}

func (a *App) newPeerAddCommand() *cobra.Command {
	var name, role, user, project string
	cmd := &cobra.Command{
		Use:   "add [PEER_ID] --role viewer|member|admin [--user NAME --in-project PROJECT]",
		Short: "Enroll a peer on this server",
		Long: "Enroll a peer, permitting it to connect to this server, and say what it may do.\n\n" +
			"With no argument, this machine's own ID is enrolled — what `discobox admin\n" +
			"peer id` prints — which is the usual shape of the first enrollment, run on the\n" +
			"server host over its local socket with --role admin. After that, an enrolled\n" +
			"admin of the whole server can enroll the next one remotely.\n\n" +
			"--role is required:\n" +
			"  viewer  lists and reads the project's discoboxes: their terminals' output,\n" +
			"          services, logs and files. It creates nothing, types into nothing,\n" +
			"          and sees no secret.\n" +
			"  member  is a viewer that also creates discoboxes and uses the ones it\n" +
			"          created: their terminals, files, power, ports and source. It uses\n" +
			"          no other user's discobox, and binds or approves no secret.\n" +
			"  admin   holds everything in its project. With no --in-project, it holds the\n" +
			"          whole server and acts as its default user: what every enrollment\n" +
			"          made before roles existed is.\n\n" +
			"A viewer or a member names the user it acts as (--user) and the project it\n" +
			"acts in (--in-project); so does an admin of one project. What a peer creates or\n" +
			"answers is recorded as that user's, and peers naming the same user act as one.\n" +
			"Only an admin of the whole server enrolls or revokes peers. To change what a\n" +
			"peer may do, remove it and enroll it again.",
		Example: "  discobox admin peer add --role admin\n" +
			"  discobox admin peer add d1-... --role member --user alice --in-project web\n" +
			"  discobox admin peer add d1-... --role viewer --user bob --in-project web",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			peerRole := apiclientgen.CreatePeerBodyRole(strings.TrimSpace(role))
			if err := peerRole.Validate(); err != nil {
				return fmt.Errorf("--role is required: viewer, member or admin")
			}
			body := &apimodel.CreatePeerBody{Role: apiclientgen.NewOptCreatePeerBodyRole(peerRole)}
			if len(args) == 1 {
				body.PeerId = strings.TrimSpace(args[0])
			} else {
				local, err := a.localPeerID(cmd, "")
				if err != nil {
					return err
				}
				body.PeerId = local
			}
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				body.SetName(apiclientgen.NewOptString(trimmed))
			}
			if trimmed := strings.TrimSpace(user); trimmed != "" {
				body.SetUser(apiclientgen.NewOptString(trimmed))
			}
			// Not the root's --project, which says where a command runs and
			// defaults to DISCOBOX_PROJECT: an enrollment's project is what
			// it is scoped to, and an environment variable set for
			// everything else this shell runs must never narrow it.
			if trimmed := strings.TrimSpace(project); trimmed != "" {
				projectID, err := a.resolvePeerProject(cmd, client, trimmed)
				if err != nil {
					return err
				}
				body.SetProjectId(apiclientgen.NewOptString(projectID))
			}
			res, err := client.CreatePeer(cmd.Context(), body)
			if err != nil {
				return err
			}
			enrolled, err := expectResponse[apimodel.Peer](res)
			if err != nil {
				return err
			}
			return a.writePeer(cmd, enrolled)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Optional label for the peer")
	cmd.Flags().StringVar(&role, "role", "", "What the peer may do: viewer, member or admin (required)")
	cmd.Flags().StringVar(&user, "user", "", "The user the peer acts as, with --in-project")
	cmd.Flags().StringVar(&project, "in-project", "", "The project the peer acts in, by name, ID or \"default\"; omitted, the whole server (admin only)")
	_ = cmd.RegisterFlagCompletionFunc("role", cobra.FixedCompletions([]string{"viewer", "member", "admin"}, cobra.ShellCompDirectiveNoFileComp))
	return cmd
}

// resolvePeerProject resolves --in-project, a name, an ID or "default", to the
// project ID an enrollment records: the server resolves "default" for the
// caller, and an enrollment must name the project, not the alias.
func (a *App) resolvePeerProject(cmd *cobra.Command, client *apiclientgen.Client, project string) (string, error) {
	projectID, err := a.resolveProjectID(cmd.Context(), client, project)
	if err != nil {
		return "", err
	}
	res, err := client.GetProject(cmd.Context(), apiclientgen.GetProjectParams{ProjectId: projectID})
	if err != nil {
		return "", err
	}
	resolved, err := expectResponse[apimodel.Project](res)
	if err != nil {
		return "", err
	}
	return resolved.ID, nil
}

func (a *App) newPeerRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm PEER_ID...",
		Aliases: []string{"delete", "remove"},
		Short:   "Revoke enrolled peers",
		Long: "Revoke enrolled peers, by full peer ID or by an unambiguous prefix.\n\n" +
			"A revoked ID is refused on its next connection; connections it already has\n" +
			"are not torn down. This cannot remove an entry from the server's\n" +
			"authorized_ids file, which is not API-managed.\n\n" + actionManyJSONHelp,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			return a.runActionMany(cmd, args, "peer", "revoke", "revoked", func(arg string) (string, error) {
				res, err := client.DeletePeer(cmd.Context(), apiclientgen.DeletePeerParams{PeerId: arg})
				if err != nil {
					return "", err
				}
				if err := expectNoContent[apiclientgen.DeletePeerNoContent](res); err != nil {
					return "", err
				}
				return arg, nil
			})
		},
	}
}

// localPeerID returns this machine's peer ID, generating the identity if it
// has none and saying so when it does — minting a credential silently is how an
// operator ends up with one they cannot find.
func (a *App) localPeerID(cmd *cobra.Command, path string) (string, error) {
	if path == "" {
		path = defaultIrohIdentityPath()
	}
	id, created, err := loadOrCreateIrohIdentity(path)
	if err != nil {
		return "", err
	}
	if created {
		fmt.Fprintf(cmd.ErrOrStderr(), "generated a new iroh identity at %s\n", path)
	}
	return id.String(), nil
}
