package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/sandboxpush"
	"github.com/discobox-ai/discobox/internal/hostid"
	"github.com/discobox-ai/x/gitutil"
)

// newPushCommand implements `discobox push` (ADR 0058): sending local commits into
// the origin repository a push-delivered sandbox fetches from, so work done here
// since the sandbox was created can be rebased onto there.
func (a *App) newPushCommand() *cobra.Command {
	var sourceSlug, skillsSource, skillsValue string
	var dirOverrides []string
	var branch string
	var force, reset bool
	cmd := &cobra.Command{
		Use:   "push [DISCOBOX] [flags]",
		Short: "Push local commits to a discobox, for it to rebase onto",
		Long: `Send this machine's commits to the pool a discobox fetches from.

Plain push sends commits to the pool. With --reset and --source, the
selected work checkout resets to the published commit and discards tracked
edits. The command reports the recorded and applied reset revisions.
Inside the discobox the pool is the remote named discobox, and the new commits
show up as discobox/<branch>, to be picked up whenever the work there is ready
for them:

    git fetch discobox && git rebase discobox/<branch>

The discobox's origin is the source's own remote, and a push here does not
touch it. (In a discobox created before 26-10-10-545 the pool is origin, and
the remote is upstream; push prints the command for the discobox it pushed to.)

Without DISCOBOX the discobox is taken from the ones "discobox ls" shows: the
only one when there is one, otherwise you are asked to pick.

This applies to each source that came from a directory on a machine. Every
such source of the discobox is pushed; --source narrows to one, named by its
slug.

A source that is a remote URL has no checkout here to push from. Push
refreshes it instead: the discobox's pool copy of that remote -- what the
discobox sees as origin/* -- is brought up to what the remote has now, and
nothing in the discobox moves. The pool fetches the remote itself first; when
the remote needs a credential, --git-credentials (or git.credentials in
client.yaml) decides: lend lends this machine's credential for that one
fetch, local fetches on this machine and sends what is new, and ask asks, or,
with nobody to ask, skips the source. Inside the discobox the refresh is
picked up with:

    git fetch discobox '+refs/remotes/origin/*:refs/remotes/origin/*'

With --branch only that branch of the remote is refreshed, and the remote's
tags. Without it every branch is, and when the pool refreshed it the ones the
remote no longer has are dropped; a refresh made on this machine adds and
moves branches but drops none. --force has no meaning for a refresh.

A directory brought in that was not a Git repository (-i notes/) has no
commits to push, and is skipped unless --source names it.

For each source pushed, the branch it was created from is pushed by default. --branch pushes a
different local branch instead, landing under its own name, which the discobox
then sees as discobox/<that branch> — useful for offering it a branch to rebase
onto or cherry-pick from without touching the one it tracks.

Uncommitted changes are never pushed; only commits. They are reported so it is
clear what stayed behind.

A discobox that is still waiting for its source -- one whose create failed after
it had been provisioned -- is delivered rather than offered something to rebase
onto: every source it waits for is pushed at the commit it was created from,
with any uncommitted work that create captured, and reported complete, which
starts it. Git repositories must still hold those commits; a non-Git directory
uses the snapshot retained by this client even if that directory has changed.
For a non-Git source, --dir cannot replace the original snapshot.
--source, --branch, and --force describe a push to a running
discobox and do not apply. Attaching to it from the machine that created it
delivers it the same way, so this is for delivering it from a directory that
has moved (--dir), or from another machine.

The console pushes for you while its window is open on a discobox, so most of
the time there is nothing to run here. This command is what covers the rest: a
discobox nobody has open, another branch, a source whose directory has moved,
and forcing past a push the console will not make on its own.

A push may rewind the discobox's origin — that is what a local rebase or amend
means — but not silently: it is refused if the origin has moved since this
machine last pushed, or if it holds commits this machine did not put there.
--force pushes anyway, and also pushes a history unrelated to what the discobox
holds.`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			if skillsValue != "" || skillsSource != "" {
				if skillsValue == "" || skillsSource == "" {
					return errors.New("--skills and --skills-source must be supplied together")
				}
				if sourceSlug != "" || len(dirOverrides) > 0 || branch != "" || force || reset {
					return errors.New("a skills publication takes no work-source push flags")
				}
				return a.publishManagedSkills(cmd, args, skillsValue, skillsSource, "", "sync")
			}
			overrides, err := parseDirOverrides(dirOverrides)
			if err != nil {
				return err
			}
			if reset && sourceSlug == "" {
				return errors.New("--reset requires --source")
			}
			return a.runPush(cmd, args, sourceSlug, overrides, branch, force, reset)
		},
	}
	cmd.Flags().StringVar(&skillsSource, "skills-source", "", "Publish to a followed skills source with this identifier")
	cmd.Flags().StringVar(&skillsValue, "skills", "", "Publish the skills snapshot from DIR or URL[@REF][//PATH]")
	cmd.Flags().StringVar(&sourceSlug, "source", "", "Push or refresh only the source with this slug, instead of every source on the discobox")
	cmd.Flags().StringArrayVar(&dirOverrides, "dir", nil, "Local directory to push a source from, as slug=path; required for a source with no known local directory on this machine")
	cmd.Flags().StringVar(&branch, "branch", "", "Local branch to push, landing under the same name in the discobox's origin; defaults to the branch the source was created from. For a remote source, the remote's one branch to refresh")
	cmd.Flags().BoolVar(&force, "force", false, "Push even if the origin has moved since this machine last pushed, or holds an unrelated history")
	cmd.Flags().BoolVar(&reset, "reset", false, "Reset the selected work checkout to the published commit and discard tracked edits")
	return cmd
}

// pushReport is one run of `discobox push`, per source.
type pushReport struct {
	SandboxID   string             `json:"sandboxId"`
	SandboxName string             `json:"sandboxName,omitempty"`
	Sources     []pushSourceReport `json:"sources"`
}

type pushSourceReport struct {
	Slug     string `json:"slug"`
	Status   string `json:"status"`
	HostPath string `json:"hostPath,omitempty"`
	LocalRev string `json:"localRev,omitempty"`
	Branch   string `json:"branch,omitempty"`
	// Remote is the remote the discobox's checkout sees the pushed branch
	// under: discobox, or origin in a discobox created before a pool cached
	// Git.
	Remote     string `json:"remote,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Previous   string `json:"previous,omitempty"`
	Forced     bool   `json:"forced,omitempty"`
	DirtyFiles int    `json:"dirtyFiles,omitempty"`
	// RemoteURL, RefreshedBy, Unreachable and Updates are a refreshed remote
	// source's: the remote, who reached it (the pool, the pool with a lent
	// credential, or this machine), whether the pool could not, and the refs
	// of the discobox's pool copy of it that moved.
	RemoteURL   string                                 `json:"remoteUrl,omitempty"`
	RefreshedBy string                                 `json:"refreshedBy,omitempty"`
	Unreachable bool                                   `json:"poolUnreachable,omitempty"`
	Updates     []pushRefUpdate                        `json:"updates,omitempty"`
	Reset       *apiclientgen.SandboxSourceResetStatus `json:"reset,omitempty"`
	Error       string                                 `json:"error,omitempty"`
}

// pushRefUpdate is one ref a refresh moved, by its name in the discobox's
// pool copy (refs/remotes/origin/<branch>, refs/tags/<tag>). Old is empty for
// a ref it created, New for one it dropped.
type pushRefUpdate struct {
	Ref string `json:"ref"`
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
}

const (
	pushStatusPushed   = "pushed"
	pushStatusUpToDate = "up-to-date"
	pushStatusSkipped  = "skipped"
	pushStatusError    = "error"
	// pushStatusDelivered is the source a discobox was still waiting for,
	// handed over rather than offered to rebase onto.
	pushStatusDelivered = "delivered"
	// pushStatusRefreshed is a remote source whose pool copy of the remote
	// was brought up to the remote (ADR 26-11-24-142 §2).
	pushStatusRefreshed = "refreshed"
)

func (a *App) runPush(cmd *cobra.Command, args []string, onlySlug string, dirOverrides map[string]string, branch string, force, reset bool) error {
	app, projectID, sandboxID, client, err := a.selectOptionalSandbox(cmd, args)
	if err != nil {
		return err
	}
	return app.pushSelected(cmd, projectID, sandboxID, client, onlySlug, dirOverrides, branch, force, reset)
}

// pushSelected is push once the discobox is chosen, run by the App aimed at
// the server it is on (selectSandbox).
func (a *App) pushSelected(cmd *cobra.Command, projectID, sandboxID string, client *apiclientgen.Client, onlySlug string, dirOverrides map[string]string, branch string, force, reset bool) error {
	ctx := cmd.Context()
	sandboxRes, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return err
	}
	sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
	if err != nil {
		return err
	}
	sources, err := selectSources(sandbox, onlySlug)
	if err != nil {
		return err
	}
	// The push would fail in the proxy with nothing useful to say.
	if sandboxArchived(*sandbox) {
		return errors.New("the discobox is archived; unarchive it before pushing to its origin")
	}
	host, err := hostid.Get()
	if err != nil {
		return err
	}
	gitServerURL, releaseGitServerURL, err := a.gitServerURL(ctx)
	if err != nil {
		return err
	}
	defer releaseGitServerURL()
	if a.debug {
		stderr := cmd.ErrOrStderr()
		ctx = gitutil.WithTracer(ctx, func(dir string, args []string) {
			fmt.Fprintf(stderr, "+ git -C %s %s\n", dir, strings.Join(args, " "))
		})
	}

	// A discobox still owed its source is not asking to be rebased onto: it
	// holds nothing yet, and what it needs is the source the create never
	// managed to hand it. There, a push is that delivery, whether it is
	// parked or the source-await timeout has failed it (ADR 26-11-03-618 §1).
	if sandboxOwedSource(*sandbox) {
		if reset {
			return errors.New("deliver the source before resetting it")
		}
		return a.deliverAwaitedSource(ctx, cmd, client, projectID, sandbox, sandboxcreate.PendingSourcePushes(sandbox), host, gitServerURL, dirOverrides, onlySlug, branch, force)
	}

	if reset && len(sources) == 1 && sandboxcreate.IsRemoteSource(sources[0].source) {
		return fmt.Errorf("source %q is remote, so --reset requires a push-delivered source", onlySlug)
	}

	// A refresh follows the remote as a forced fetch does, so --force says
	// nothing to it: refused when it is all that was asked for, ignored
	// beside sources it does mean something to.
	if force && onlySlug != "" && len(sources) == 1 && sandboxcreate.IsRemoteSource(sources[0].source) {
		return fmt.Errorf("source %q is a remote, which push refreshes from the remote rather than pushes to, so there is nothing for --force to force", onlySlug)
	}

	out := cmd.OutOrStdout()
	text := a.output != "json"
	// A refresh may reach the remote and ask a credential question: this
	// process's own work, which nothing but this process can narrate.
	status := newStatusLine(cmd.ErrOrStderr(), a.color)
	defer status.clear()
	refresh := sandboxcreate.RefreshOptions{Branch: branch, Delivery: credentialDeliveryOptions(cmd, status), Report: func(step sandboxcreate.Step) { status.set(string(step)) }}
	report := pushReport{SandboxID: sandboxID, SandboxName: sandbox.Config.Name}
	for _, entry := range sources {
		resetState := apiclientgen.SandboxSourceResetStatus{}
		if reset {
			res, err := client.GetSandboxSourceReset(ctx, apiclientgen.GetSandboxSourceResetParams{
				ProjectId: projectID, SandboxId: sandboxID, Slug: entry.slug,
			})
			if err != nil {
				return err
			}
			state, err := expectResponse[apiclientgen.SandboxSourceResetStatus](res)
			if err != nil {
				return err
			}
			resetState = *state
		}
		var source pushSourceReport
		token, err := readBearerToken(a.token, a.tokenFile)
		if err != nil {
			return err
		}
		if sandboxcreate.IsRemoteSource(entry.source) {
			source = refreshOneSource(ctx, client, projectID, sandboxID, gitServerURL, token, entry, refresh, onlySlug != "")
			status.clear()
		} else {
			source = pushOneSource(ctx, projectID, sandboxID, sandbox, host, gitServerURL, token, entry, dirOverrides, branch, force, onlySlug != "")
		}
		if reset && (source.Status == pushStatusPushed || source.Status == pushStatusUpToDate) {
			if err := sandboxpush.PublishReset(ctx, source.HostPath, gitServerURL, projectID, sandboxID, token, entry.source, source.Commit); err != nil {
				return fmt.Errorf("pin reset commit: %w", err)
			}
			res, err := client.PostSandboxSourceReset(ctx, &apiclientgen.SandboxSourceResetRequest{ExpectedRevision: resetState.Revision, Commit: source.Commit}, apiclientgen.PostSandboxSourceResetParams{
				ProjectId: projectID, SandboxId: sandboxID, Slug: entry.slug,
			})
			if err != nil {
				return err
			}
			state, err := expectResponse[apiclientgen.SandboxSourceResetStatus](res)
			if err != nil {
				return err
			}
			source.Reset = state
			if text {
				fmt.Fprintf(out, "Reset revision %d recorded for %s (applied revision %d)\n", state.Revision, entry.slug, state.AppliedRevision)
			}
		}
		report.Sources = append(report.Sources, source)
		if text {
			printPushSource(cmd, source)
		}
	}
	if !text {
		if err := writeTerminalSafeJSON(out, report); err != nil {
			return err
		}
	}
	var failures []string
	for _, source := range report.Sources {
		if source.Status == pushStatusError {
			failures = append(failures, source.Slug)
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d of %d sources did not push: %s", len(failures), len(report.Sources), strings.Join(failures, ", "))
	}
	return nil
}

// pushOneSource pushes one source and accounts for what it did, never returning
// an error: every outcome is a status on the report, so a sandbox with several
// sources reports them all rather than stopping at the first that has nothing to
// send.
func pushOneSource(ctx context.Context, projectID, sandboxID string, sandbox *apimodel.Sandbox, hostID, gitServerURL, token string, entry sourceEntry, dirOverrides map[string]string, branch string, force, explicit bool) pushSourceReport {
	report := pushSourceReport{Slug: entry.slug, Status: pushStatusError}
	fail := func(format string, args ...any) pushSourceReport {
		report.Status, report.Error = pushStatusError, fmt.Sprintf(format, args...)
		return report
	}
	// A source the sandbox reaches on its own is not an error unless it is the
	// one that was asked for by name: pushing a sandbox with a mix of sources
	// should send what it can and say what it skipped.
	if err := sandboxpush.CheckPushDelivered(entry.source); err != nil {
		if explicit {
			return fail("%v", err)
		}
		report.Status, report.Error = pushStatusSkipped, err.Error()
		return report
	}
	// A directory brought in with no repository of its own (-i notes/) was
	// delivered from a repository built over it for that one run (ADR 0045),
	// so it has no history to send. Like a remote, it is skipped unless it is
	// the one asked for by name, which then says why there is nothing to push.
	if entry.source.NoLocalRepository.Or(false) && !explicit {
		report.Status, report.Error = pushStatusSkipped, "it was not a Git repository when the discobox was created, so there are no commits to push"
		return report
	}
	hostDir, err := resolveSourceHostDir(sandbox, hostID, entry, dirOverrides)
	if err != nil {
		return fail("%v", err)
	}
	repoRoot, err := gitutil.Root(ctx, hostDir)
	if errors.Is(err, gitutil.ErrNotARepository) {
		// The source was delivered from a repository built over the directory
		// for one run and thrown away afterwards (ADR 0045), so there is no
		// history here to push, and each run's would be unrelated anyway.
		return fail("%s is not a Git repository, so there are no commits here to push; `git init` there and commit first", hostDir)
	}
	if err != nil {
		return fail("read the Git repository at %s: %v", hostDir, err)
	}
	report.HostPath = repoRoot

	result, err := sandboxpush.Push(ctx, repoRoot, gitServerURL, projectID, sandboxID, token, entry.source, sandboxpush.Options{Branch: branch, Force: force})
	report.LocalRev, report.Branch, report.Commit = result.LocalRev, result.Branch, result.Commit
	report.Remote = sandboxpush.PoolRemote(entry.source)
	report.Previous, report.Forced, report.DirtyFiles = result.Lease, result.Forced, result.DirtyFiles
	if err != nil {
		return fail("%v", err)
	}
	if result.UpToDate {
		report.Status = pushStatusUpToDate
		return report
	}
	report.Status = pushStatusPushed
	return report
}

// refreshOneSource refreshes one remote source's pool copy of its remote
// and accounts for what it did, never returning an error, as pushOneSource
// does. A private remote under the ask policy with nobody to ask is skipped,
// unless it is the one asked for by name.
func refreshOneSource(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID, gitServerURL, token string, entry sourceEntry, options sandboxcreate.RefreshOptions, explicit bool) pushSourceReport {
	report := pushSourceReport{Slug: entry.slug, Status: pushStatusError, Branch: options.Branch, Remote: "discobox"}
	if u, ok := entry.source.URL.Get(); ok {
		report.RemoteURL = u.String()
	}
	result, err := sandboxcreate.RefreshSource(ctx, client, gitServerURL, token, projectID, sandboxID, entry.source, options)
	if errors.Is(err, sandboxcreate.ErrNeedsCredentialPolicy) && !explicit {
		report.Status, report.Error = pushStatusSkipped, err.Error()
		return report
	}
	if err != nil {
		report.Error = err.Error()
		return report
	}
	report.Status, report.RefreshedBy, report.Unreachable = pushStatusRefreshed, result.By, result.Unreachable
	for _, update := range result.Updates {
		report.Updates = append(report.Updates, pushRefUpdate{Ref: update.Ref, Old: update.Old, New: update.New})
	}
	return report
}

// sandboxAwaitingSource reports whether the discobox is parked waiting to be
// given a source it cannot fetch itself.
func sandboxAwaitingSource(sandbox apimodel.Sandbox) bool {
	return sandbox.Runtime.State == apiclientgen.SandboxRuntimeStateAwaitingSource
}

// sandboxArchived reports whether the discobox is archived by intent, which
// is what the server refuses an action into it on. That is its desired state,
// not the state it is displayed in: one whose unarchive is recorded but not yet
// carried out still displays archived and takes a push, and one whose archive
// failed displays error and is refused. `discobox push`, the automatic push
// and `discobox attach` all decide by it.
func sandboxArchived(sandbox apimodel.Sandbox) bool {
	return sandbox.Runtime.DesiredState == apiclientgen.SandboxRuntimeDesiredStateArchived
}

// sandboxOwedSource reports whether the discobox is owed its delivery: it has
// sources a client delivers, and none has been reported delivered (ADR
// 26-11-03-618 §1). It is the server's awaitingSourcePush, read off the
// listing.
//
// Owed, not parked, is what the automatic push, `discobox push` and the attach
// decide by: a discobox is owed its delivery while parked, while a repair
// rebuilds it, and once the source-await timeout has failed it, and in every
// one of those only the delivery may write into its origin.
func sandboxOwedSource(sandbox apimodel.Sandbox) bool {
	return !sandbox.Runtime.SourceDeliveredAt.IsSet() && len(sandboxcreate.PendingSourcePushes(&sandbox)) > 0
}

// sandboxFailed reports whether the discobox's create, or its last rebuild,
// failed and settled. A failed discobox owed its delivery is repaired before
// it is delivered: the server takes a delivery only from one that has never
// run, which a repair parks it as again (ADR 26-11-03-618 §3).
func sandboxFailed(sandbox apimodel.Sandbox) bool {
	return sandbox.Runtime.State == apiclientgen.SandboxRuntimeStateFailed && !sandboxcreate.Repairing(&sandbox)
}

// deliverAwaitedSource gives a parked discobox the source it has been waiting
// for and reports the delivery, which is what lets it start.
//
// This is the same delivery a create performs, run from the other end: the
// commit each source was pinned to at create is pushed into the origin
// repository that source fetches from, along with the snapshot of any
// uncommitted work the create captured, and then the whole set is reported
// complete. It exists because a create can fail after the discobox is already
// provisioned -- a push that failed, a pool that was wedged while it ran -- and
// what is left is a discobox that is entirely correct except that nobody ever
// handed it its source.
//
// Every source it waits for is delivered: the discobox resumes on one report
// covering all of them, so there is no such thing as delivering one and coming
// back for the rest.
func (a *App) deliverAwaitedSource(ctx context.Context, cmd *cobra.Command, client *apiclientgen.Client, projectID string, sandbox *apimodel.Sandbox, pending []sandboxcreate.PendingSourcePush, hostID, gitServerURL string, dirOverrides map[string]string, onlySlug, branch string, force bool) error {
	switch {
	case onlySlug != "":
		return fmt.Errorf("the discobox is still waiting for its source, and it starts only once every source it waits for has been delivered, so --source cannot narrow this to one of them")
	case branch != "":
		return fmt.Errorf("the discobox is still waiting for its source, which it checks out at the commit it was created from, so there is no other branch to offer it; --branch applies once it is running")
	case force:
		return fmt.Errorf("the discobox is still waiting for its source, so its origin holds nothing to force past")
	}
	// Delivering is this process's own work, so nothing but this process can
	// say which part of it is underway (ADR 0060).
	status := newStatusLine(cmd.ErrOrStderr(), a.color)
	defer status.clear()
	step := func(step sandboxcreate.Step) { status.set(string(step)) }
	sources, _, err := a.deliverParkedSource(ctx, client, projectID, sandbox, pending, hostID, gitServerURL, dirOverrides, step, credentialDeliveryOptions(cmd, status))
	status.clear()
	if err != nil {
		return err
	}
	report := pushReport{SandboxID: sandbox.ID, SandboxName: sandbox.Config.Name, Sources: sources}
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), report)
	}
	for _, source := range report.Sources {
		printPushSource(cmd, source)
	}
	return nil
}

// deliverParkedSource is the delivery itself, shared by `discobox push` and by
// an attach to a discobox still waiting for its source (ADR 26-09-24-005): every
// pending source resolved out of the directory it came from, checked, pushed at
// the commit it was pinned to, and the set reported complete.
//
// Every source is resolved and checked before any of them is pushed: a
// delivery the server would refuse halfway through leaves the discobox parked
// with a partly written origin.
//
// A discobox the source-await timeout, or any other failure, has failed while
// it was owed is repaired between the two (ADR 26-11-03-618 §3): the server
// takes a delivery only from a discobox that has never run, and the repair
// parks it as one again, with a fresh deadline and without starting it. The
// checks come first so that a discobox this machine cannot deliver is not
// rebuilt for a delivery that will not follow. The discobox as that repair
// answered it is returned, and nil when there was no repair.
func (a *App) deliverParkedSource(ctx context.Context, client *apiclientgen.Client, projectID string, sandbox *apimodel.Sandbox, pending []sandboxcreate.PendingSourcePush, hostID, gitServerURL string, dirOverrides map[string]string, step sandboxcreate.Report, options sandboxcreate.DeliveryOptions) ([]pushSourceReport, *apimodel.Sandbox, error) {
	local := sandboxcreate.NewLocalSources(nil)
	defer local.Close()
	sources := make([]pushSourceReport, 0, len(pending))
	for _, entry := range pending {
		if entry.Remote != "" {
			// A source that is a remote: nothing on this machine holds it or
			// has to, and whichever client can read the URL delivers it.
			commit, deliveredBranch := deliveredRefs(entry.Source)
			sources = append(sources, pushSourceReport{Slug: entry.Slug, Status: pushStatusDelivered, Branch: deliveredBranch, Commit: commit})
			continue
		}
		if entry.Source.NoLocalRepository.Or(false) {
			if sandbox.Origin.Value.HostId != hostID || hostID == "" || sandbox.CreatedBySandboxId.Or("") != "" {
				return nil, nil, fmt.Errorf("source %q must be delivered from its original client", entry.Slug)
			}
			repoRoot, err := local.RecoverSource(ctx, a.serverURL, sandbox, entry)
			if err != nil {
				// Cleanup may have won the lock after this attempt read an owed record.
				if current, readErr := getSandbox(ctx, client, projectID, sandbox.ID); readErr == nil && current.Runtime.SourceDeliveredAt.IsSet() {
					local.Close()
					return sources, nil, sandboxcreate.CleanupConfirmedSources(ctx, a.serverURL, current)
				}
				return nil, nil, err
			}
			commit, branch := deliveredRefs(entry.Source)
			sources = append(sources, pushSourceReport{Slug: entry.Slug, Status: pushStatusDelivered, HostPath: repoRoot, Branch: branch, Commit: commit})
			continue
		}
		hostDir, err := resolveSourceHostDir(sandbox, hostID, sourceEntry{slug: entry.Slug, source: entry.Source}, dirOverrides)
		if err != nil {
			return nil, nil, err
		}
		repoRoot, err := gitutil.Root(ctx, hostDir)
		if errors.Is(err, gitutil.ErrNotARepository) {
			return nil, nil, fmt.Errorf("source %q came from %s, which is not a Git repository now, so the commit the discobox is waiting for is not there to send", entry.Slug, hostDir)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read the Git repository at %s: %w", hostDir, err)
		}
		if err := sandboxcreate.CheckDeliverable(ctx, repoRoot, entry.Source); err != nil {
			return nil, nil, err
		}
		local.AddRepository(entry.Key, repoRoot)
		commit, deliveredBranch := deliveredRefs(entry.Source)
		sources = append(sources, pushSourceReport{
			Slug:     entry.Slug,
			Status:   pushStatusDelivered,
			HostPath: repoRoot,
			Branch:   deliveredBranch,
			Commit:   commit,
		})
	}
	var repaired *apimodel.Sandbox
	if sandboxFailed(*sandbox) {
		var err error
		repaired, err = repairOwedSandbox(ctx, client, projectID, sandbox.ID, step)
		if err != nil {
			return nil, nil, err
		}
		sandbox = repaired
	}
	token, err := readBearerToken(a.token, a.tokenFile)
	if err != nil {
		return nil, nil, err
	}
	// This delivery follows the create's: a bound source that failed then
	// is asked for again, since its binding may have been fixed since.
	options.AskAgain = true
	if err := sandboxcreate.DeliverSource(ctx, client, projectID, sandbox, local, gitServerURL, token, step, options); err != nil {
		return nil, nil, err
	}
	return sources, repaired, nil
}

// repairOwedSandbox repairs a failed discobox that is owed its delivery, so
// that it can take it. The repair converges in the request (ADR 0035) and, the
// discobox being owed, leaves it parked rather than starting it.
func repairOwedSandbox(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string, step sandboxcreate.Report) (*apimodel.Sandbox, error) {
	if step != nil {
		step(sandboxcreate.StepRepairing)
	}
	res, err := client.RepairSandbox(ctx, apiclientgen.RepairSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return nil, fmt.Errorf("repair the discobox to deliver its source: %w", err)
	}
	repaired, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return nil, fmt.Errorf("repair the discobox to deliver its source: %w", err)
	}
	// A repair can settle the delivery itself: one into a pool cache is
	// pulled again by the rebuild, and a cache filled since the create pulls,
	// is recorded delivered, and starts. Then DeliverSource has nothing left
	// to do. Only a row neither parked nor delivered is wrong.
	if sandboxOwedSource(*repaired) && !sandboxAwaitingSource(*repaired) {
		return nil, fmt.Errorf("the discobox was repaired to deliver its source, but it reads %s rather than waiting for it", repaired.Runtime.State)
	}
	return repaired, nil
}

// deliveredRefs are the commit a source is delivered at and the branch it lands
// on, for the report. They are what the discobox was created against, not what
// this machine has checked out now.
func deliveredRefs(source apimodel.GitSource) (commit, branch string) {
	checkout, ok := source.Checkout.Get()
	if !ok {
		return "", ""
	}
	commit = strings.TrimSpace(checkout.Commit.Or(""))
	if strings.TrimSpace(checkout.RefType.Or("")) == "branch" {
		branch = strings.TrimSpace(checkout.RefName.Or(""))
	}
	return commit, branch
}

func printPushSource(cmd *cobra.Command, report pushSourceReport) {
	out := cmd.OutOrStdout()
	// Every line is escaped whole as it is written: a source's error holds
	// what a remote's server or a discobox wrote — git's stderr, a remote's
	// "remote:" lines — and an escape sequence there would be obeyed by the
	// terminal rather than shown.
	line := func(format string, args ...any) {
		fmt.Fprintln(out, terminalSafe(fmt.Sprintf(format, args...)))
	}
	line("%s", report.Slug)
	switch report.Status {
	case pushStatusPushed:
		line("  local     %s %s", report.HostPath, report.LocalRev)
		line("  origin    %s -> %s", shortCommit(report.Previous), shortCommit(report.Commit))
		remote := report.Remote
		if remote == "" {
			remote = "origin"
		}
		if report.Reset == nil {
			line("  in the discobox: git fetch %s && git rebase %s/%s", remote, remote, report.Branch)
		}
		if report.Forced {
			line("  forced")
		}
		if report.DirtyFiles > 0 {
			line("  %d uncommitted change(s) stayed here — only commits are pushed", report.DirtyFiles)
		}
	case pushStatusUpToDate:
		line("  up to date: origin already has %s", shortCommit(report.Commit))
		if report.DirtyFiles > 0 {
			line("  %d uncommitted change(s) stayed here — only commits are pushed", report.DirtyFiles)
		}
	case pushStatusDelivered:
		line("  delivered %s from %s", shortCommit(report.Commit), report.HostPath)
		line("  the discobox has its source and is starting")
	case pushStatusRefreshed:
		line("  refreshed %s, by %s", report.RemoteURL, report.RefreshedBy)
		if report.Unreachable {
			line("  the pool could not reach the remote, so this machine fetched it")
		}
		if len(report.Updates) == 0 {
			if report.Branch != "" {
				line("  nothing moved: the discobox's pool already had origin/%s and every tag the remote has", report.Branch)
				break
			}
			line("  nothing moved: the discobox's pool already had every branch and tag the remote has")
			break
		}
		for _, update := range report.Updates {
			name := strings.TrimPrefix(update.Ref, "refs/remotes/")
			if tag, ok := strings.CutPrefix(update.Ref, "refs/tags/"); ok {
				name = "tag " + tag
			}
			switch {
			case update.New == "" && update.Old != "":
				line("  %-24s dropped (was %s)", name, shortCommit(update.Old))
			case update.New == "":
				line("  %-24s dropped", name)
			case update.Old == "":
				line("  %-24s new %s", name, shortCommit(update.New))
			default:
				line("  %-24s %s -> %s", name, shortCommit(update.Old), shortCommit(update.New))
			}
		}
		line("  in the discobox: %s", sandboxcreate.RefreshCommand)
	case pushStatusSkipped:
		line("  skipped: %s", report.Error)
	default:
		line("  ERROR: %s", report.Error)
	}
}
