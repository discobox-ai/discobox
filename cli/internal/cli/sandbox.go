package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/requestprogress"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/sandboxgit"
)

type sandboxCreateOptions struct {
	// cpuVCPUs and memory are --cpu-vcpus and --memory: the discobox's size.
	cpuVCPUs             float64
	memory               byteSizeFlag
	name                 string
	description          string
	poolID               string
	harnessName          string
	model                string
	modelServiceTier     string
	modelReasoningLevel  string
	prompt               []string
	env                  []string
	secret               []string
	bind                 []string
	delegate             []string
	discoboxAPI          bool
	protect              bool
	sourceURL            string
	sourceRef            string
	sourceRefType        string
	sourceDirectory      string
	workingDirectory     string
	sourceCodeReferences string
	userName             string
	userUID              int64
	userGroups           []string
	// userUIDSet records whether the flag was given at all. 0 is a
	// meaningful uid/gid (root), so "was it set" cannot be inferred from the
	// value: gating on `> 0` silently drops an explicit `--user-uid 0` and
	// makes it indistinguishable from omitting the flag.
	userUIDSet    bool
	homeDirectory string
	gitUserName   string
	gitUserEmail  string
	skillDirs     []string
	userSkills    bool
	// noProjectSkills is --no-project-skills, and projectSkills what it
	// leaves out: the project's skills sources, read before the body is
	// built (ADR 26-10-14-894 §2).
	noProjectSkills bool
	projectSkills   []sandboxcreate.SkillsRepository
	// runGit runs a skills repository's lookup that must ask
	// (sandboxcreate.AddSkillsSources); with nil, git's own prompt is off.
	runGit      func(context.Context, *exec.Cmd) error
	wait        bool
	waitTimeout time.Duration
}

type sandboxUpdateOptions struct {
	harness     string
	name        string
	egress      egressFlags
	discoboxAPI bool
}

func (a *App) newSandboxCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "box",
		Aliases: []string{"boxes"},
		Short:   "Manage discoboxes",
	}
	cmd.AddCommand(a.newSandboxListCommand())
	cmd.AddCommand(a.newSandboxGetCommand())
	cmd.AddCommand(a.newSandboxCreateCommand())
	cmd.AddCommand(a.newSandboxUpdateCommand())
	cmd.AddCommand(a.newSandboxDeleteCommand())
	cmd.AddCommand(a.newSandboxUnarchiveCommand())
	cmd.AddCommand(a.newSandboxPurgeCommand())
	cmd.AddCommand(a.newSandboxStartCommand())
	cmd.AddCommand(a.newSandboxStopCommand())
	cmd.AddCommand(a.newSandboxRestartCommand())
	cmd.AddCommand(a.newSandboxPauseCommand())
	// The name pause shipped under, kept working and not taught (ADR
	// 26-10-20-317 §2).
	cmd.AddCommand(hiddenSpelling("suspend", a.newSandboxPauseCommand()))
	cmd.AddCommand(a.newSandboxRepairCommand())
	cmd.AddCommand(a.newSandboxReprovisionCommand())
	cmd.AddCommand(a.newSandboxUpgradeCommand())
	cmd.AddCommand(a.newSandboxResourcesCommand())
	cmd.AddCommand(a.newSandboxExportCommand())
	cmd.AddCommand(a.newSandboxImportCommand())
	cmd.AddCommand(a.newSandboxTransferCommand())
	return cmd
}

func (a *App) newSandboxListCommand() *cobra.Command {
	var snapshotBuilds bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List discoboxes",
		Long: `List the project's discoboxes.

With --snapshot-builds, also list each pool's running snapshot builds: the
boxes a pool provisions for no discobox, so that a new discobox of the same
plan starts from one. Each shows its pool, its key, whether it is queued or
building, the box it runs in and what it is provisioning. Read a build's logs
with "discobox admin pool snapshot logs". A pool that does not answer is named
on stderr, and the builds of the others are still listed.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := a.projectIDValue()
			if err != nil {
				return err
			}
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			bodyRes, err := client.ListSandboxes(cmd.Context(), apiclientgen.ListSandboxesParams{ProjectId: projectID})
			if err != nil {
				return err
			}
			body, err := expectResponse[apimodel.ListSandboxesBody](bodyRes)
			if err != nil {
				return err
			}
			if !snapshotBuilds || a.quiet {
				return a.writeSandboxes(cmd, body.GetSandboxes(), nil)
			}
			builds, unanswered, err := a.listSnapshotBuilds(cmd.Context(), client, projectID)
			if err != nil {
				return err
			}
			// Named after whatever is listed, which they are missing from.
			defer func() {
				for _, missing := range unanswered {
					fmt.Fprintf(cmd.ErrOrStderr(), "The snapshot builds of pool %s could not be read: %s\n", terminalSafe(missing.pool), terminalSafe(missing.err.Error()))
				}
			}()
			if a.output == "json" {
				sandboxes := sortedByRecency(body.GetSandboxes(), func(sandbox apimodel.Sandbox) time.Time { return sandbox.CreatedAt })
				return writeTerminalSafeJSON(cmd.OutOrStdout(), map[string]any{"sandboxes": sandboxes, "snapshotBuilds": builds})
			}
			if err := a.writeSandboxes(cmd, body.GetSandboxes(), nil); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout())
			if len(builds) == 0 {
				none := "No snapshot builds under way."
				if len(unanswered) > 0 {
					none = "No snapshot builds under way on the pools that answered."
				}
				fmt.Fprintln(cmd.OutOrStdout(), none)
				return nil
			}
			return writeSnapshotBuilds(cmd.OutOrStdout(), builds, time.Now())
		},
	}
	a.addQuietFlag(cmd)
	cmd.Flags().BoolVar(&snapshotBuilds, "snapshot-builds", false, "Also list each pool's running snapshot builds")
	return cmd
}

func (a *App) newSandboxGetCommand() *cobra.Command {
	return &cobra.Command{
		Use:               "get DISCOBOX",
		Short:             "Show a discobox",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			sandboxRes, err := client.GetSandbox(cmd.Context(), apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			if err := a.writeSandbox(cmd, sandbox); err != nil || a.output == "json" {
				return err
			}
			// What the snapshot it started from provisions, as its pool
			// lists it (ADR 26-11-17-316 §7). A pool this caller cannot
			// read, or that does not list it, leaves the key alone above.
			if plan, ok := a.startedFromPlan(cmd.Context(), client, projectID, *sandbox); ok {
				fmt.Fprintln(cmd.OutOrStdout())
				fmt.Fprintln(cmd.OutOrStdout(), terminalSafe(plan))
			}
			return nil
		},
	}
}

func (a *App) newSandboxCreateCommand() *cobra.Command {
	var opts sandboxCreateOptions
	var egressOpts egressFlags
	cmd := &cobra.Command{
		Use:   "create [--name NAME]",
		Short: "Create a discobox",
		Long: `Create a discobox.

--egress-allow, --egress-deny-by-default and --egress-passthrough set the
discobox's own egress level.

` + egressHelp,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := a.projectIDValue()
			if err != nil {
				return err
			}
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			if opts.poolID != "" {
				opts.poolID, err = a.resolvePoolID(cmd.Context(), client, projectID, opts.poolID)
				if err != nil {
					return err
				}
			}
			opts.userUIDSet = cmd.Flags().Changed("user-uid")
			if !opts.noProjectSkills {
				if opts.projectSkills, err = projectSkills(cmd.Context(), client, projectID); err != nil {
					return err
				}
			}
			// No window or status line holds the terminal here, so a skills
			// repository git cannot look up without asking asks on it as git
			// always has, whatever stderr is: unlike run's, this handoff has no
			// status line to pause, so it does not wait on canAskInline. An
			// operation that asks nothing has no handoff.
			if !sandboxgit.Noninteractive(cmd.Context()) {
				opts.runGit = inlineGitHandoff(cmd, nil)
			}
			body, err := createSandboxBody(cmd.Context(), opts, func(warning string) {
				fmt.Fprintln(cmd.ErrOrStderr(), warningLine(warning))
			})
			if err != nil {
				return err
			}
			if err := sandboxcreate.NameBindingVariables(cmd.Context(), client, projectID, body.Bindings); err != nil {
				return err
			}
			if level, ok, err := egressOpts.create(cmd); err != nil {
				return err
			} else if ok {
				body.Config.Value.SetEgress(apiclientgen.NewOptEgressPolicy(level))
			}
			sandboxRes, err := client.CreateSandbox(cmd.Context(), body, apiclientgen.CreateSandboxParams{ProjectId: projectID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			// Where each value stored as a secret of its own is sent, so an @
			// read as a host is seen rather than discovered (cli/REVIEW.md);
			// said only now, since a create that failed stored nothing.
			for _, secret := range body.Config.Value.Secrets {
				fmt.Fprintln(cmd.ErrOrStderr(), terminalSafe(sandboxcreate.InlineSecretLine(secret)))
			}
			if opts.wait {
				// What the create left out is said before the wait, and not
				// again with the box it waited for.
				said := sandbox.Warnings
				writeWarnings(cmd, said)
				sandbox, err = a.waitForSandbox(cmd, client, projectID, sandbox.ID, opts.waitTimeout)
				if err != nil {
					return err
				}
				sandbox.Warnings = slices.DeleteFunc(slices.Clone(sandbox.Warnings), func(w string) bool { return slices.Contains(said, w) })
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
	addCreateFlags(cmd, &opts)
	addEgressFlags(cmd.Flags(), &egressOpts, "the discobox")
	_ = cmd.RegisterFlagCompletionFunc("pool", a.completePools)
	_ = cmd.RegisterFlagCompletionFunc("harness", a.completeHarnessConfigNames)
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

func (a *App) newSandboxUpdateCommand() *cobra.Command {
	var opts sandboxUpdateOptions
	cmd := &cobra.Command{
		Use:   "update DISCOBOX",
		Short: "Update a discobox",
		Long: `Update a discobox.

--harness selects a harness by slug, name or ID. Stop the discobox
first; the update leaves it stopped. The new harness provisions on its next start.
Conversation state is not transferred between harnesses.

--egress-allow, --egress-deny-by-default and --egress-passthrough set the
discobox's own egress level, which it converges onto while running. Run from a
discobox, an update may change only --egress-passthrough of a discobox it
created, and only to hosts its own passthrough covers.

--discobox-api lets the discobox call the discobox API through its pool, in the
sandbox role, acting only on the discoboxes it leads; --discobox-api=false
takes that away. It is a person's to change.

` + egressHelp,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			change, err := sandboxChangeFromFlags(cmd, opts)
			if err != nil {
				return err
			}
			body, err := change.body(storedEgress(cmd.Context(), client, projectID, sandboxID))
			if err != nil {
				return err
			}
			sandboxRes, err := client.UpdateSandbox(cmd.Context(), body, apiclientgen.UpdateSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
	addUpdateFlags(cmd, &opts)
	_ = cmd.RegisterFlagCompletionFunc("harness", a.completeHarnessConfigNames)
	return cmd
}

func (a *App) newSandboxDeleteCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm DISCOBOX_ID...",
		Aliases: []string{"delete", "remove", "archive"},
		Short:   "Archive a discobox",
		Long: `Archive discoboxes.

The container and its runtime resources are removed; the discobox's workspace,
config, and secrets are kept, so "discobox admin box unarchive" brings it back
with its work intact. Archived discoboxes are purged automatically once the
retention runs out: the project's own if it set one, otherwise the server's
default -- 24h, though a development server commonly sets a far shorter one.
See "discobox admin project update --archive-retention". For each discobox it
archives, this says on stderr when it will be purged and the command that
restores it until then; stdout lists only the IDs archived.

This takes discobox IDs. "discobox rm" is the same archive named the way you
read it off "discobox ls", by name as well as by ID.

To destroy a discobox and its data now, use "discobox admin box purge".

` + actionManyJSONHelp,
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
			var notes []string
			err = a.runActionMany(cmd, args, "discobox", "archive", "archived", func(arg string) (string, error) {
				sandboxID, err := a.resolveSandboxID(cmd.Context(), client, projectID, arg)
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

func (a *App) newSandboxUnarchiveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "unarchive DISCOBOX_ID...",
		Short: "Restore an archived discobox",
		Long: `Restore archived discoboxes.

The container is recreated against the data that was kept and left stopped; it
starts on first use, the same as any other stopped discobox.

` + actionManyJSONHelp,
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
			return a.runActionMany(cmd, args, "discobox", "unarchive", "unarchived", func(arg string) (string, error) {
				sandboxID, err := a.resolveSandboxID(cmd.Context(), client, projectID, arg)
				if err != nil {
					return "", err
				}
				res, err := client.UnarchiveSandbox(cmd.Context(), apiclientgen.UnarchiveSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
				if err != nil {
					return "", err
				}
				if err := expectNoContent[apiclientgen.UnarchiveSandboxAccepted](res); err != nil {
					return "", err
				}
				return sandboxID, nil
			})
		},
	}
}

func (a *App) newSandboxPurgeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "purge DISCOBOX_ID...",
		Short: "Destroy a discobox and its data",
		Long: `Destroy discoboxes and their data.

This is not recoverable: the workspace, config, and secrets are removed from
the pool host along with the container, and so is the egress audit its pool
recorded for it, so "discobox admin audit" no longer shows its traffic. Unlike
the other lifecycle commands it waits for the pool agent to confirm the
removal, so when it returns the data is actually gone.

To keep the data, use "discobox rm", which archives instead.

` + actionManyJSONHelp,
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
			return a.runActionMany(cmd, args, "discobox", "purge", "purged", func(arg string) (string, error) {
				sandboxID, err := a.resolveSandboxID(cmd.Context(), client, projectID, arg)
				if err != nil {
					return "", err
				}
				res, err := client.PurgeSandbox(cmd.Context(), apiclientgen.PurgeSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
				if err != nil {
					return "", err
				}
				if err := expectNoContent[apiclientgen.PurgeSandboxNoContent](res); err != nil {
					return "", err
				}
				return sandboxID, nil
			})
		},
	}
}

func (a *App) newSandboxStartCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:               "start DISCOBOX",
		Short:             "Start a discobox",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			body := &apimodel.StartSandboxBody{}
			if force {
				body.SetForce(apiclientgen.NewOptBool(true))
			}
			status := newStatusLine(cmd.ErrOrStderr(), a.color)
			defer status.clear()
			sandboxRes, err := client.StartSandbox(requestprogress.Observe(cmd.Context(), status.set), body, apiclientgen.StartSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Force start if supported")
	return cmd
}

func (a *App) newSandboxStopCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:               "stop DISCOBOX",
		Short:             "Stop a discobox",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			body := &apimodel.StopSandboxBody{}
			if force {
				body.SetForce(apiclientgen.NewOptBool(true))
			}
			sandboxRes, err := client.StopSandbox(cmd.Context(), body, apiclientgen.StopSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Force stop if supported")
	return cmd
}

// newSandboxPauseCommand freezes a running discobox whole (ADR 26-10-16-420
// §3), the raw form of `discobox pause` (ADR 26-10-20-317 §2). It posts the
// API's suspend. `discobox start`, or any use, thaws it.
func (a *App) newSandboxPauseCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "pause DISCOBOX",
		Short: "Pause a discobox, keeping its memory",
		Long: `Pause a running discobox: freeze everything in it, its memory kept, until it
is started again or used, which resumes it where it left off. A pool that
cannot freeze it refuses, and the discobox keeps running. Like a stop, a pause
cancels the wake its agent asked for.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			sandboxRes, err := client.SuspendSandbox(cmd.Context(), &apimodel.SuspendSandboxBody{}, apiclientgen.SuspendSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
}

func (a *App) newSandboxRestartCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:               "restart DISCOBOX",
		Short:             "Restart a discobox",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			body := &apimodel.RestartSandboxBody{}
			if force {
				body.SetForce(apiclientgen.NewOptBool(true))
			}
			sandboxRes, err := client.RestartSandbox(cmd.Context(), body, apiclientgen.RestartSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Force restart if supported")
	return cmd
}

func (a *App) newSandboxRepairCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "repair DISCOBOX",
		Short: "Repair a discobox by rebuilding it on the current image",
		Long: `Repair a discobox by rebuilding it in place.

The container and its disposable runtime state are torn down, the container is
recreated against the workspace data that was kept, and the discobox is started
- archive, unarchive, and start as one operation. Use this to recover a
discobox stuck in an error state; the workspace and its uncommitted changes
survive.

The rebuild always lands on the image its harness config resolves to now, so a
repair is an upgrade as well: the teardown has already discarded everything a
re-pin costs, and a stale image is itself a way for a discobox to be wedged.

A discobox still owed its source — its create never delivered it — is rebuilt
but not started: it is left waiting for its source. From where it was created,
"discobox start" or attaching to it delivers the source and starts it, and
"discobox push" only delivers the source.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			status := newStatusLine(cmd.ErrOrStderr(), a.color)
			defer status.clear()
			sandboxRes, err := client.RepairSandbox(requestprogress.Observe(cmd.Context(), status.set), apiclientgen.RepairSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
}

func (a *App) newSandboxUpgradeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "upgrade DISCOBOX",
		Short: "Upgrade a discobox to its harness config's current image",
		Long: "Rebuild the discobox on the image its harness config resolves to now.\n\n" +
			"The discobox keeps its ID, its workspace and sources, its caches, and its\n" +
			"secrets. Anything written elsewhere in the container's filesystem — packages\n" +
			"installed by hand, files outside the workspace — is lost, and the running\n" +
			"harness process is stopped.\n\n" +
			"A *stopped* discobox usually does not need this: a new harness image rebuilds\n" +
			"it where it rests, so its next start is already on the image. This is what\n" +
			"moves a running one, and any discobox in a project set to \"manual\" with\n" +
			"\"discobox admin project update --sandbox-upgrade-policy\".",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			sandboxRes, err := client.UpgradeSandbox(cmd.Context(), &apimodel.UpgradeSandboxBody{}, apiclientgen.UpgradeSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandbox(cmd, sandbox)
		},
	}
}

func addCreateFlags(cmd *cobra.Command, opts *sandboxCreateOptions) {
	cmd.Flags().StringVar(&opts.name, "name", "", "Discobox name")
	cmd.Flags().StringVar(&opts.description, "description", "", "Discobox description")
	cmd.Flags().StringVar(&opts.poolID, "pool", "", "Pool to schedule the discobox into")
	cmd.Flags().StringVar(&opts.harnessName, "harness", "", "Harness to run, by slug (e.g. codex), name, or ID; defaults to the project default")
	cmd.Flags().StringVar(&opts.model, "model", "", "Model the harness should use")
	cmd.Flags().StringVar(&opts.modelServiceTier, "model-service-tier", "", "Model service tier the harness should use")
	cmd.Flags().StringVar(&opts.modelReasoningLevel, "model-reasoning-level", "", "Model reasoning level the harness should use")
	cmd.Flags().StringArrayVar(&opts.prompt, "prompt", nil, "Prompt argument the harness should run; repeat to pass multiple argv tokens, preserving the caller's exact tokens")
	cmd.Flags().StringArrayVarP(&opts.env, "env", "e", nil, "Environment variable as KEY=VALUE or KEY from the local environment; repeat for multiple variables. A KEY whose name contains KEY, TOKEN, PASS, or SECRET is treated as a secret; use KEY!=VALUE to force it to be a plain environment variable")
	cmd.Flags().StringArrayVar(&opts.bind, "bind", nil, "Bind a project secret to the new discobox, as SECRET[:VAR][@ROUTE,...]: the variable it receives the sentinel in (default the secret's name upper-snaked), and routes that narrow where it may be sent; repeat for more. A discobox creating one binds only what it may delegate")
	cmd.Flags().StringArrayVar(&opts.delegate, "delegate", nil, "Let the new discobox give a project secret to the discoboxes it leads, as SECRET[@ROUTE,...]; repeat for more. A person's to give")
	cmd.Flags().BoolVar(&opts.discoboxAPI, "discobox-api", false, "Let the new discobox call the discobox API through its pool, acting only on the discoboxes it leads. A discobox creating one may set it only when it has it itself")
	cmd.Flags().BoolVar(&opts.protect, "protect", false, "Create the discobox protected: archiving and purging it are refused, whoever asks, until a person runs \"discobox unprotect\"")
	cmd.Flags().StringArrayVarP(&opts.secret, "secret", "s", nil, "A secret to store and bind as KEY: KEY reads $KEY from this shell, KEY=@FILE reads a file, KEY=VALUE takes the value itself (it then sits in shell history and the process list); add @HOST to send it to HOST alone, else it is sent anywhere. A value or path holding an @ ends with one. Repeat for more. A stored secret is bound with --bind")
	cmd.Flags().StringVar(&opts.sourceURL, "source-url", "", "Source repository or archive URL")
	cmd.Flags().StringVar(&opts.sourceRef, "source-ref", "", "Source branch, tag, or commit")
	cmd.Flags().StringVar(&opts.sourceRefType, "source-ref-type", "", "Source ref type, such as branch, tag, or commit")
	cmd.Flags().StringVar(&opts.sourceDirectory, "source-directory", "", "Directory where the main source should be placed inside the discobox")
	cmd.Flags().StringVar(&opts.workingDirectory, "working-directory", "", "Working directory inside the discobox")
	cmd.Flags().StringVar(&opts.sourceCodeReferences, "source-code-references", "", "Additional source code references JSON or @path")
	cmd.Flags().StringVar(&opts.userName, "user-name", "", "Username to use inside the discobox")
	cmd.Flags().Int64Var(&opts.userUID, "user-uid", 0, "UID to use inside the discobox: 0 (root), or 1000-60000 on Linux and 501-60000 on macOS; required with --user-name or --home-directory")
	cmd.Flags().StringSliceVar(&opts.userGroups, "user-group", nil, "Groups for the discobox user, each a name or a numeric GID. The first is the primary group and the rest are supplementary; omit to use the image's own groups")
	cmd.Flags().StringVar(&opts.homeDirectory, "home-directory", "", "User home directory to use inside the discobox")
	cmd.Flags().StringVar(&opts.gitUserName, "git-user-name", "", "Value for git's user.name inside the discobox. Unlike \"discobox run\", this command infers nothing from the local environment")
	cmd.Flags().StringVar(&opts.gitUserEmail, "git-user-email", "", "Value for git's user.email inside the discobox")
	cmd.Flags().StringArrayVar(&opts.skillDirs, "skills", nil, "Skills to install in the discobox: a directory, whose subdirectories holding a SKILL.md are each copied in as a skill, or a repository, URL or GitHub OWNER/REPO, then [@REF][//PATH], checked out under ~/.discobox/skill-sources with each skill in PATH linked in, so an edit can be pushed back; repeat for more than one. A later directory wins on a skill of the same name, and every one wins over --user-skills, but a linked skill wins over a copied one")
	cmd.Flags().BoolVar(&opts.noProjectSkills, "no-project-skills", false, "Leave the project's skills repositories (discobox admin skills) out of this discobox. Otherwise they are added ahead of any --skills, which win on a skill of the same name")
	cmd.Flags().BoolVar(&opts.userSkills, "user-skills", false, "Install your own skills from ~/.claude/skills and ~/.agents/skills in the discobox, before any --skills")
	addSizeFlags(cmd.Flags(), &opts.cpuVCPUs, &opts.memory)
	cmd.Flags().BoolVar(&opts.wait, "wait", false, "Wait for discobox to reach running or fail")
	cmd.Flags().DurationVar(&opts.waitTimeout, "wait-timeout", 2*time.Minute, "Maximum time to wait")
}

func addUpdateFlags(cmd *cobra.Command, opts *sandboxUpdateOptions) {
	cmd.Flags().StringVarP(&opts.harness, "harness", "H", "", "Harness `HARNESS` (slug, name or ID); requires a stopped discobox")
	cmd.Flags().StringVar(&opts.name, "name", "", "Discobox name")
	cmd.Flags().BoolVar(&opts.discoboxAPI, "discobox-api", false, "Let the discobox call the discobox API through its pool, acting only on the discoboxes it leads; --discobox-api=false takes it away")
	addEgressUpdateFlags(cmd, &opts.egress, "the discobox")
}

func createSandboxBody(ctx context.Context, opts sandboxCreateOptions, warn func(string)) (*apimodel.CreateSandboxBody, error) {
	body := &apimodel.CreateSandboxBody{Config: apiclientgen.NewOptSandboxCreateConfig(apimodel.SandboxCreateConfig{})}
	config := &body.Config.Value
	// With no --name, the server draws the handle.
	config.SetName(optString(opts.name))
	config.SetDescription(optString(opts.description))
	body.SetPoolId(optString(opts.poolID))
	body.SetHarnessName(optString(opts.harnessName))
	config.SetModel(optString(opts.model))
	config.SetModelServiceTier(optString(opts.modelServiceTier))
	config.SetModelReasoningLevel(optString(opts.modelReasoningLevel))
	if len(opts.prompt) > 0 {
		config.SetPrompt(append([]string(nil), opts.prompt...))
	}
	env, secrets, err := sandboxcreate.EnvAndSecretsFromOptions(opts.env, opts.secret)
	if err != nil {
		return nil, err
	}
	if len(env) > 0 {
		config.SetEnv(apiclientgen.NewOptSandboxCreateConfigEnv(apiclientgen.SandboxCreateConfigEnv(env)))
	}
	if len(secrets) > 0 {
		config.SetSecrets(secrets)
	}
	bindings, err := sandboxcreate.ParseBindings(opts.bind, opts.delegate)
	if err != nil {
		return nil, err
	}
	body.Bindings = bindings
	if opts.discoboxAPI {
		body.SetDiscoboxApi(apiclientgen.NewOptBool(true))
	}
	if opts.protect {
		body.SetProtected(apiclientgen.NewOptBool(true))
	}
	sandboxcreate.SetCreateSandboxSize(config, opts.cpuVCPUs, opts.memory.bytes)
	source, err := gitSourceFromCreateOptions(opts)
	if err != nil {
		return nil, err
	}
	if source != nil {
		config.SetSource(apiclientgen.NewOptGitSource(*source))
	}
	sourceCodeReferences, err := sourceCodeReferences(opts.sourceCodeReferences)
	if err != nil {
		return nil, err
	}
	if sourceCodeReferences != nil {
		config.SetSourceCodeReferences(apiclientgen.NewOptSandboxCreateConfigSourceCodeReferences(sourceCodeReferences))
	}
	if user, ok := sandboxUserFromCreateOptions(opts); ok {
		config.SetUser(apiclientgen.NewOptSandboxUser(user))
	}
	if git, ok := sandboxGitFromCreateOptions(opts); ok {
		config.SetGit(apiclientgen.NewOptSandboxGitIdentity(git))
	}
	skillsArgs, err := sandboxcreate.SplitSkills(opts.skillDirs)
	if err != nil {
		return nil, err
	}
	skills, err := sandboxcreate.ReadSkills(skillsArgs.Directories, opts.userSkills, warn)
	if err != nil {
		return nil, err
	}
	sandboxcreate.SetCreateSandboxSkills(config, skills)
	repos := append(slices.Clone(opts.projectSkills), skillsArgs.Repositories...)
	if err := sandboxcreate.AddSkillsSources(ctx, config, repos, opts.runGit); err != nil {
		return nil, err
	}
	return body, nil
}

// sandboxGitFromCreateOptions builds the git authorship from explicit flags
// only. This command is the flag-driven path, so unlike `discobox run` it reads
// nothing from the local git config: what it creates is what was asked for.
func sandboxGitFromCreateOptions(opts sandboxCreateOptions) (apimodel.SandboxGitIdentity, bool) {
	git := apimodel.SandboxGitIdentity{}
	git.SetUserName(optString(opts.gitUserName))
	git.SetUserEmail(optString(opts.gitUserEmail))
	return git, git.UserName.Set || git.UserEmail.Set
}

func sandboxUserFromCreateOptions(opts sandboxCreateOptions) (apimodel.SandboxUser, bool) {
	user := apimodel.SandboxUser{}
	user.SetName(optString(opts.userName))
	user.SetHomeDirectory(optString(opts.homeDirectory))
	if opts.userUIDSet {
		user.SetUID(apiclientgen.NewOptInt64(opts.userUID))
	}
	applySandboxUserGroups(&user, opts.userGroups)
	return user, user.Name.Set || user.HomeDirectory.Set || user.UID.Set || user.Gid.Set ||
		user.GroupName.Set || len(user.AdditionalGroups) > 0
}

// applySandboxUserGroups splits --user-group into the primary group and the
// supplementary ones, the same shape `exec create --gid` takes. Entries may be
// names or numeric GIDs; both resolve inside the sandbox (ADR 0025 §3).
func applySandboxUserGroups(user *apimodel.SandboxUser, values []string) {
	groups := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			groups = append(groups, value)
		}
	}
	if len(groups) == 0 {
		return
	}
	if parsed, ok := parseOptionalUserID(groups[0]); ok {
		user.SetGid(apiclientgen.NewOptInt64(parsed))
	} else {
		user.SetGroupName(apiclientgen.NewOptString(groups[0]))
	}
	if len(groups) > 1 {
		user.SetAdditionalGroups(append([]string(nil), groups[1:]...))
	}
}

func gitSourceFromCreateOptions(opts sandboxCreateOptions) (*apimodel.GitSource, error) {
	if opts.sourceURL == "" && opts.sourceRef == "" && opts.sourceRefType == "" && opts.sourceDirectory == "" && opts.workingDirectory == "" {
		return nil, nil
	}
	source := &apimodel.GitSource{Kind: apiclientgen.GitSourceKindGit}
	if opts.sourceURL != "" {
		u, err := url.Parse(opts.sourceURL)
		if err != nil {
			return nil, err
		}
		source.SetURL(apiclientgen.NewOptURI(*u))
	}
	if opts.sourceRef != "" || opts.sourceRefType != "" {
		checkout := apimodel.GitSourceCheckout{}
		if opts.sourceRefType == "commit" {
			checkout.SetCommit(optString(opts.sourceRef))
		} else {
			checkout.SetRefName(optString(opts.sourceRef))
		}
		checkout.SetRefType(optString(opts.sourceRefType))
		source.SetCheckout(apiclientgen.NewOptGitSourceCheckout(checkout))
	}
	if opts.sourceDirectory != "" || opts.workingDirectory != "" {
		destination := apimodel.GitSourceDestination{}
		destination.SetDirectory(optString(opts.sourceDirectory))
		destination.SetWorkingDirectory(optString(opts.workingDirectory))
		source.SetDestination(apiclientgen.NewOptGitSourceDestination(destination))
	}
	return source, nil
}

// sandboxChange is what an update of a discobox changes, a nil part keeping
// what is stored. `admin box update`'s flags and the console's settings form
// both say what they change as one, and body is the one place it becomes the
// request.
type sandboxChange struct {
	name *string
	// harness is a selector, a slug, name or ID, as --harness takes it;
	// harnessConfigID is one harness config's ID exactly, as the console
	// knows it. The server takes at most one.
	harness         *string
	harnessConfigID *string
	egress          egressChange
	discoboxAPI     *bool
}

func sandboxChangeFromFlags(cmd *cobra.Command, opts sandboxUpdateOptions) (sandboxChange, error) {
	var change sandboxChange
	if cmd.Flags().Changed("name") {
		change.name = &opts.name
	}
	if cmd.Flags().Changed("harness") {
		if strings.TrimSpace(opts.harness) == "" {
			return sandboxChange{}, fmt.Errorf("--harness requires a slug, name or ID")
		}
		change.harness = &opts.harness
	}
	egress, err := opts.egress.change(cmd)
	if err != nil {
		return sandboxChange{}, err
	}
	change.egress = egress
	if cmd.Flags().Changed("discobox-api") {
		change.discoboxAPI = &opts.discoboxAPI
	}
	return change, nil
}

// body is the update request. current reads the discobox's own egress level
// as stored, for the parts of it the change leaves out (egressChange.level).
func (c sandboxChange) body(current func() (apimodel.EgressPolicy, error)) (*apimodel.UpdateSandboxBody, error) {
	body := &apimodel.UpdateSandboxBody{}
	config := apimodel.SandboxUpdateConfig{}
	configSet := false
	if c.name != nil {
		config.Name, configSet = apiclientgen.NewOptString(*c.name), true
	}
	if c.harness != nil {
		config.Harness, configSet = apiclientgen.NewOptString(*c.harness), true
	}
	if c.harnessConfigID != nil {
		config.HarnessConfigId, configSet = apiclientgen.NewOptString(*c.harnessConfigID), true
	}
	if c.egress.any() {
		level, err := c.egress.level(current)
		if err != nil {
			return nil, err
		}
		config.SetEgress(apiclientgen.NewOptEgressPolicy(level))
		configSet = true
	}
	if configSet {
		body.SetConfig(apiclientgen.NewOptSandboxUpdateConfig(config))
	}
	if c.discoboxAPI != nil {
		body.SetDiscoboxApi(apiclientgen.NewOptBool(*c.discoboxAPI))
	}
	return body, nil
}

// storedEgress reads a discobox's own egress level, for an update that keeps
// the parts of it it does not name.
func storedEgress(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) func() (apimodel.EgressPolicy, error) {
	return func() (apimodel.EgressPolicy, error) {
		sandbox, err := getSandbox(ctx, client, projectID, sandboxID)
		if err != nil {
			return apimodel.EgressPolicy{}, err
		}
		return sandbox.Egress.Value, nil
	}
}

func (a *App) waitForSandbox(cmd *cobra.Command, client *apiclientgen.Client, projectID string, sandboxID string, timeout time.Duration) (*apimodel.Sandbox, error) {
	return a.waitForSandboxCtx(cmd.Context(), client, projectID, sandboxID, timeout)
}

func (a *App) waitForSandboxCtx(ctx context.Context, client *apiclientgen.Client, projectID string, sandboxID string, timeout time.Duration) (*apimodel.Sandbox, error) {
	if timeout > 0 {
		var cancel func()
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		sandboxRes, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		if err != nil {
			return nil, err
		}
		sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
		if err != nil {
			return nil, err
		}
		// displayState is the single vocabulary the server exposes for this
		// (ADR 0017 §7); reading raw state plus generations here would be
		// re-deriving what it already computed.
		switch sandbox.Runtime.DisplayState.Or("") {
		case "running":
			return sandbox, nil
		case "error":
			return sandbox, fmt.Errorf("discobox failed: %s", sandboxFailureReason(sandbox))
		}
		select {
		case <-ctx.Done():
			return sandbox, ctx.Err()
		case <-ticker.C:
		}
	}
}

// sandboxFailureReason reports why a sandbox failed, preferring the message the
// server recorded on it. The state alone is tautological ("it failed because it
// failed"), so it is only the fallback when no message is set.
//
// A failure the server classified as an image the pool cannot obtain also says
// what to do about it, because the message alone reads like something a retry
// might get past and it is not.
//
// A failure that is an automatic repair's own says that too, with the failure
// the repair was answering and the command that tries again: there is one
// automatic repair per failure (ADR 26-10-12-711 §4), so nothing else will.
//
// A box whose provisioning failed may have no message of its own: the agent's
// report is what says so, and its error is the reason then. Either was written
// in the discobox, the provisioning's stderr among it, so the reason is escaped
// for the terminal it is printed to.
func sandboxFailureReason(sandbox *apimodel.Sandbox) string {
	message := sandbox.Runtime.ErrorMessage.Or("")
	if strings.TrimSpace(message) == "" {
		message = sandboxcreate.ProvisionFailure(sandbox.Runtime)
	}
	if strings.TrimSpace(message) == "" {
		return fmt.Sprintf("state=%s", sandbox.Runtime.State) + failedAutomaticRepairHint(sandbox, "")
	}
	message = terminalSafeMultiline(strings.TrimSpace(message))
	if sandbox.Runtime.ErrorReason.Or("") != apiclientgen.SandboxRuntimeErrorReasonImageUnavailable {
		return message + failedAutomaticRepairHint(sandbox, message)
	}
	if upgrade, ok := sandbox.Runtime.Upgrade.Get(); ok && upgrade.Available {
		return fmt.Sprintf("%s\nIts harness has a newer image: run `discobox admin box upgrade %s` to move it there, keeping its work.", message, sandbox.ID)
	}
	return message + "\nIts harness has no newer image to upgrade it to."
}

// failedAutomaticRepairHint is the line under a failure that is an automatic
// repair's own, or "" when it is not one or message already names the command —
// the server's refusal of an action on such a sandbox does.
//
// The record says so: a sandbox settled on the generation its automatic repair
// was recorded as, with that repair never having landed, failed in it. A
// repair that landed is not this failure's: the sandbox failed again later.
func failedAutomaticRepairHint(sandbox *apimodel.Sandbox, message string) string {
	repair, ok := sandbox.Runtime.AutomaticRepair.Get()
	if !ok || repair.Generation != sandbox.Runtime.Generation || sandbox.Runtime.Generation != sandbox.Runtime.ObservedGeneration {
		return ""
	}
	if _, landed := repair.LandedAt.Get(); landed {
		return ""
	}
	command := "discobox admin box repair " + sandbox.ID
	if strings.Contains(message, command) {
		return ""
	}
	hint := "\nThat is the one automatic repair of it failing"
	if failure := sandboxcreate.OneLine(repair.Failure.Or("")); failure != "" {
		hint += "; it had already failed with: " + failure
	}
	return hint + "\nRun `" + command + "` to repair it again."
}

func sourceCodeReferences(value string) (apiclientgen.SandboxCreateConfigSourceCodeReferences, error) {
	raw, err := rawJSON(value)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	var refs apiclientgen.SandboxCreateConfigSourceCodeReferences
	if err := json.Unmarshal(raw, &refs); err != nil {
		return nil, fmt.Errorf("source code references must be valid JSON: %w", err)
	}
	return refs, nil
}

// addSizeFlags adds a discobox's size flags to a command that creates one,
// spelled and parsed as a pool's are.
func addSizeFlags(flags *pflag.FlagSet, cpuVCPUs *float64, memory *byteSizeFlag) {
	flags.Float64Var(cpuVCPUs, "cpu-vcpus", 0, "vCPUs for the discobox, such as 2 or 0.5, overriding its pool's; a provider that does not size a discobox refuses it (0 = the pool's, else the provider's default)")
	flags.Var(memory, "memory", "Memory for the discobox, such as 8g or 512m, overriding its pool's; a provider that does not size a discobox refuses it (0 = the pool's, else the provider's default)")
}
