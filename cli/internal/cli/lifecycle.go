package cli

import (
	"context"
	"fmt"

	"github.com/discobox-ai/discobox/pkg/requestprogress"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	idpkg "github.com/discobox-ai/x/id"
)

// sandboxLifecycle is one of the root commands that change whether a discobox
// runs: `discobox start`, `stop`, `restart` and `pause`. They are the everyday
// counterparts to `admin box start|stop|restart|pause`, which stay the raw forms
// taking IDs and printing the record the API answered with. Each posts the same
// call as its admin form.
type sandboxLifecycle struct {
	verb  string // "start"
	done  string // "started"
	short string
	long  string
	// post sends the call for one discobox.
	post func(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (any, error)
}

var sandboxLifecycles = []sandboxLifecycle{
	{
		verb:  "start",
		done:  "started",
		short: "Start discoboxes",
		long:  "Start discoboxes.",
		post: func(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (any, error) {
			return client.StartSandbox(ctx, &apimodel.StartSandboxBody{}, apiclientgen.StartSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		},
	},
	{
		verb:  "stop",
		done:  "stopped",
		short: "Stop discoboxes",
		long: `Stop discoboxes. Whatever runs in one ends; its workspace, and the work in
it, is kept, and "discobox start" brings it back.`,
		post: func(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (any, error) {
			return client.StopSandbox(ctx, &apimodel.StopSandboxBody{}, apiclientgen.StopSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		},
	},
	{
		verb:  "restart",
		done:  "restarted",
		short: "Restart discoboxes",
		long: `Restart discoboxes: stop each and start it again. Whatever runs in one ends;
its workspace, and the work in it, is kept.`,
		post: func(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (any, error) {
			return client.RestartSandbox(ctx, &apimodel.RestartSandboxBody{}, apiclientgen.RestartSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		},
	},
	{
		// The CLI's word for the API's suspend (ADR 26-10-20-317 §1); there is
		// no root `suspend`, and no verb to unpause: start, or any use, thaws.
		verb:  "pause",
		done:  "paused",
		short: "Pause discoboxes",
		long: `Pause discoboxes: freeze everything in each, its memory kept, until it is
started again or used, which resumes it where it left off. A discobox that is
not running is refused, and so is one on a pool that cannot freeze it, which
keeps running. Like a stop, a pause cancels the wake its agent asked for.`,
		post: func(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string) (any, error) {
			return client.SuspendSandbox(ctx, &apimodel.SuspendSandboxBody{}, apiclientgen.SuspendSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		},
	},
}

// newLifecycleCommand builds one of sandboxLifecycles. An argument is resolved
// the way `discobox rm` resolves one (resolveSandboxReference, listedName): the
// NAME `discobox ls` prints, or an ID. Its candidates are that whole listing, so a stopped
// discobox answers to the name it is listed under.
//
// A discobox can run start, stop, and restart: the sandbox role allows them on
// the discoboxes it leads, and the listing (ADR 26-10-02-478 §1, ADR
// 26-10-27-880 §9). It cannot pause one: the server refuses the sandbox role
// suspend (ADR 26-10-16-420 §3), and that refusal is printed for each argument. A command given only full IDs — which name a discobox
// outright — makes no listing call at all: `discobox stop sbx_…` is the one
// call it needs, as `admin box stop` was.
func (a *App) newLifecycleCommand(action sandboxLifecycle) *cobra.Command {
	return &cobra.Command{
		Use:   action.verb + " DISCOBOX...",
		Short: action.short,
		Long: action.long + `

Each argument names one of the discoboxes "discobox ls" shows: the NAME it is
listed under, its ID, or a short prefix of that ID. An argument that names more than one discobox is refused, with the
IDs to choose between. Every argument is acted on independently, so one that
fails does not hide the rest.

` + actionManyJSONHelp,
		Example:           fmt.Sprintf("  discobox %[1]s mybox\n  discobox %[1]s sbx_9qk5 sbx_2f7p", action.verb),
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
			var sandboxes []apimodel.Sandbox
			if !allFullSandboxIDs(args) {
				sandboxes, err = a.listProjectSandboxes(cmd.Context(), client, projectID, sandboxFilter{view: apiclientgen.ListSandboxesViewSummary})
				if err != nil {
					return err
				}
			}
			return a.runActionMany(cmd, args, "discobox", action.verb, action.done, func(arg string) (string, error) {
				sandboxID, err := a.resolveSandboxReference(cmd.Context(), client, projectID, arg, sandboxes, listedName)
				if err != nil {
					return "", err
				}
				if action.verb == "start" {
					status := newStatusLine(cmd.ErrOrStderr(), a.color)
					delivered, err := a.deliverAndStart(requestprogress.Observe(cmd.Context(), status.set), client, projectID, sandboxID, status.set, credentialDeliveryOptions(cmd, status))
					status.clear()
					if err != nil || delivered {
						return sandboxID, err
					}
				}
				status := newStatusLine(cmd.ErrOrStderr(), a.color)
				defer status.clear()
				res, err := action.post(requestprogress.Observe(cmd.Context(), status.set), client, projectID, sandboxID)
				if err != nil {
					return "", err
				}
				if _, err := expectResponse[apimodel.Sandbox](res); err != nil {
					return "", err
				}
				return sandboxID, nil
			})
		},
	}
}

// allFullSandboxIDs reports whether every argument is a full discobox ID, which
// resolveSandboxReference takes as it stands, without the listing.
func allFullSandboxIDs(args []string) bool {
	for _, arg := range args {
		if !idpkg.IsGenerated(idpkg.Canonical(idpkg.PrefixSandbox, arg)) {
			return false
		}
	}
	return true
}
