package cli

import (
	"context"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
)

// sandboxFilter is what a listing of discoboxes is narrowed to, each part open
// when empty.
type sandboxFilter struct {
	// server is the one server asked, by the name the SERVER column gives it.
	server string
	parent string
	// source is the SOURCE column's text, matched exactly: the directory or
	// repository URL a discobox was cut from, or "-" for one with none. It is
	// `ls --source`, and what the column prints is the whole of its grammar.
	source string
	// tags are selectors a discobox's recorded tags must all match (ADR 0136).
	tags []string
	// view is how much each row says of its discobox's agent report. Unset is
	// the server's default, which `discobox ls` prints: the summary, with the
	// primary terminal and the unfinished provisioning. A caller that reads
	// neither, such as a picker or a name lookup, asks for the summary view
	// (ADR 26-12-07-683 §2). Only full gets the report itself.
	view apiclientgen.ListSandboxesView
	// full asks for what a listing had before compact ones: each discobox's
	// whole pool, harness config, and agent report. It is `ls --full`.
	full bool
}

// newListCommand lists every discobox in the project, on every server, from
// whichever directory and machine it was created — what the console opens on
// (ADR 26-10-10-954). --on, --source and --tag narrow it by what its own
// SERVER, SOURCE and TAGS columns print. The archived discoboxes are left out
// unless --archived is given, as the console leaves them out until A (ADR
// 26-12-01-697); only the listing is narrowed, never the one names resolve
// against.
//
// It differs from `admin box ls` in spanning the registered servers and in
// those filters; that one is the primary's raw listing.
func (a *App) newListCommand() *cobra.Command {
	var filter sandboxFilter
	var archived bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List discoboxes",
		Long: `List every discobox in the project, whichever directory and machine it was
created from, with what each was cut from in the SOURCE column.

The discoboxes "discobox rm" archived, or is archiving, are left out. They are
kept until they are purged, and --archived lists them too, with STATE
"archived", to find one to unarchive or purge. One whose archive failed is
listed, with STATE "error".

STATE says why a discobox that powered itself down is down: "stopped (idle)"
is one that was idle for its pool's idle timeout, "paused (asleep)" or
"stopped (asleep)" one an agent in it put to sleep, "stopped (shell
exited)" one whose primary terminal's shell exited, and "paused (waiting on
you)" or "stopped (waiting on you)" one that was idle for its pool's idle
timeout while waiting on a person, which answering its request starts again.
A box the server will start again adds when, by the server's clock, in the
parentheses: "paused (asleep, wakes in 2m)", or "wake due" for one whose start
is not sent yet. A plain "stopped" was stopped by a person or went down
another way, such as a crash. One stopped by a restart of its pool's VM says when and why in
ERROR until it runs again.

AGENT is what the program in a running discobox's primary terminal last said
it was doing. Once that terminal has ended it says how: "exited", "failed" or
"lost", or "oom-killed" when the kernel killed it for want of memory.

ERROR is the discobox's error, or its features' provisioning. Without
either, it says the last process the kernel killed in it for want of memory
since it started: its name, the terminal it was in, and whether the memory
that ran out was the discobox's own (discobox run --memory) or what it shares
with other discoboxes.

A discobox is idle while nothing is using it: its screen not changing, no
client attached, and no keepalive lease taken inside it ("discobox-power
keepalive"). A background program alone does not keep it up. Its pool sets
how long it may stay idle before it is stopped; starting or attaching to it
again resumes it.

Three filters narrow the list, and a discobox is listed when it passes every
one given:

--source lists the discoboxes whose SOURCE column is exactly this: the
directory or repository URL as the column prints it, or "-" for the discoboxes
with no source.

--on lists one server's discoboxes, by the name the SERVER column gives it.

--tag lists the discoboxes carrying a tag: KEY for the tag with any value,
KEY=VALUE for exactly that value. Repeat it to require several. A discobox's
tags are its own, in ~/.discobox/meta.json inside it; this filters on the copy
it last reported, so a stopped discobox is listed by the tags it had.

DISK is what each discobox holds on its pool's disk: its own files, its
container's (or machine's) writable disk and its proxy recordings, all of which
purging it frees. The pool's shared cache and images are on no row. The pool
walks its disk on a slower schedule of its own, so the figure is from its last
walk rather than from now; "discobox admin pool resources" shows the shared
figures and when that walk was. DISK is "-" until a walk has measured the
discobox.

A warning follows the list, on stderr, for each pool whose VM runs on a
machine that is critically short of memory: the pool's discoboxes may stall,
and its VM restart, until memory is freed. It goes about a minute after the
shortage does.

Every server is listed: the primary, and the ones "discobox admin remote"
registered, with a SERVER column once there is more than one. A registered
server that sends nothing for 10 seconds is left out, with a note on stderr.
One that is still sending its list is waited for, for up to 3 minutes in all.
The primary has no time limit, and the command fails if it cannot be
listed. With --on, the command fails if the server it names cannot be listed.

-o json names each discobox's pool by its ID and name, and its harness config
by its ID, slug and name. It has a summary of what the discobox's agent last
reported, runtime.agentSummary. runtime.upgrade says only whether an upgrade is
available, and usage has no counts by model. --full prints all of these whole,
with the report in runtime.agentStatus.`,
		Example: `  discobox ls
  discobox ls --source ~/src/api
  discobox ls --source https://github.com/acme/api.git
  discobox ls --on beta --tag wip --tag ticket=ENG-12
  discobox ls --archived
  discobox ls -o json
  discobox ls -o json --full`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Checked here, so a selector the server would refuse is said once
			// rather than once per server.
			if _, err := sandboxmeta.ParseSelectors(filter.tags); err != nil {
				return err
			}
			if err := a.checkFullFlag(filter.full); err != nil {
				return err
			}
			// An empty source would read as no filter at all, and list
			// everything for somebody who asked for one place.
			if cmd.Flags().Changed("source") && filter.source == "" {
				return fmt.Errorf("--source needs a value from the SOURCE column, or - for the discoboxes with no source")
			}
			if filter.parent == "me" {
				id, err := a.ownSandboxID()
				if err != nil {
					return fmt.Errorf("--parent me needs this discobox's sandbox config: %w", err)
				}
				filter.parent = id
			}
			listed, unreachable, err := a.listEveryServer(cmd.Context(), filter)
			if err != nil {
				return err
			}
			note := printedNotes(cmd.ErrOrStderr())
			for _, silent := range unreachable {
				silent.note(note, "listed")
			}
			set, err := a.servers()
			if err != nil {
				return err
			}
			if !archived {
				// The console's own test, on the state the row is drawn in:
				// an archive that failed displays error and stays listed,
				// to be retried or purged, as it does in the console. That
				// is not sandboxArchived, the server's refusal test.
				listed = slices.DeleteFunc(listed, func(row serverSandbox) bool {
					return toTUIState(string(row.sandbox.Runtime.DisplayState.Or(""))) == tui.StateArchived
				})
			}
			sandboxes := make([]apimodel.Sandbox, 0, len(listed))
			var serverOf map[string]string
			if len(set) > 1 {
				serverOf = make(map[string]string, len(listed))
			}
			for _, row := range listed {
				sandboxes = append(sandboxes, row.sandbox)
				if serverOf != nil {
					serverOf[row.sandbox.ID] = row.server.name
				}
			}
			if err := a.writeSandboxes(cmd, sandboxes, serverOf, filter.full); err != nil {
				return err
			}
			// After the table, so it is the last thing read.
			for _, warning := range hostMemoryWarnings(sandboxes, serverOf) {
				note("%s", warning)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&filter.parent, "parent", "", "Only list children of this discobox ID; me for the calling discobox")
	cmd.Flags().StringVar(&filter.source, "source", "", "Only list the discoboxes whose SOURCE column is exactly this; - for the ones with no source")
	cmd.Flags().StringVar(&filter.server, "on", "", "Only list the discoboxes on this server, by its name in the SERVER column")
	cmd.Flags().StringArrayVar(&filter.tags, "tag", nil, "Only list discoboxes with this tag: KEY, or KEY=VALUE for that value; repeat to require several")
	cmd.Flags().BoolVar(&archived, "archived", false, "Also list the archived discoboxes, which are kept until they are purged")
	cmd.Flags().BoolVar(&filter.full, "full", false, fullFlagUsage)
	a.addQuietFlag(cmd)
	return cmd
}

// listProjectSandboxes lists one server's sandboxes in the project, narrowed
// to filter's source and tags; which server is the caller's to choose. It is
// the listing behind `discobox ls`, shared with the commands that take a
// discobox by name or offer a pick: they list the same discoboxes it does,
// the archived among them, which only `ls` itself leaves out unless asked.
func (a *App) listProjectSandboxes(ctx context.Context, client *apiclientgen.Client, projectID string, filter sandboxFilter) ([]apimodel.Sandbox, error) {
	selectors, err := sandboxmeta.ParseSelectors(filter.tags)
	if err != nil {
		return nil, err
	}
	params := apiclientgen.ListSandboxesParams{ProjectId: projectID, Tag: filter.tags, Parent: apiclientgen.NewOptString(filter.parent)}
	if filter.view != "" {
		params.View = apiclientgen.NewOptListSandboxesView(filter.view)
	}
	if filter.full {
		params.Compact = apiclientgen.NewOptBool(false)
	}
	sandboxes, err := listSandboxes(ctx, client, params)
	if err != nil {
		return nil, err
	}
	if filter.source != "" {
		// Matched here rather than by the server: the filter is the column's
		// own text, and the column is drawn here (sandboxSource).
		sandboxes = slices.DeleteFunc(sandboxes, func(sandbox apimodel.Sandbox) bool {
			return sandboxSource(sandbox) != filter.source
		})
	}
	if len(selectors) == 0 {
		return sandboxes, nil
	}
	// The server filters, and the answer is filtered again here: a server
	// older than tags ignores the parameter it does not know and lists every
	// discobox, and `discobox ls` asks every registered server. Its discoboxes
	// carry no tags, so matching here lists none of them, which is the true
	// answer rather than an unfiltered one.
	matched := sandboxes[:0]
	for _, sandbox := range sandboxes {
		if sandboxmeta.MatchesAll(sandboxTags(sandbox), selectors) {
			matched = append(matched, sandbox)
		}
	}
	return matched, nil
}
