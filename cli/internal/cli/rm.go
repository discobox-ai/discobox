package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// newRemoveCommand implements `discobox rm`: the everyday counterpart to
// `admin box rm`, which stays the raw form taking IDs. Both post the same
// DELETE, which archives rather than destroys (ADR 0022 §2), and both report
// each argument independently through runActionMany.
//
// What the root command adds is the reference rule every other everyday
// command follows (resolveSandboxReference), at its widest setting: an argument
// is the NAME `discobox ls` prints, or an ID. listedName rather than configuredName because
// the name a running discobox shows is its terminal's window title, and the
// configured name it otherwise falls back to is generated — `run` has no
// --name — so matching only that would mean matching a string the listing had
// stopped printing. Every argument here is a discobox, so there is no command
// word for a free-form title to be mistaken for.
//
// A title two discoboxes share makes that argument ambiguous, and it is refused
// with both IDs rather than resolved to either: archiving is reversible, but
// archiving the wrong discobox still takes a running agent out from under
// somebody. Only that argument fails; runActionMany runs the rest.
//
// `delete` is an alias rather than the name: rm is what the shell, docker and
// kubectl all spell it, and the API's own verb still reaches the same command
// for anyone who reads it there first. `archive` is an alias too: it is the
// word for what rm does to a discobox, the one its help, its done word and
// `admin box unarchive` all use (the extra alias `trust rm` has in `revoke`).
// Purging has no root spelling — see
// `admin box purge`; destroying data now is not an everyday verb.
func (a *App) newRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm DISCOBOX...",
		Aliases: []string{"delete", "remove", "archive"},
		Short:   "Archive discoboxes",
		Long: `Archive discoboxes.

Each argument names one of the discoboxes "discobox ls" shows: the NAME it is
listed under, its ID, or a short prefix of that ID.

A NAME is a discobox's terminal title once its agent has set one, so two
discoboxes can share it. An argument that names more than one is refused, with
the IDs to choose between -- nothing is archived for it. Every argument is
acted on independently either way, so one that fails does not hide the rest.

The container and its runtime resources are removed; the discobox's workspace,
config, and secrets are kept, so "discobox admin box unarchive" brings it back
with its work intact. Archived discoboxes are purged automatically once the
retention runs out: the project's own if it set one, otherwise the server's
default -- 24h, though a development server commonly sets a far shorter one.
For each discobox it archives, rm says on stderr when it will be purged and the
command that restores it until then; stdout lists only the IDs archived.

To destroy a discobox and its data now, use "discobox admin box purge".

` + actionManyJSONHelp,
		Example: `  discobox rm mybox
  discobox rm sbx_9qk5 sbx_2f7p
  discobox rm 'Fixing the flaky test'
  discobox delete mybox
  discobox archive mybox`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, err := a.projectIDValue()
			if err != nil {
				return err
			}
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			// The whole `discobox ls --archived` listing, archived included,
			// rather than the runtime candidates the picker offers: archiving
			// is not something a discobox needs a runtime for, and a name the
			// listing still shows must not come back as no such discobox.
			// Archiving an already-archived one is the no-op it reads as.
			sandboxes, err := a.listProjectSandboxes(cmd.Context(), client, projectID, sandboxFilter{view: apiclientgen.ListSandboxesViewSummary})
			if err != nil {
				return err
			}
			var notes []string
			err = a.runActionMany(cmd, args, "discobox", "archive", "archived", func(arg string) (string, error) {
				// listedName: every argument here is a discobox, so the NAME
				// `discobox ls` prints can be typed back. Two discoboxes under
				// one window title make that argument ambiguous, and it is
				// refused rather than guessed at.
				sandboxID, err := a.resolveSandboxReference(cmd.Context(), client, projectID, arg, sandboxes, listedName)
				if err != nil {
					return "", err
				}
				note, err := archiveSandbox(cmd.Context(), client, projectID, sandboxID)
				if err != nil {
					return "", err
				}
				notes = append(notes, note)
				return sandboxID, nil
			})
			printArchiveNotes(cmd, notes)
			return err
		},
	}
}

// archiveSandbox archives one discobox and returns what to tell the person who
// asked: when its project's archive retention purges it, and the command that
// restores it until then (#1549). Archiving is safe only because it can be
// taken back, and only for as long as that retention, which the person may
// never have set or seen; the command that takes it back lives under admin.
// Both `rm` spellings say it, so neither leaves the way back to the help text.
//
// The server answers with the retention resolved as the reconciler applies it
// and the purge time, so this never computes either from settings it may not
// see.
func archiveSandbox(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (string, error) {
	archive, err := deleteSandbox(ctx, client, projectID, sandboxID)
	if err != nil {
		return "", err
	}
	kept, ok := archiveKept(archive)
	if !ok {
		return sandboxID + " " + kept, nil
	}
	return fmt.Sprintf("%s is %s; until then %q restores it", sandboxID, kept, "discobox admin box unarchive "+sandboxID), nil
}

// deleteSandbox posts the archive and returns the server's answer to it, for
// archiveSandbox and the console's archive alike.
func deleteSandbox(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (apimodel.SandboxArchive, error) {
	res, err := client.DeleteSandbox(ctx, apiclientgen.DeleteSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return apimodel.SandboxArchive{}, err
	}
	archive, err := expectResponse[apimodel.SandboxArchive](res)
	if err != nil {
		return apimodel.SandboxArchive{}, err
	}
	return *archive, nil
}

// archiveKept says how long an archive answer keeps its discobox, and whether
// it can be restored at all: one already being purged has no purge time, since
// the archive took nothing back and nothing restores it.
//
// The purge time is an absolute local time, not formatTime's relative one: the
// retention beside it already says how long, and the instant is what a person
// plans against.
func archiveKept(archive apimodel.SandboxArchive) (string, bool) {
	purgeAt, ok := archive.PurgeAt.Get()
	if !ok {
		return "was already being purged; it cannot be unarchived", false
	}
	return fmt.Sprintf("kept until %s (archive retention %s) and then purged",
		purgeAt.Local().Format("2006-01-02 15:04 MST"), formatSeconds(archive.ArchiveRetentionSeconds)), true
}

// printArchiveNotes writes archiveSandbox's notes to stderr, after every
// result: stdout stays what scripts read, and the person reads the notes
// beneath what they describe.
func printArchiveNotes(cmd *cobra.Command, notes []string) {
	for _, note := range notes {
		fmt.Fprintln(cmd.ErrOrStderr(), note)
	}
}
