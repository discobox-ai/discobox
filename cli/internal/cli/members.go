package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

var projectRoles = []string{
	string(apiclientgen.SetProjectMemberBodyRoleProjectView),
	string(apiclientgen.SetProjectMemberBodyRoleProjectMember),
	string(apiclientgen.SetProjectMemberBodyRoleProjectAdmin),
}

func (a *App) newProjectMemberCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "member", Aliases: []string{"members"}, Short: "Manage who may use a project", Long: `Manage who may use a project.

project_view sees the project and changes nothing. project_member also creates
discoboxes and works in its own. project_admin also changes the project,
including who may use it.

A project_member is trusted with the whole project: what its discobox runs can
reach what any discobox of the project can.

A person is named by their user ID, which they read with
"discobox admin whoami".`}

	list := &cobra.Command{Use: "ls PROJECT", Aliases: []string{"list"}, Short: "List a project's members", Args: cobra.ExactArgs(1), ValidArgsFunction: a.completeProjects, RunE: func(cmd *cobra.Command, args []string) error {
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		projectID, err := a.resolveProjectID(cmd.Context(), client, args[0])
		if err != nil {
			return err
		}
		res, err := client.ListProjectMembers(cmd.Context(), apiclientgen.ListProjectMembersParams{ProjectId: projectID})
		if err != nil {
			return err
		}
		body, err := expectResponse[apimodel.ListProjectMembersBody](res)
		if err != nil {
			return err
		}
		if a.quiet {
			return writeResourceIDs(cmd.OutOrStdout(), body.Members, func(member apimodel.ProjectMember) string { return member.UserId })
		}
		if a.output == "json" {
			return writeJSON(cmd.OutOrStdout(), body)
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "USER\tROLE\tSINCE")
		for _, member := range body.Members {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", terminalSafe(member.UserId), member.Role, formatTime(member.CreatedAt))
		}
		return tw.Flush()
	}}
	a.addQuietFlag(list)

	var role string
	set := &cobra.Command{Use: "set PROJECT USER_ID --role ROLE", Aliases: []string{"add"}, Short: "Add a member, or change their role", Args: cobra.ExactArgs(2), ValidArgsFunction: a.completeProjects, RunE: func(cmd *cobra.Command, args []string) error {
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		projectID, err := a.resolveProjectID(cmd.Context(), client, args[0])
		if err != nil {
			return err
		}
		body := &apimodel.SetProjectMemberBody{UserId: args[1], Role: apiclientgen.SetProjectMemberBodyRole(role)}
		res, err := client.SetProjectMember(cmd.Context(), body, apiclientgen.SetProjectMemberParams{ProjectId: projectID})
		if err != nil {
			return err
		}
		member, err := expectResponse[apimodel.ProjectMember](res)
		if err != nil {
			return err
		}
		if a.output == "json" {
			return writeJSON(cmd.OutOrStdout(), member)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s is %s\n", terminalSafe(member.UserId), member.Role)
		return err
	}}
	set.Flags().StringVar(&role, "role", "", "Role: project_view, project_member, or project_admin")
	_ = set.RegisterFlagCompletionFunc("role", cobra.FixedCompletions(projectRoles, cobra.ShellCompDirectiveNoFileComp))
	_ = set.MarkFlagRequired("role")

	remove := &cobra.Command{Use: "rm PROJECT USER_ID", Aliases: []string{"remove", "delete"}, Short: "Remove a member", Long: `Remove a member.

They lose the project at once, and their discoboxes stop being given its
secrets. Those discoboxes keep running: archive them with "discobox rm".`, Args: cobra.ExactArgs(2), ValidArgsFunction: a.completeProjects, RunE: func(cmd *cobra.Command, args []string) error {
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		projectID, err := a.resolveProjectID(cmd.Context(), client, args[0])
		if err != nil {
			return err
		}
		res, err := client.RemoveProjectMember(cmd.Context(), apiclientgen.RemoveProjectMemberParams{ProjectId: projectID, UserId: args[1]})
		if err != nil {
			return err
		}
		return expectNoContent[apiclientgen.RemoveProjectMemberNoContent](res)
	}}

	cmd.AddCommand(list, set, remove)
	return cmd
}

func (a *App) newWhoAmICommand() *cobra.Command {
	return &cobra.Command{Use: "whoami", Short: "Show who the server takes you to be", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		res, err := client.GetWhoAmI(cmd.Context())
		if err != nil {
			return err
		}
		who, err := expectResponse[apimodel.WhoAmI](res)
		if err != nil {
			return err
		}
		if a.output == "json" {
			return writeJSON(cmd.OutOrStdout(), who)
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "FIELD\tVALUE")
		fmt.Fprintf(tw, "USER ID\t%s\n", terminalSafe(who.UserId))
		fmt.Fprintf(tw, "KIND\t%s\n", who.Kind)
		if issuer, ok := who.Issuer.Get(); ok {
			fmt.Fprintf(tw, "ISSUER\t%s\n", terminalSafe(issuer))
		}
		return tw.Flush()
	}}
}
