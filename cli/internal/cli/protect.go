package cli

import (
	"context"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
)

// newProtectCommand and newUnprotectCommand set and clear a discobox's
// protection from archive and purge (ADR 26-12-21-993). They take arguments
// as rm does, the NAME `discobox ls` prints or an ID, and report each one
// independently through runActionMany.
func (a *App) newProtectCommand() *cobra.Command {
	return a.protectionCommand(true, &cobra.Command{
		Use:   "protect DISCOBOX...",
		Short: "Protect discoboxes from archive and purge",
		Long: `Protect discoboxes from archive and purge.

While a discobox is protected, "discobox rm" and a purge of it are refused,
whoever asks: you, a project admin, or a discobox that leads it. Only a person
clears the protection, with "discobox unprotect".

Whoever may archive a discobox may protect it: a person their own discobox, a
project admin any, and a discobox with API access a discobox it leads. An
archived discobox cannot be protected; unarchive it first.

Each argument names one of the discoboxes "discobox ls" shows: the NAME it is
listed under, its ID, or a short prefix of that ID.

` + actionManyJSONHelp,
		Example: `  discobox protect mybox
  discobox protect sbx_9qk5 sbx_2f7p`,
	})
}

func (a *App) newUnprotectCommand() *cobra.Command {
	return a.protectionCommand(false, &cobra.Command{
		Use:   "unprotect DISCOBOX...",
		Short: "Clear discoboxes' protection",
		Long: `Clear discoboxes' protection, so they can be archived and purged again.

Only a person clears a protection: you on your own discobox, or a project admin
on any. A discobox is refused, whatever it leads, so an agent cannot clear one
to archive the discobox past it.

Each argument names one of the discoboxes "discobox ls" shows: the NAME it is
listed under, its ID, or a short prefix of that ID.

` + actionManyJSONHelp,
		Example: `  discobox unprotect mybox
  discobox unprotect mybox && discobox rm mybox`,
	})
}

func (a *App) protectionCommand(protect bool, cmd *cobra.Command) *cobra.Command {
	verb, done := "protect", "protected"
	if !protect {
		verb, done = "unprotect", "unprotected"
	}
	cmd.Args = cobra.MinimumNArgs(1)
	cmd.ValidArgsFunction = a.completeSandboxes
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		// The whole listing, archived included, as rm reads it: a name the
		// listing shows must not come back as no such discobox, and the
		// server says why an archived one cannot be protected.
		sandboxes, err := a.listProjectSandboxes(cmd.Context(), client, projectID, sandboxFilter{view: apiclientgen.ListSandboxesViewSummary})
		if err != nil {
			return err
		}
		return a.runActionMany(cmd, args, "discobox", verb, done, func(arg string) (string, error) {
			sandboxID, err := a.resolveSandboxReference(cmd.Context(), client, projectID, arg, sandboxes, listedName)
			if err != nil {
				return "", err
			}
			return sandboxID, setSandboxProtected(cmd.Context(), client, projectID, sandboxID, protect)
		})
	}
	return cmd
}

// setSandboxProtected posts a protect or an unprotect, for the commands and
// the console alike.
func setSandboxProtected(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string, protect bool) error {
	if protect {
		res, err := client.ProtectSandbox(ctx, apiclientgen.ProtectSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		if err != nil {
			return err
		}
		return expectNoContent[apiclientgen.ProtectSandboxNoContent](res)
	}
	res, err := client.UnprotectSandbox(ctx, apiclientgen.UnprotectSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return err
	}
	return expectNoContent[apiclientgen.UnprotectSandboxNoContent](res)
}
