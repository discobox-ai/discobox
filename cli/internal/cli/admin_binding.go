package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/apiroute"
	"github.com/discobox-ai/discobox/cli/internal/lifetime"
	"github.com/discobox-ai/discobox/pkg/credentialpolicy"
)

// `admin binding` is the binding API as raw records: IDs in, the records the
// API answered with out. The person's verbs over the same bindings are
// `secret bind`, `unbind` and `bound` (secret_bind.go), which name targets
// the way a person does and say what they did in a sentence.

func (a *App) newAdminBindingCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "binding",
		Aliases: []string{"bindings"},
		Short:   "Raw access to secret bindings, by ID",
		Long: `Raw access to secret bindings, by ID: list, read, create, change and delete
them, and read the trail of every change to them.

A binding makes a secret available to a target — the project, a harness config
or a discobox — to use in a variable, to give on, or both.
To bind a secret as a person does, use ` + "`discobox secret bind`" + `.`,
	}
	cmd.AddCommand(
		a.newAdminBindingListCommand(),
		a.newAdminBindingGetCommand(),
		a.newAdminBindingCreateCommand(),
		a.newAdminBindingUpdateCommand(),
		a.newAdminBindingDeleteCommand(),
		a.newAdminBindingEventsCommand(),
	)
	return cmd
}

// adminBindingClient is the project and client every `admin binding` command
// works against.
func (a *App) adminBindingClient() (string, *apiclientgen.Client, error) {
	projectID, err := a.projectIDValue()
	if err != nil {
		return "", nil, err
	}
	client, err := a.apiClient()
	if err != nil {
		return "", nil, err
	}
	return projectID, client, nil
}

func (a *App) newAdminBindingListCommand() *cobra.Command {
	var secret, targetKind, target, parent string
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the project's secret bindings",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, client, err := a.adminBindingClient()
			if err != nil {
				return err
			}
			params := apiclientgen.ListSecretBindingsParams{ProjectId: projectID}
			if secret != "" {
				params.Secret = apiclientgen.NewOptString(secret)
			}
			if targetKind != "" {
				kind := apiclientgen.ListSecretBindingsTargetKind(targetKind)
				if err := kind.Validate(); err != nil {
					return fmt.Errorf("--target-kind %q: want project, harnessConfig or sandbox", targetKind)
				}
				params.TargetKind = apiclientgen.NewOptListSecretBindingsTargetKind(kind)
			}
			if target != "" {
				params.Target = apiclientgen.NewOptString(target)
			}
			if parent != "" {
				params.ParentId = apiclientgen.NewOptString(parent)
			}
			res, err := client.ListSecretBindings(cmd.Context(), params)
			if err != nil {
				return err
			}
			body, err := expectResponse[apimodel.ListSecretBindingsBody](res)
			if err != nil {
				return err
			}
			bindings := body.GetSecretBindings()
			switch {
			case a.output == "json":
				return writeTerminalSafeJSON(cmd.OutOrStdout(), body)
			case a.quiet:
				for _, b := range bindings {
					fmt.Fprintln(cmd.OutOrStdout(), b.ID)
				}
				return nil
			}
			return writeSecretBindings(cmd.OutOrStdout(), bindings)
		},
	}
	cmd.Flags().StringVar(&secret, "secret", "", "Only bindings of this secret, by name or ID")
	cmd.Flags().StringVar(&targetKind, "target-kind", "", "Only bindings on this kind of target: project, harnessConfig or sandbox")
	cmd.Flags().StringVar(&target, "target", "", "Only bindings on this harness config or discobox, by ID")
	cmd.Flags().StringVar(&parent, "parent", "", "Only bindings handed on under this delegate binding")
	a.addQuietFlag(cmd)
	return cmd
}

func writeSecretBindings(w io.Writer, bindings []apimodel.SecretBinding) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSECRET\tTARGET\tUSE\tDELEGATE\tVARIABLE\tROUTES\tPARENT\tEXPIRES")
	for _, b := range bindings {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%t\t%s\t%s\t%s\t%s\n",
			b.ID,
			terminalSafe(b.SecretName.Or(b.SecretId)),
			secretBindingTarget(b),
			b.Use,
			b.Delegate,
			orDash(terminalSafe(b.EnvVar.Or(""))),
			bindingRoutesText(b.Routes),
			orDash(b.ParentId.Or("")),
			bindingExpiresText(b.ExpiresAt),
		)
	}
	return tw.Flush()
}

// secretBindingTarget is a binding's target as a raw record names it: its
// kind, and the ID for any but the project.
func secretBindingTarget(b apimodel.SecretBinding) string {
	if b.TargetKind == apiclientgen.SecretBindingTargetKindProject || b.TargetId == "" {
		return string(b.TargetKind)
	}
	return string(b.TargetKind) + ":" + b.TargetId
}

// bindingRoutesText is a binding's own routes, or that it has none and goes
// where its secret's go.
func bindingRoutesText(routes []apimodel.SecretRoute) string {
	if len(routes) == 0 {
		return "(the secret's)"
	}
	return routesText(routes)
}

func bindingExpiresText(at apiclientgen.OptDateTime) string {
	if expires, ok := at.Get(); ok && !expires.IsZero() {
		return formatTime(expires)
	}
	return "never"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *App) newAdminBindingGetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "get BINDING_ID",
		Short: "Show a secret binding",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, client, err := a.adminBindingClient()
			if err != nil {
				return err
			}
			res, err := client.GetSecretBinding(cmd.Context(), apiclientgen.GetSecretBindingParams{ProjectId: projectID, BindingId: args[0]})
			if err != nil {
				return err
			}
			binding, err := expectResponse[apimodel.SecretBinding](res)
			if err != nil {
				return err
			}
			return a.writeSecretBinding(cmd, binding)
		},
	}
}

// writeSecretBinding prints one binding record: as JSON with -o json, as
// field and value otherwise.
func (a *App) writeSecretBinding(cmd *cobra.Command, b *apimodel.SecretBinding) error {
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), b)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	for _, row := range [][2]string{
		{"ID", b.ID},
		{"SECRET", terminalSafe(b.SecretName.Or(b.SecretId)) + " (" + b.SecretId + ")"},
		{"TARGET", secretBindingTarget(*b)},
		{"USE", fmt.Sprint(b.Use)},
		{"DELEGATE", fmt.Sprint(b.Delegate)},
		{"DELEGATE RAW", fmt.Sprint(b.DelegateRaw.Or(false))},
		{"VARIABLE", orDash(terminalSafe(b.EnvVar.Or("")))},
		{"RAW", orDash(string(b.Raw.Or("")))},
		{"ROUTES", bindingRoutesText(b.Routes)},
		{"PARENT", orDash(b.ParentId.Or(""))},
		{"REQUEST", orDash(b.RequestId.Or(""))},
		{"CREATED BY", orDash(terminalSafe(b.CreatedBy.Or("")))},
		{"CREATED", formatTime(b.CreatedAt)},
		{"EXPIRES", bindingExpiresText(b.ExpiresAt)},
	} {
		fmt.Fprintf(tw, "%s\t%s\n", row[0], row[1])
	}
	return tw.Flush()
}

func (a *App) newAdminBindingCreateCommand() *cobra.Command {
	var secret, targetKind, target, envVar, replaces string
	var raw rawFlag
	var use, delegate, delegateRaw, dryRun bool
	var routes []string
	var policies credentialpolicy.References
	ttl := lifetime.NewFlag()
	cmd := &cobra.Command{
		Use:   "create --secret SECRET --target-kind KIND [--target ID] [--as VAR] [--raw env|file] [--delegate] [--delegate-raw]",
		Short: "Create a secret binding",
		Long: `Create a secret binding, as the API takes one: a secret by name or ID, a
target kind (project, harnessConfig or sandbox) and, for any but the project, its
ID. --as names the variable a use binding is delivered in, and --raw hands over
the value itself there (env) or a file holding it (file) rather than a
sentinel; --delegate makes it a binding to give on, and --use=false one only
given on. --delegate-raw (with --delegate) lets the target hand the value
itself on to the discoboxes it leads, whether or not it holds it raw itself.
--route narrows the
secret's routes for this binding; left out, it goes where the secret's go.

--replaces rebinds a discobox's variable from the discobox's own binding of
another secret that delivers it now, by its ID, in one write: that binding
loses its use, keeping a delegation it also holds and what was handed on
under it; the old secret's additions in the variable go; and the variable
keeps its sentinel unless the two secrets' sentinels have different shapes.
Without it, a variable another secret holds there is refused, naming the
binding. What the rebind does is said first; --dry-run says it and stops.

` + routeHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			kind := apiclientgen.CreateSecretBindingBodyTargetKind(targetKind)
			if err := kind.Validate(); err != nil {
				return fmt.Errorf("--target-kind %q: want project, harnessConfig or sandbox", targetKind)
			}
			if len(policies) > 0 && len(routes) > 0 {
				return fmt.Errorf("--policy and --route are mutually exclusive")
			}
			resolved, err := policies.Resolve()
			if err != nil {
				return err
			}
			parsed, err := routeFlagValues(cmd.ErrOrStderr(), "--route", routes)
			if err != nil {
				return err
			}
			if len(policies) > 0 {
				parsed = apiroute.Inputs(resolved)
			}
			projectID, client, err := a.adminBindingClient()
			if err != nil {
				return err
			}
			body := &apimodel.CreateSecretBindingBody{Secret: secret, TargetKind: kind, Routes: parsed}
			if target != "" {
				body.SetTarget(apiclientgen.NewOptString(target))
			}
			if cmd.Flags().Changed("use") {
				body.SetUse(apiclientgen.NewOptBool(use))
			}
			if delegate || delegateRaw {
				body.SetDelegate(apiclientgen.NewOptBool(true))
			}
			if delegateRaw {
				body.SetDelegateRaw(apiclientgen.NewOptBool(true))
			}
			if envVar != "" {
				body.SetEnvVar(apiclientgen.NewOptString(envVar))
			}
			if raw.set {
				body.SetRaw(apiclientgen.NewOptCreateSecretBindingBodyRaw(apiclientgen.CreateSecretBindingBodyRaw(raw.value)))
			}
			if seconds, given := ttl.Seconds(); given {
				body.SetTtlSeconds(apiclientgen.NewOptInt64(seconds))
			}
			if dryRun && replaces == "" {
				return fmt.Errorf("--dry-run shows what --replaces would do")
			}
			if replaces != "" {
				if kind != apiclientgen.CreateSecretBindingBodyTargetKindSandbox || envVar == "" {
					return fmt.Errorf("--replaces rebinds one discobox's variable: it needs --target-kind sandbox, --target and --as")
				}
				rebind, err := a.readCreateRebind(cmd.Context(), client, projectID, target, envVar, replaces, secret, routes, policies)
				if err != nil {
					return err
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
				rebind.write(tw, false)
				if err := tw.Flush(); err != nil {
					return err
				}
				if dryRun {
					return nil
				}
				body.SetReplaces(apiclientgen.NewOptString(rebind.replaced.ID))
			}
			res, err := client.CreateSecretBinding(cmd.Context(), body, apiclientgen.CreateSecretBindingParams{ProjectId: projectID})
			if err != nil {
				return err
			}
			binding, err := expectResponse[apimodel.SecretBinding](res)
			if err != nil {
				return err
			}
			return a.writeSecretBinding(cmd, binding)
		},
	}
	cmd.Flags().StringVar(&secret, "secret", "", "The secret, by name or ID")
	cmd.Flags().StringVar(&targetKind, "target-kind", "", "What it is bound to: project, harnessConfig or sandbox")
	cmd.Flags().StringVar(&target, "target", "", "The harness config or discobox, by name or ID; omitted for the project")
	cmd.Flags().StringVar(&envVar, "as", "", "The variable a use binding is delivered in")
	cmd.Flags().Var(&raw, "raw", "Hand over the value itself: env, or file for a file whose path is in the variable; left out, a sentinel")
	cmd.Flags().BoolVar(&use, "use", true, "Deliver it to use (default true unless --delegate)")
	cmd.Flags().BoolVar(&delegate, "delegate", false, "Let the target give it to the discoboxes it leads")
	cmd.Flags().BoolVar(&delegateRaw, "delegate-raw", false, "Let the target hand the value itself on to the discoboxes it leads (implies --delegate)")
	cmd.Flags().Var(&policyValue{references: &policies}, "policy", "A credential policy FILE; repeat to merge routes. Following --policy-arg flags belong to this file")
	cmd.Flags().Var(&policyValue{references: &policies, argument: true}, "policy-arg", "An argument NAME=VALUE for the preceding --policy; repeat for more")
	cmd.Flags().StringArrayVar(&routes, "route", nil, "A route narrowing the secret's, as "+secretroute.Syntax+"; one per flag, repeat for more")
	cmd.Flags().Var(ttl, "for", "How long it lasts (e.g. 1h, 2w, forever); the secret's limit when omitted")
	cmd.Flags().StringVar(&replaces, "replaces", "", replacesFlagUsage)
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "With --replaces: say what the rebind would do, and change nothing")
	_ = cmd.MarkFlagRequired("secret")
	_ = cmd.MarkFlagRequired("target-kind")
	return cmd
}

func (a *App) newAdminBindingUpdateCommand() *cobra.Command {
	var envVar string
	raw := rawFlag{canClear: true}
	var routes []string
	var policies credentialpolicy.References
	var clearRoutes, use, delegate, delegateRaw bool
	ttl := lifetime.NewFlag()
	cmd := &cobra.Command{
		Use:   "update BINDING_ID [--route ROUTE]... [--clear-route] [--for LIFETIME] [--as VAR] [--raw env|file|none] [--use=BOOL] [--delegate=BOOL] [--delegate-raw=BOOL]",
		Short: "Change a secret binding's routes, lifetime, variable, delivery or purpose",
		Long: `Change a secret binding by ID. --route replaces its routes, and --clear-route
removes them, so it goes where its secret's go.

` + routeHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if clearRoutes && (len(routes) > 0 || len(policies) > 0) {
				return fmt.Errorf("--clear-route, --route and --policy are mutually exclusive")
			}
			if len(policies) > 0 && len(routes) > 0 {
				return fmt.Errorf("--policy and --route are mutually exclusive")
			}
			resolved, err := policies.Resolve()
			if err != nil {
				return err
			}
			parsed, err := routeFlagValues(cmd.ErrOrStderr(), "--route", routes)
			if err != nil {
				return err
			}
			if len(policies) > 0 {
				parsed = apiroute.Inputs(resolved)
			}
			body := &apimodel.UpdateSecretBindingBody{}
			changed := false
			if len(parsed) > 0 || clearRoutes {
				body.Routes = parsed
				if clearRoutes {
					body.Routes = []apimodel.SecretRouteInput{}
				}
				changed = true
			}
			if seconds, given := ttl.Seconds(); given {
				body.SetTtlSeconds(apiclientgen.NewOptInt64(seconds))
				changed = true
			}
			if cmd.Flags().Changed("as") {
				body.SetEnvVar(apiclientgen.NewOptString(envVar))
				changed = true
			}
			if cmd.Flags().Changed("use") {
				body.SetUse(apiclientgen.NewOptBool(use))
				changed = true
			}
			if cmd.Flags().Changed("delegate") {
				body.SetDelegate(apiclientgen.NewOptBool(delegate))
				changed = true
			}
			if cmd.Flags().Changed("delegate-raw") {
				body.SetDelegateRaw(apiclientgen.NewOptBool(delegateRaw))
				changed = true
			}
			if raw.set {
				body.SetRaw(apiclientgen.NewOptUpdateSecretBindingBodyRaw(apiclientgen.UpdateSecretBindingBodyRaw(raw.value)))
				changed = true
			}
			if !changed {
				return fmt.Errorf("nothing to change: give --policy, --route, --clear-route, --for, --as, --raw, --use, --delegate or --delegate-raw")
			}
			projectID, client, err := a.adminBindingClient()
			if err != nil {
				return err
			}
			res, err := client.UpdateSecretBinding(cmd.Context(), body, apiclientgen.UpdateSecretBindingParams{ProjectId: projectID, BindingId: args[0]})
			if err != nil {
				return err
			}
			binding, err := expectResponse[apimodel.SecretBinding](res)
			if err != nil {
				return err
			}
			return a.writeSecretBinding(cmd, binding)
		},
	}
	cmd.Flags().Var(&policyValue{references: &policies}, "policy", "A credential policy FILE; repeat to merge routes. Following --policy-arg flags belong to this file")
	cmd.Flags().Var(&policyValue{references: &policies, argument: true}, "policy-arg", "An argument NAME=VALUE for the preceding --policy; repeat for more")
	cmd.Flags().StringArrayVar(&routes, "route", nil, "Replace its routes with these, each "+secretroute.Syntax+"; one per flag, repeat for more")
	cmd.Flags().BoolVar(&clearRoutes, "clear-route", false, "Remove its routes, so it goes where its secret's go")
	cmd.Flags().Var(ttl, "for", "How long it lasts from now (e.g. 1h, 2w, forever)")
	cmd.Flags().StringVar(&envVar, "as", "", "The variable it is delivered in")
	cmd.Flags().Var(&raw, "raw", "Hand over the value itself (env, or file), or a sentinel again (none)")
	cmd.Flags().BoolVar(&use, "use", false, "Whether it is delivered to use; --use=false stops that, keeping the delegation")
	cmd.Flags().BoolVar(&delegate, "delegate", false, "Whether it may be given on; --delegate=false stops that, keeping the variable")
	cmd.Flags().BoolVar(&delegateRaw, "delegate-raw", false, "Whether the value itself may be handed on; --delegate-raw=false stops that and removes the raw bindings handed on under it")
	return cmd
}

func (a *App) newAdminBindingDeleteCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm BINDING_ID...",
		Aliases: []string{"delete", "remove"},
		Short:   "Delete secret bindings, and every binding handed on under them",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, client, err := a.adminBindingClient()
			if err != nil {
				return err
			}
			var deleted []string
			for _, id := range args {
				res, err := client.DeleteSecretBinding(cmd.Context(), apiclientgen.DeleteSecretBindingParams{ProjectId: projectID, BindingId: id})
				if err != nil {
					return err
				}
				body, err := expectResponse[apimodel.DeleteSecretBindingResponse](res)
				if err != nil {
					return err
				}
				deleted = append(deleted, body.Deleted...)
			}
			if a.output == "json" {
				return writeJSON(cmd.OutOrStdout(), map[string]any{"deleted": deleted})
			}
			for _, id := range deleted {
				fmt.Fprintln(cmd.OutOrStdout(), id)
			}
			return nil
		},
	}
}

func (a *App) newAdminBindingEventsCommand() *cobra.Command {
	var bindingID, secret string
	var limit int64
	since := newSinceFlag()
	cmd := &cobra.Command{
		Use:   "events [--binding BINDING_ID] [--secret SECRET] [--since TIME] [--limit N]",
		Short: "Show the trail of changes to the project's secret bindings",
		Long: `Show the trail of changes to the project's secret bindings: each creation,
change, deletion and expiry, who or what made it, and why — the request it
answered, the binding it was handed on under, or the upgrade that made it. A
rebound is a variable moved from a binding of one secret to a binding of
another; it names both, and is in both bindings' trails.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, client, err := a.adminBindingClient()
			if err != nil {
				return err
			}
			params := apiclientgen.ListSecretBindingEventsParams{ProjectId: projectID}
			if bindingID != "" {
				params.BindingId = apiclientgen.NewOptString(bindingID)
			}
			if secret != "" {
				params.Secret = apiclientgen.NewOptString(secret)
			}
			if from := since.from(time.Now()); !from.IsZero() {
				params.Since = apiclientgen.NewOptDateTime(from)
			}
			if limit > 0 {
				params.Limit = apiclientgen.NewOptInt64(limit)
			}
			res, err := client.ListSecretBindingEvents(cmd.Context(), params)
			if err != nil {
				return err
			}
			body, err := expectResponse[apimodel.ListSecretBindingEventsBody](res)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), body)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "AT\tEVENT\tBINDING\tSECRET\tTARGET\tVARIABLE\tACTOR\tCAUSE")
			for _, e := range body.GetSecretBindingEvents() {
				// A rebound names both bindings and both secrets, the one
				// replaced first.
				bindingText, secretText := e.BindingId, terminalSafe(e.Binding.SecretName.Or(e.Binding.SecretId))
				if replaced, ok := e.Replaced.Get(); ok {
					bindingText = replaced.ID + " → " + e.BindingId
					secretText = terminalSafe(replaced.SecretName.Or(replaced.SecretId)) + " → " + secretText
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					formatTime(e.At),
					e.Event,
					bindingText,
					secretText,
					secretBindingTarget(e.Binding),
					orDash(terminalSafe(e.Binding.EnvVar.Or(""))),
					terminalSafe(e.Actor),
					orDash(terminalSafe(strings.TrimSpace(e.Cause.Or("")))),
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&bindingID, "binding", "", "Only this binding's events")
	cmd.Flags().StringVar(&secret, "secret", "", "Only events of bindings of this secret, by name or ID")
	cmd.Flags().Var(since, "since", "Only events from this long ago (e.g. 1h) or since this RFC 3339 time")
	cmd.Flags().Int64Var(&limit, "limit", 0, "Maximum number of events to return")
	return cmd
}
