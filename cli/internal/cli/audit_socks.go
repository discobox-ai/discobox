package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/auditid"
)

// socksAuditQuery is what `audit socks` and `audit ls` ask the SOCKS trail.
type socksAuditQuery struct {
	projectID string
	params    apiclientgen.ListSocksAuditParams
}

// socksAuditSource reads the SOCKS and SSH events the pools' proxies audited.
// Like the HTTP trail it is recorded by the pool and numbered by the pool's
// write order, so a follower reads it by a cursor per pool.
func socksAuditSource(client *apiclientgen.Client, query socksAuditQuery, unavailable func([]apimodel.UnavailableAuditPool)) auditSource[apimodel.SOCKSAuditEvent] {
	return auditSource[apimodel.SOCKSAuditEvent]{
		read: func(ctx context.Context, cursor auditReadCursor, limit int) ([]apimodel.SOCKSAuditEvent, error) {
			params := query.params
			params.ProjectId = query.projectID
			params.Limit = apiclientgen.NewOptInt(limit)
			if !cursor.Since.IsZero() {
				params.Since = apiclientgen.NewOptDateTime(cursor.Since)
			}
			if !cursor.Until.IsZero() {
				params.Until = apiclientgen.NewOptDateTime(cursor.Until)
			}
			if cursor.Forward {
				params.Order = apiclientgen.NewOptListSocksAuditOrder(apiclientgen.ListSocksAuditOrderAsc)
			}
			params.After = nil
			for pool, id := range cursor.After {
				params.After = append(params.After, pool+":"+auditid.SOCKSEventID(id).String())
			}
			slices.Sort(params.After)
			res, err := client.ListSocksAudit(ctx, params)
			if err != nil {
				return nil, err
			}
			body, err := expectResponse[apimodel.ListSOCKSAuditBody](res)
			if err != nil {
				return nil, err
			}
			unavailable(body.GetUnavailablePools())
			return body.GetEvents(), nil
		},
		key: func(e apimodel.SOCKSAuditEvent) string { return e.PoolId + "/" + e.ID },
		at:  func(e apimodel.SOCKSAuditEvent) time.Time { return e.CreatedAt },
		rowID: func(e apimodel.SOCKSAuditEvent) (string, int64, bool) {
			id, err := auditid.ParseSOCKSEvent(e.ID)
			return e.PoolId, int64(id), err == nil && e.PoolId != ""
		},
		lookback: auditQueuedLookback,
	}
}

func (a *App) newAuditSOCKSCommand() *cobra.Command {
	var sandboxID, poolID, host string
	since := newSinceFlag()
	var limit int
	var blocked, follow bool
	cmd := &cobra.Command{
		Use:   "socks",
		Short: "List the SOCKS and SSH activity of discoboxes through their pool",
		Long: `List the SOCKS connections discoboxes made through their pool's proxy, and
what happened on the SSH sessions the pool terminated, newest first, from every
pool in the project. With --follow, print the last --limit oldest first and keep
printing events as they are recorded.

OPERATION says what an event records:

  connect        the SOCKS connect itself
  ssh-host-key   the check of the remote's host key
  ssh-auth       an SSH key offered to the remote, or one that could not be
                 used there
  ssh-exec, ssh-subsystem
                 a command or subsystem the session ran
  ssh-session    the pool starting to sign in to the remote, or a session it
                 refused or could not take up
  ssh-agent-forwarding, ssh-port-forwarding, ssh-request
                 a request the pool refused

RESULT is "refused" for anything that did not succeed: what the pool blocked,
and also a key the remote did not accept or a connection that failed. REASON
says which, and --blocked lists all of them.

DETAIL is the host-key check's verdict, the user name signed in with or a key
was offered as, the command run, or what a refused forward named. -o json also
has the connection ID, which the events of one connection share.

The pool records these, so a discobox cannot alter them. An event lives on the
pool that recorded it for the audit retention window, after the discobox is
removed, unless it is purged. A pool that cannot be read, including one whose
agent is too old to list these events, is named on stderr (and under
unavailablePools with -o json), and its events are missing from the list.

The host, command and forward target are what the discobox sent, and are shown
as data, with non-printing characters escaped.`,
		Example: `  discobox admin audit socks --discobox sbx_1 --since 1h
  discobox admin audit socks --blocked --follow`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := a.projectIDValue()
			if err != nil {
				return err
			}
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			query := socksAuditQuery{projectID: projectID}
			if strings.TrimSpace(sandboxID) != "" {
				resolved, err := a.resolveListedSandbox(cmd.Context(), client, projectID, sandboxID)
				if err != nil {
					return err
				}
				query.params.SandboxId = apiclientgen.NewOptString(resolved)
			}
			if strings.TrimSpace(poolID) != "" {
				resolved, err := a.resolvePoolID(cmd.Context(), client, projectID, poolID)
				if err != nil {
					return err
				}
				query.params.PoolId = apiclientgen.NewOptString(resolved)
			}
			if host != "" {
				query.params.Host = apiclientgen.NewOptString(host)
			}
			if blocked {
				query.params.Blocked = apiclientgen.NewOptBool(true)
			}
			sinceAt := since.from(time.Now())
			if a.output == "json" && !follow {
				// One read, written whole, so -o json keeps the list and the
				// pools missing from it together.
				var unavailable []apimodel.UnavailableAuditPool
				source := socksAuditSource(client, query, func(pools []apimodel.UnavailableAuditPool) {
					unavailable = addUnavailableAuditPools(unavailable, pools)
				})
				events, err := readAuditAll(cmd.Context(), source, a.auditReadOptions(cmd, sinceAt, limit, false))
				if err != nil {
					return err
				}
				return writeTerminalSafeJSON(cmd.OutOrStdout(), &apimodel.ListSOCKSAuditBody{Events: events, UnavailablePools: unavailable})
			}
			var reported auditOnce
			source := socksAuditSource(client, query, func(pools []apimodel.UnavailableAuditPool) {
				var b strings.Builder
				writeUnavailableAuditPools(&b, pools, "events")
				if reported.changed(b.String()) {
					_, _ = io.WriteString(cmd.ErrOrStderr(), b.String())
				}
			})
			table := socksAuditTable(follow)
			header := true
			return readAudit(cmd.Context(), []auditSource[apimodel.SOCKSAuditEvent]{source}, a.auditReadOptions(cmd, sinceAt, limit, follow), func(events []apimodel.SOCKSAuditEvent) error {
				if a.output == "json" {
					return writeTerminalSafeJSONLines(cmd, events)
				}
				err := table.write(cmd.OutOrStdout(), events, header, follow)
				header = false
				return err
			})
		},
	}
	cmd.Flags().StringVar(&sandboxID, "discobox", "", "Only this discobox's events; a deleted one needs its full ID")
	cmd.Flags().StringVar(&poolID, "pool", "", "Only events recorded by this pool")
	cmd.Flags().StringVar(&host, "host", "", "Only events for this destination host, or host:port")
	cmd.Flags().BoolVar(&blocked, "blocked", false, "Only what was refused or failed; the reason says which")
	cmd.Flags().Var(since, "since", "Only events from this long ago (e.g. 1h) or since this RFC 3339 time")
	cmd.Flags().IntVar(&limit, "limit", defaultAuditLimit, "Maximum number of events to return")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Keep printing events as they are recorded")
	_ = cmd.RegisterFlagCompletionFunc("discobox", a.completeSandboxes)
	_ = cmd.RegisterFlagCompletionFunc("pool", a.completePools)
	return cmd
}

func socksAuditTable(follow bool) auditTable[apimodel.SOCKSAuditEvent] {
	return auditTable[apimodel.SOCKSAuditEvent]{
		columns: []auditColumn{
			{name: "TIME", width: 12}, {name: "POOL", width: 22}, {name: "ID", width: 12},
			{name: "DISCOBOX", width: 22}, {name: "OPERATION", width: 20}, {name: "HOST", width: 24},
			{name: "RESULT", width: 7}, {name: "HOST KEY", width: 50}, {name: "BINDING", width: 22},
			{name: "DETAIL", width: 40}, {name: "REASON"},
		},
		row: func(e apimodel.SOCKSAuditEvent) []string {
			return []string{
				auditTime(e.CreatedAt, follow),
				terminalSafe(e.PoolId),
				e.ID,
				terminalSafe(e.SandboxId),
				terminalSafe(e.Operation),
				socksAuditTarget(e),
				socksAuditResult(e),
				terminalSafe(e.HostKeyFingerprint.Or("")),
				terminalSafe(e.BindingId.Or("")),
				truncateTableValue(terminalSafe(e.Detail.Or("")), 100),
				truncateTableValue(terminalSafe(e.BlockedReason.Or("")), 120),
			}
		},
	}
}

// socksAuditTarget is the destination the discobox asked for.
func socksAuditTarget(e apimodel.SOCKSAuditEvent) string {
	return terminalSafe(net.JoinHostPort(e.Host, strconv.Itoa(e.Port)))
}

func socksAuditResult(e apimodel.SOCKSAuditEvent) string {
	if e.Allowed {
		return "allowed"
	}
	return "refused"
}

// socksAuditRecord is a SOCKS or SSH event on the audit ls timeline. The pool's
// verdict comes before any text the discobox chose: the timeline has no RESULT
// column and cuts a long row at its end, so a command could otherwise pose as a
// refusal and a long destination name could hide one.
func socksAuditRecord(e apimodel.SOCKSAuditEvent) auditRecord {
	summary := terminalSafe(e.Operation) + " " + socksAuditResult(e) + " " + truncateTableValue(socksAuditTarget(e), 70)
	if !e.Allowed {
		summary += ": " + truncateTableValue(terminalSafe(e.BlockedReason.Or("")), 80)
	}
	if detail := e.Detail.Or(""); detail != "" {
		summary += " " + truncateTableValue(terminalSafe(detail), 80)
	}
	if fingerprint := e.HostKeyFingerprint.Or(""); fingerprint != "" {
		summary += " " + terminalSafe(fingerprint)
	}
	if binding := e.BindingId.Or(""); binding != "" {
		summary += " binding=" + terminalSafe(binding)
	}
	return auditRecord{ID: e.ID, Attestor: auditAttestorPool, DiscoboxID: e.SandboxId, Record: &e, summary: summary}
}

// printSOCKSAuditRecord reads one event from the pool that recorded it, through
// the list filtered to its ID: a row has nothing the list does not carry. The
// ID is only unique on its pool, and the discobox is what names the pool.
func (a *App) printSOCKSAuditRecord(ctx context.Context, out io.Writer, asJSON bool, client *apiclientgen.Client, projectID, poolID, sandboxID, recordID string) error {
	id, err := auditid.ParseSOCKSEvent(recordID)
	if err != nil {
		return err
	}
	pool, err := a.auditRecordPool(ctx, client, projectID, poolID, sandboxID)
	if err != nil {
		return err
	}
	res, err := client.ListSocksAudit(ctx, apiclientgen.ListSocksAuditParams{
		ProjectId: projectID,
		PoolId:    apiclientgen.NewOptString(pool),
		SandboxId: apiclientgen.NewOptString(sandboxID),
		ID:        apiclientgen.NewOptString(id.String()),
		Limit:     apiclientgen.NewOptInt(1),
	})
	if err != nil {
		return err
	}
	body, err := expectResponse[apimodel.ListSOCKSAuditBody](res)
	if err != nil {
		return err
	}
	if unavailable := body.GetUnavailablePools(); len(unavailable) > 0 {
		return fmt.Errorf("pool %s could not be read: %s", terminalSafe(unavailable[0].PoolId), terminalSafe(unavailable[0].Reason))
	}
	events := body.GetEvents()
	if len(events) == 0 || events[0].ID != id.String() {
		return auditRecordNotFound(recordID, sandboxID)
	}
	e := events[0]
	if asJSON {
		return writeTerminalSafeJSON(out, &e)
	}
	fields := []auditField{
		{"record", terminalSafe(e.ID)},
		{"pool", terminalSafe(e.PoolId)},
		{"discobox", terminalSafe(e.SandboxId)},
		{"recorded", e.CreatedAt.Format(time.RFC3339)},
		{"operation", terminalSafe(e.Operation)},
		{"host", socksAuditTarget(e)},
		{"result", socksAuditResult(e)},
		{"reason", terminalSafe(e.BlockedReason.Or(""))},
		{"detail", terminalSafe(e.Detail.Or(""))},
		{"host key", terminalSafe(e.HostKeyFingerprint.Or(""))},
		{"binding", terminalSafe(e.BindingId.Or(""))},
		{"connection", terminalSafe(e.ConnectionId.Or(""))},
	}
	return writeAuditFields(out, fields)
}
