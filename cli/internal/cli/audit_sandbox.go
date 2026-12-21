package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// The hook and exec trails are kept inside the discobox (ADR 0130 §2). Anything
// in it can rewrite them, they are gone when it is, and they are read only
// while it runs: reading them does not start it.
const sandboxTrailNote = `These records are kept inside the discobox, where anything running in it can
rewrite them; they are its own account, not evidence. They are gone when the
discobox is deleted, and can be read only while it runs: reading them does not
start it.`

func (a *App) newAuditHooksCommand() *cobra.Command {
	var terminalID, provider, event string
	since := newSinceFlag()
	var limit int
	var follow bool
	cmd := &cobra.Command{
		Use:   "hooks [DISCOBOX]",
		Short: "List the harness hook payloads a discobox recorded",
		Long: `List the lifecycle hook payloads a discobox's coding harness published —
session start, each tool call, notifications, stop — newest first. With
--follow, print the last --limit oldest first and keep printing hooks as they
are recorded.

` + sandboxTrailNote,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, resolvedSandboxID, client, err := a.selectOptionalSandbox(cmd, args)
			if err != nil {
				return err
			}
			params := apiclientgen.ListHarnessHooksParams{ProjectId: projectID, SandboxId: resolvedSandboxID}
			if strings.TrimSpace(terminalID) != "" {
				resolved, err := a.resolveSandboxExecID(cmd.Context(), projectID, resolvedSandboxID, terminalID)
				if err != nil {
					return err
				}
				params.TerminalId = apiclientgen.NewOptString(resolved)
			}
			if provider != "" {
				params.Provider = apiclientgen.NewOptString(provider)
			}
			if event != "" {
				params.Event = apiclientgen.NewOptString(event)
			}
			sinceAt := since.from(time.Now())
			source := harnessHookSource(client, params)
			if a.output == "json" && !follow {
				hooks, err := readAuditAll(cmd.Context(), source, a.auditReadOptions(cmd, sinceAt, limit, false))
				if err != nil {
					return err
				}
				return writeTerminalSafeJSON(cmd.OutOrStdout(), &apimodel.HarnessHookLogsResponse{Hooks: hooks})
			}
			table := harnessHookTable(follow)
			header := true
			return readAudit(cmd.Context(), []auditSource[apimodel.HarnessHookLog]{source}, a.auditReadOptions(cmd, sinceAt, limit, follow), func(hooks []apimodel.HarnessHookLog) error {
				if a.output == "json" {
					return writeTerminalSafeJSONLines(cmd, hooks)
				}
				err := table.write(cmd.OutOrStdout(), hooks, header, follow)
				header = false
				return err
			})
		},
	}
	cmd.Flags().StringVar(&terminalID, "terminal-id", "", "Only hooks from this terminal (ID or prefix)")
	cmd.Flags().StringVar(&provider, "provider", "", "Only hooks from this harness provider, such as claude-code")
	cmd.Flags().StringVar(&event, "event", "", "Only this hook event, by its own or canonical name, such as PreToolUse")
	cmd.Flags().Var(since, "since", "Only hooks from this long ago (e.g. 1h) or since this RFC 3339 time")
	cmd.Flags().IntVar(&limit, "limit", defaultAuditLimit, "Maximum number of hooks to return")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Keep printing hooks as they are recorded")
	_ = cmd.RegisterFlagCompletionFunc("terminal-id", a.completeWithinDiscobox(a.completeTerminals))
	return cmd
}

func (a *App) newAuditExecsCommand() *cobra.Command {
	var execID, eventType, caller string
	since := newSinceFlag()
	var limit int
	var follow bool
	cmd := &cobra.Command{
		Use:   "execs [DISCOBOX]",
		Short: "List the exec lifecycle events a discobox recorded",
		Long: `List the lifecycle events of every exec in a discobox — created, started,
attached, stopped, failed to start — newest first. With --follow, print the
last --limit oldest first and keep printing events as they are recorded. A
discobox keeps an event for 14 days.

CALLER is who caused the event: a user, another discobox, the server, or the
discobox's own agent. An event that only reports what happened, such as an
exit, names nobody and is "unknown", as is one from before callers were
recorded.

` + sandboxTrailNote,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, resolvedSandboxID, client, err := a.selectOptionalSandbox(cmd, args)
			if err != nil {
				return err
			}
			params := apiclientgen.ListExecEventsParams{ProjectId: projectID, SandboxId: resolvedSandboxID}
			filter, err := callerFlag(cmd, caller)
			if err != nil {
				return err
			}
			params.Caller = optString(filter)
			if strings.TrimSpace(execID) != "" {
				resolved, err := a.resolveSandboxExecID(cmd.Context(), projectID, resolvedSandboxID, execID)
				if err != nil {
					return err
				}
				params.ExecId = apiclientgen.NewOptString(resolved)
			}
			if eventType != "" {
				params.Type = apiclientgen.NewOptString(eventType)
			}
			sinceAt := since.from(time.Now())
			// A person reads names; what is piped as JSON has the IDs alone.
			var names *callerNames
			if a.output != "json" {
				names = newCallerNames(client, projectID)
			}
			source := execEventSource(client, params, names)
			if a.output == "json" && !follow {
				events, err := readAuditAll(cmd.Context(), source, a.auditReadOptions(cmd, sinceAt, limit, false))
				if err != nil {
					return err
				}
				return writeTerminalSafeJSON(cmd.OutOrStdout(), &apimodel.SandboxExecEventsResponse{Events: events, CallerFilter: params.Caller})
			}
			table := execEventTable(names, follow)
			header := true
			return readAudit(cmd.Context(), []auditSource[apimodel.SandboxExecEvent]{source}, a.auditReadOptions(cmd, sinceAt, limit, follow), func(events []apimodel.SandboxExecEvent) error {
				if a.output == "json" {
					return writeTerminalSafeJSONLines(cmd, events)
				}
				err := table.write(cmd.OutOrStdout(), events, header, follow)
				header = false
				return err
			})
		},
	}
	cmd.Flags().StringVar(&execID, "exec-id", "", "Only this exec's events (ID or prefix)")
	cmd.Flags().StringVar(&eventType, "type", "", "Only this event type, such as exec.start.failed")
	addCallerFlag(cmd, &caller, fmt.Sprintf(callerFlagHelp, "events caused by"))
	cmd.Flags().Var(since, "since", "Only events from this long ago (e.g. 1h) or since this RFC 3339 time")
	cmd.Flags().IntVar(&limit, "limit", defaultAuditLimit, "Maximum number of events to return")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Keep printing events as they are recorded")
	_ = cmd.RegisterFlagCompletionFunc("exec-id", a.completeWithinDiscobox(a.completeExecs))
	return cmd
}

// harnessHookSource reads a discobox's hook trail.
func harnessHookSource(client *apiclientgen.Client, params apiclientgen.ListHarnessHooksParams) auditSource[apimodel.HarnessHookLog] {
	return auditSource[apimodel.HarnessHookLog]{
		read: func(ctx context.Context, cursor auditReadCursor, limit int) ([]apimodel.HarnessHookLog, error) {
			params := params
			params.Limit = apiclientgen.NewOptInt(limit)
			if !cursor.Since.IsZero() {
				params.Since = apiclientgen.NewOptDateTime(cursor.Since)
			}
			if !cursor.Until.IsZero() {
				params.Until = apiclientgen.NewOptDateTime(cursor.Until)
			}
			if cursor.Forward {
				params.Order = apiclientgen.NewOptListHarnessHooksOrder(apiclientgen.ListHarnessHooksOrderAsc)
			}
			res, err := client.ListHarnessHooks(ctx, params)
			if err != nil {
				return nil, err
			}
			body, err := expectResponse[apimodel.HarnessHookLogsResponse](res)
			if err != nil {
				return nil, err
			}
			hooks := body.GetHooks()
			if !cursor.Forward {
				// The agent returns the latest hooks oldest first, as a log
				// reads; every audit read back is newest first.
				slices.Reverse(hooks)
			}
			return hooks, nil
		},
		key: func(h apimodel.HarnessHookLog) string { return h.ID },
		at:  func(h apimodel.HarnessHookLog) time.Time { return h.CreatedAt },
		// Hook IDs are random, so the cursor is the time. The sandbox agent
		// writes each record as it receives it, so only two commits
		// interleaving can reorder them.
		lookback: auditWriterLookback,
	}
}

// execEventSource reads the events of every exec in a discobox, and has names,
// when it is not nil, look up who caused each page of them.
func execEventSource(client *apiclientgen.Client, params apiclientgen.ListExecEventsParams, names *callerNames) auditSource[apimodel.SandboxExecEvent] {
	return auditSource[apimodel.SandboxExecEvent]{
		read: func(ctx context.Context, cursor auditReadCursor, limit int) ([]apimodel.SandboxExecEvent, error) {
			params := params
			params.Limit = apiclientgen.NewOptInt(limit)
			if !cursor.Since.IsZero() {
				params.Since = apiclientgen.NewOptDateTime(cursor.Since)
			}
			if !cursor.Until.IsZero() {
				params.Until = apiclientgen.NewOptDateTime(cursor.Until)
			}
			if cursor.Forward {
				params.Order = apiclientgen.NewOptListExecEventsOrder(apiclientgen.ListExecEventsOrderAsc)
			}
			res, err := client.ListExecEvents(ctx, params)
			if err != nil {
				return nil, err
			}
			body, err := expectResponse[apimodel.SandboxExecEventsResponse](res)
			if err != nil {
				return nil, err
			}
			if err := checkCallerFilter(params.Caller.Or(""), body.CallerFilter.Or("")); err != nil {
				return nil, err
			}
			events := body.GetEvents()
			if names != nil {
				names.resolve(ctx, eventCallers(events))
			}
			return events, nil
		},
		key: func(e apimodel.SandboxExecEvent) string { return e.ID },
		at:  func(e apimodel.SandboxExecEvent) time.Time { return e.CreatedAt },
		// As with hooks: random IDs, one writer committing as it records.
		lookback: auditWriterLookback,
	}
}

// Every field but the time is whatever the discobox recorded, in a database it
// can rewrite, and a payload that is not valid JSON is printed as its raw bytes.
func harnessHookTable(follow bool) auditTable[apimodel.HarnessHookLog] {
	return auditTable[apimodel.HarnessHookLog]{
		columns: []auditColumn{
			{name: "TIME", width: 12}, {name: "TERMINAL", width: 22}, {name: "PROVIDER", width: 14},
			{name: "EVENT", width: 20}, {name: "PAYLOAD"},
		},
		row: func(log apimodel.HarnessHookLog) []string {
			return []string{
				auditTime(log.CreatedAt, follow),
				terminalSafe(log.TerminalId.Or("")),
				terminalSafe(log.Provider),
				terminalSafe(log.Event),
				truncateTableValue(terminalSafe(compactJSON(log.Payload)), 120),
			}
		},
	}
}

func execEventTable(names *callerNames, follow bool) auditTable[apimodel.SandboxExecEvent] {
	return auditTable[apimodel.SandboxExecEvent]{
		columns: []auditColumn{
			{name: "TIME", width: 12}, {name: "EXEC", width: 22}, {name: "TYPE", width: 22}, {name: "CALLER", width: 32}, {name: "MESSAGE"},
		},
		row: func(e apimodel.SandboxExecEvent) []string {
			return []string{
				auditTime(e.CreatedAt, follow),
				terminalSafe(e.ExecId.Or("")),
				terminalSafe(e.Type),
				truncateTableValue(names.label(e.Caller), execCallerWidth),
				truncateTableValue(terminalSafe(e.Message.Or("")), 120),
			}
		},
	}
}

func compactJSON(raw []byte) string {
	if len(raw) == 0 {
		return "{}"
	}
	if !json.Valid(raw) {
		return string(raw)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}
