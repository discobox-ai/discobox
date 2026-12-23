package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

func (a *App) newAuditGetCommand() *cobra.Command {
	var poolID string
	cmd := &cobra.Command{
		Use:   "get DISCOBOX RECORD_ID",
		Short: "Print one audit record in full",
		Long: `Print everything recorded about one audit record, by the ID "audit ls"
reports for it.

The ID says which trail to read: http_<row> is an exchange the pool's proxy
recorded, socks_<row> a SOCKS or SSH event it recorded, dns_<row> a lookup the pool answered, sreq_… an ask for a new value
of a token and how it was answered, and evt_…
either a harness hook or an exec event, both of which the discobox keeps inside
itself.

An http record's headers are shown as the proxy stored them, which is already
redacted: a credential the proxy swapped into the request was never written to
the row. Its body and any upgraded stream are not printed here, because they
are unbounded bytes; the record says which were recorded, and
"audit http --body <id>" prints them.

Every value a discobox wrote is shown as data, with non-printing characters
escaped.`,
		Example: `  discobox admin audit get sbx_1 http_10219
  discobox admin audit get sbx_1 sreq_k4m2p9x7q1w8r3t5`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			recordings, err := a.writeAuditRecord(cmd.Context(), cmd.OutOrStdout(), a.output == "json", client, projectID, poolID, sandboxID, args[1])
			if err != nil {
				return err
			}
			if len(recordings) > 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "recorded bytes: discobox admin audit http --discobox %s --body %s [--part request|stream]\n",
					terminalSafe(sandboxID), terminalSafe(strings.TrimSpace(args[1])))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&poolID, "pool", "", "Pool that recorded an http_, socks_ or dns_ record, when the discobox is gone and cannot name it")
	_ = cmd.RegisterFlagCompletionFunc("pool", a.completePools)
	return cmd
}

// writeAuditRecord writes one audit record in full, by the ID the timeline
// reports for it: `audit get`, and the console's audit screen, which shows
// what that command prints. recordings are the parts of an http record whose
// bytes were kept and are not printed (httpAuditPart*), for the caller to say
// how to read.
func (a *App) writeAuditRecord(ctx context.Context, out io.Writer, asJSON bool, client *apiclientgen.Client, projectID, poolID, sandboxID, recordID string) (recordings []string, err error) {
	recordID = strings.TrimSpace(recordID)
	switch {
	case auditid.IsExchange(recordID):
		return a.printHTTPAuditRecord(ctx, out, asJSON, client, projectID, poolID, sandboxID, recordID)
	case auditid.IsSOCKSEvent(recordID):
		return nil, a.printSOCKSAuditRecord(ctx, out, asJSON, client, projectID, poolID, sandboxID, recordID)
	case auditid.IsDNSQuery(recordID):
		return nil, a.printDNSAuditRecord(ctx, out, asJSON, client, projectID, poolID, sandboxID, recordID)
	case strings.HasPrefix(recordID, "sreq_"):
		return nil, a.printSecretRefreshRecord(ctx, out, asJSON, client, projectID, sandboxID, recordID)
	case strings.HasPrefix(recordID, "evt_"):
		return nil, a.printSandboxTrailRecord(ctx, out, asJSON, client, projectID, sandboxID, recordID)
	default:
		return nil, fmt.Errorf("%q is not an audit record ID: they are written http_<row>, socks_<row>, dns_<row>, sreq_… or evt_…", terminalSafe(recordID))
	}
}

// printHTTPAuditRecord reads one audited exchange from the pool that recorded
// it. The ID is only unique there, and the discobox is what names the pool.
// recordings are the parts the pool kept bytes of — the bodies and an upgraded
// stream — which are unbounded and so not printed here.
func (a *App) printHTTPAuditRecord(ctx context.Context, out io.Writer, asJSON bool, client *apiclientgen.Client, projectID, poolID, sandboxID, recordID string) (recordings []string, err error) {
	id, err := auditid.ParseExchange(recordID)
	if err != nil {
		return nil, err
	}
	pool, err := a.auditRecordPool(ctx, client, projectID, poolID, sandboxID)
	if err != nil {
		return nil, err
	}
	res, err := client.GetHTTPAudit(ctx, apiclientgen.GetHTTPAuditParams{
		ProjectId:  projectID,
		PoolId:     pool,
		ExchangeId: id.String(),
		SandboxId:  apiclientgen.NewOptString(sandboxID),
	})
	if err != nil {
		return nil, err
	}
	detail, err := expectResponse[apimodel.HTTPAuditExchangeDetail](res)
	if err != nil {
		return nil, err
	}
	if asJSON {
		return nil, writeTerminalSafeJSON(out, detail)
	}
	// The method, URL and host are what the discobox sent, and every other
	// value here passed through it or through a service it chose to call
	// (ADR 0130 §6), so each is escaped before it reaches a terminal.
	fields := []auditField{
		{"record", terminalSafe(detail.ID)},
		{"pool", terminalSafe(detail.PoolId)},
		{"discobox", terminalSafe(detail.SandboxId)},
		{"recorded", detail.CreatedAt.Format(time.RFC3339)},
		{"written", auditFieldTime(detail.WrittenAt.Or(time.Time{}))},
		{"method", terminalSafe(detail.Method)},
		{"url", terminalSafe(detail.URL)},
		{"host", terminalSafe(detail.Host)},
		{"status", httpAuditDetailStatus(detail)},
		{"cut", auditRequestLineField(detail.RequestLineTruncated.Or(false))},
		{"duration", (time.Duration(detail.DurationMillis.Or(0)) * time.Millisecond).String()},
		{"secrets", a.auditSecretNames(ctx, client, projectID, detail.SwappedSecretIds)},
		{"raw bindings", terminalSafe(strings.Join(detail.RawBindingIds, ", "))},
		{"gateway", auditFieldPair(detail.AppliedRuleId.Or(""), detail.AppliedPattern.Or(""))},
		{"forwarded to", terminalSafe(detail.ForwardedUrl.Or(""))},
		{"gateway headers", terminalSafe(strings.Join(detail.AppliedHeaders, ", "))},
		{"cache", httpAuditCacheField(detail)},
		{"request body", auditBodyField(detail.RequestBodyRecorded.Or(false), detail.RequestBodyBytes.Or(0), detail.RequestBodyFormat.Or(""), detail.RequestBodyError.Or(""))},
		{"response body", auditBodyField(detail.ResponseBodyRecorded.Or(false), detail.ResponseBytes.Or(0), detail.ResponseBodyFormat.Or(""), detail.ResponseBodyError.Or(""))},
		{"upgrade", httpAuditUpgradeField(detail)},
		{"tokens", httpAuditUsageField(detail.Usage)},
		{"responses", httpAuditResponsesField(detail.Responses)},
	}
	fields = append(fields, httpAuditTunnelFields(detail)...)
	if err := writeAuditFields(out, fields); err != nil {
		return nil, err
	}
	if err := writeAuditHeaders(out, "request headers", detail.RequestHeaders, detail.RequestHeadersTruncated.Or(false)); err != nil {
		return nil, err
	}
	if err := writeAuditHeaders(out, "response headers", detail.ResponseHeaders, detail.ResponseHeadersTruncated.Or(false)); err != nil {
		return nil, err
	}
	if detail.RequestBodyRecorded.Or(false) {
		recordings = append(recordings, httpAuditPartRequest)
	}
	if detail.ResponseBodyRecorded.Or(false) {
		recordings = append(recordings, httpAuditPartResponse)
	}
	if detail.StreamRecorded.Or(false) {
		recordings = append(recordings, httpAuditPartStream)
	}
	return recordings, nil
}

// printSandboxTrailRecord reads one record the discobox keeps inside itself.
// Hooks and exec events are numbered from the same sequence, so an evt_ ID does
// not say which trail it is in; it is in at most one, and both reads are the
// same scope, so both are asked.
func (a *App) printSandboxTrailRecord(ctx context.Context, out io.Writer, asJSON bool, client *apiclientgen.Client, projectID, sandboxID, recordID string) error {
	hooks, hookErr := a.readOneHarnessHook(ctx, client, projectID, sandboxID, recordID)
	if hookErr == nil && len(hooks) > 0 {
		if asJSON {
			return writeTerminalSafeJSON(out, &hooks[0])
		}
		hook := hooks[0]
		fields := []auditField{
			{"record", terminalSafe(hook.ID)},
			{"discobox", terminalSafe(sandboxID)},
			{"recorded", hook.CreatedAt.Format(time.RFC3339)},
			{"terminal", terminalSafe(hook.TerminalId.Or(""))},
			{"provider", terminalSafe(hook.Provider)},
			{"event", terminalSafe(hook.Event)},
		}
		// Shown only when there is one: an absent canonical name is Claude Code
		// having no word for this event (ADR 0146 §3), not a blank field.
		if canonical := hook.CanonicalEvent.Or(""); canonical != "" {
			fields = append(fields, auditField{"canonical", terminalSafe(canonical)})
		}
		fields = append(fields, auditField{"payload", auditJSONField(hook.Payload)})
		return writeAuditFields(out, fields)
	}
	events, eventErr := a.readOneExecEvent(ctx, client, projectID, sandboxID, recordID)
	if eventErr == nil && len(events) > 0 {
		if asJSON {
			return writeTerminalSafeJSON(out, &events[0])
		}
		event := events[0]
		names := newCallerNames(client, projectID)
		names.resolve(ctx, eventCallers(events))
		return writeAuditFields(out, []auditField{
			{"record", terminalSafe(event.ID)},
			{"discobox", terminalSafe(sandboxID)},
			{"recorded", event.CreatedAt.Format(time.RFC3339)},
			{"exec", terminalSafe(event.ExecId.Or(""))},
			{"type", terminalSafe(event.Type)},
			{"caller", names.detail(event.Caller)},
			{"message", terminalSafe(event.Message.Or(""))},
			{"details", auditJSONField(event.Details)},
		})
	}
	// Either read failing is worth reporting as itself: a stopped discobox
	// answers 409, and that is not "no such record".
	if err := errors.Join(hookErr, eventErr); err != nil {
		return err
	}
	return auditRecordNotFound(recordID, sandboxID)
}

func (a *App) readOneHarnessHook(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID, recordID string) ([]apimodel.HarnessHookLog, error) {
	res, err := client.ListHarnessHooks(ctx, apiclientgen.ListHarnessHooksParams{
		ProjectId: projectID,
		SandboxId: sandboxID,
		ID:        apiclientgen.NewOptString(recordID),
		Limit:     apiclientgen.NewOptInt(1),
	})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.HarnessHookLogsResponse](res)
	if err != nil {
		return nil, err
	}
	return body.GetHooks(), nil
}

func (a *App) readOneExecEvent(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID, recordID string) ([]apimodel.SandboxExecEvent, error) {
	res, err := client.ListExecEvents(ctx, apiclientgen.ListExecEventsParams{
		ProjectId: projectID,
		SandboxId: sandboxID,
		ID:        apiclientgen.NewOptString(recordID),
		Limit:     apiclientgen.NewOptInt(1),
	})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.SandboxExecEventsResponse](res)
	if err != nil {
		return nil, err
	}
	return body.GetEvents(), nil
}

// auditSecretNames is the secrets a request carried, each by its ID and the
// name it has now. A record outlives a secret's name and the secret itself, so
// one that cannot be read is shown by its ID alone rather than failing the
// record it is a line of.
func (a *App) auditSecretNames(ctx context.Context, client *apiclientgen.Client, projectID string, ids []string) string {
	named := make([]string, 0, len(ids))
	for _, id := range ids {
		label := terminalSafe(id)
		if res, err := client.GetSecret(ctx, apiclientgen.GetSecretParams{ProjectId: projectID, SecretId: id}); err == nil {
			if secret, err := expectResponse[apimodel.Secret](res); err == nil && secret.Name != "" {
				label += " (" + terminalSafe(secret.Name) + ")"
			}
		}
		named = append(named, label)
	}
	return strings.Join(named, ", ")
}

func auditRecordNotFound(recordID, sandboxID string) error {
	return fmt.Errorf("no audit record %s for discobox %s", terminalSafe(recordID), terminalSafe(sandboxID))
}

// auditField is one labeled line of a record. A field with no value is left
// out: a detail view of forty fields is unreadable if most of them are blank.
type auditField struct {
	label string
	value string
}

func writeAuditFields(out io.Writer, fields []auditField) error {
	width := 0
	for _, field := range fields {
		if field.value != "" && len(field.label) > width {
			width = len(field.label)
		}
	}
	for _, field := range fields {
		if field.value == "" {
			continue
		}
		label := field.label + ":" + strings.Repeat(" ", width-len(field.label)+1)
		lines := strings.Split(field.value, "\n")
		if _, err := fmt.Fprintf(out, "%s%s\n", label, lines[0]); err != nil {
			return err
		}
		for _, line := range lines[1:] {
			if _, err := fmt.Fprintf(out, "%s%s\n", strings.Repeat(" ", width+2), line); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeAuditHeaders prints a header set as the recorder stored it, which is
// already redacted where it mattered. A truncated one says so: the record kept
// only its smallest values.
func writeAuditHeaders(out io.Writer, label string, headers map[string][]string, truncated bool) error {
	if len(headers) == 0 && !truncated {
		return nil
	}
	if truncated {
		label += " (truncated: only the smallest values were kept)"
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	if _, err := fmt.Fprintf(out, "%s:\n", label); err != nil {
		return err
	}
	for _, name := range names {
		if _, err := fmt.Fprintf(out, "  %s: %s\n", terminalSafe(name), terminalSafe(strings.Join(headers[name], ", "))); err != nil {
			return err
		}
	}
	return nil
}

func auditFieldTime(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Format(time.RFC3339)
}

// auditFieldPair joins a value and the thing it matched, when both are there.
func auditFieldPair(value, detail string) string {
	switch {
	case value == "" && detail == "":
		return ""
	case detail == "":
		return terminalSafe(value)
	case value == "":
		return terminalSafe(detail)
	}
	return terminalSafe(value) + " (" + terminalSafe(detail) + ")"
}

// auditRequestLineField says that a refused request's method and URL are not
// whole. Empty, and left out, when they are.
func auditRequestLineField(truncated bool) string {
	if !truncated {
		return ""
	}
	return "the method and URL are longer than the audit keeps, and are cut"
}

func httpAuditDetailStatus(detail *apimodel.HTTPAuditExchangeDetail) string {
	switch {
	case detail.Blocked:
		return "blocked: " + terminalSafe(detail.BlockedReason.Or("refused by policy"))
	case detail.Status == 0:
		return "no response"
	default:
		return strconv.Itoa(detail.Status)
	}
}

func httpAuditCacheField(detail *apimodel.HTTPAuditExchangeDetail) string {
	parts := []string{}
	switch {
	case detail.CacheHit.Or(false):
		parts = append(parts, "hit")
	case detail.CacheStored.Or(false):
		parts = append(parts, "stored")
	}
	if key := detail.CacheKey.Or(""); key != "" {
		parts = append(parts, "key "+terminalSafe(key))
	}
	if err := detail.CacheError.Or(""); err != "" {
		parts = append(parts, "error: "+terminalSafe(err))
	}
	return strings.Join(parts, ", ")
}

func httpAuditUpgradeField(detail *apimodel.HTTPAuditExchangeDetail) string {
	if !detail.Upgrade.Or(false) {
		return ""
	}
	parts := []string{terminalSafe(detail.UpgradeType.Or("upgraded"))}
	parts = append(parts, fmt.Sprintf("%d bytes sent, %d received", detail.UpgradeC2sBytes.Or(0), detail.UpgradeS2cBytes.Or(0)))
	if detail.UpgradeInspected.Or(false) {
		parts = append(parts, fmt.Sprintf("messages inspected for credentials, %d bytes reached the upstream", detail.UpgradeC2sSentBytes.Or(0)))
	}
	if detail.StreamRecorded.Or(false) {
		parts = append(parts, "stream recorded as "+terminalSafe(detail.StreamFormat.Or("framed")))
	}
	if dropped := detail.StreamDroppedChunks.Or(0); dropped > 0 {
		parts = append(parts, fmt.Sprintf("%d chunks dropped under load (%d bytes)", dropped, detail.StreamDroppedBytes.Or(0)))
	}
	return strings.Join(parts, ", ")
}

// httpAuditTunnelFields describe a passthrough tunnel's row (ADR
// 26-10-31-819 §4): what the proxy saw from outside a CONNECT it spliced
// unread. None for a row that is no tunnel's.
func httpAuditTunnelFields(detail *apimodel.HTTPAuditExchangeDetail) []auditField {
	t, ok := detail.Tunnel.Get()
	if !ok {
		return nil
	}
	passthrough := terminalSafe(t.Phase) + " " + terminalSafe(t.ID) + ", not intercepted: nothing inside was read"
	var hello string
	if t.TLS.Or(false) {
		parts := []string{"TLS"}
		if name := t.ServerName.Or(""); name != "" {
			parts = append(parts, "server name "+terminalSafe(name))
		}
		if t.ServerNameMismatch.Or(false) {
			parts = append(parts, "which is not the CONNECT's host")
		}
		if len(t.Alpn) > 0 {
			parts = append(parts, "ALPN "+terminalSafe(strings.Join(t.Alpn, ", ")))
		}
		if len(t.TlsVersions) > 0 {
			parts = append(parts, "offering "+terminalSafe(strings.Join(t.TlsVersions, ", ")))
		}
		hello = strings.Join(parts, "; ")
	} else if t.Phase == "open" {
		hello = "not a TLS ClientHello, or none in time"
	}
	var carried string
	if t.Phase == "close" {
		carried = fmt.Sprintf("%d bytes sent, %d received", t.C2sBytes.Or(0), t.S2cBytes.Or(0))
		if by := t.ClosedBy.Or(""); by != "" {
			carried += ", ended by the " + terminalSafe(by)
		}
	}
	return []auditField{
		{"passthrough", passthrough},
		{"passthrough entry", terminalSafe(t.Entry.Or(""))},
		{"dialed", terminalSafe(t.DialedAddress.Or(""))},
		{"upstream proxy", terminalSafe(t.UpstreamProxy.Or(""))},
		{"client hello", hello},
		{"carried", carried},
		{"tunnel error", terminalSafe(t.Error.Or(""))},
	}
}

// auditBodyField says whether a body can be read, how big it was, and why it is
// not whole when the recorder said so.
func auditBodyField(recorded bool, bytes int64, format, recordError string) string {
	parts := []string{}
	if bytes > 0 || recorded {
		parts = append(parts, fmt.Sprintf("%d bytes", bytes))
	}
	switch {
	case recorded && format != "":
		parts = append(parts, "recorded as "+terminalSafe(format))
	case recorded:
		parts = append(parts, "recorded")
	case bytes > 0:
		parts = append(parts, "not recorded")
	}
	if recordError != "" {
		parts = append(parts, "error: "+terminalSafe(recordError))
	}
	return strings.Join(parts, ", ")
}

// indentAuditJSON is a payload a discobox wrote, laid out to be read. What is
// not valid JSON is printed as the bytes it is: the trail's job is to show what
// was recorded, not what it should have been. Laying out writes each value on
// a line of its own as deep as it is nested, so a box's small, deeply nested
// document would grow by its depth times its values; one that would pass
// auditBodyShown laid out is printed as recorded, and note says so.
func indentAuditJSON(raw []byte) (text, note string) {
	if !json.Valid(raw) {
		return string(raw), ""
	}
	if indentedSize(string(raw), auditBodyShown) > auditBodyShown {
		return string(raw), fmt.Sprintf("… shown as recorded: laid out, it would pass %d bytes.", auditBodyShown)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, raw, "", "  "); err != nil {
		return string(raw), ""
	}
	return indented.String(), ""
}

// auditJSONField is a payload laid out by indentAuditJSON for a field, with
// its note, if any, under it.
func auditJSONField(raw []byte) string {
	text, note := indentAuditJSON(raw)
	text = terminalSafeMultiline(text)
	if note != "" {
		text += "\n\n" + note
	}
	return text
}

// indentedSize is an upper bound on the size of valid JSON re-indented two
// spaces a level, found in one pass without writing it: the text itself less
// the whitespace between its tokens, which indenting drops, plus, for each
// line break indenting adds, the break and its indent, and the space after
// each colon. A document already indented so counts as what it is, not twice.
// Whitespace after the last token is counted as it is: indenting keeps it.
// It stops counting once past limit: all a caller needs to know then is that
// the layout would not fit.
func indentedSize(content string, limit int) int {
	size, depth, inString, escaped := len(content), 0, false, false
	tokens := strings.TrimRight(content, " \t\n\r")
	for i := 0; i < len(tokens) && size <= limit; i++ {
		c := tokens[i]
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			size--
		case c == '{' || c == '[':
			depth++
			size += 1 + 2*depth
		case c == '}' || c == ']':
			depth--
			size += 1 + 2*depth
		case c == ',':
			size += 1 + 2*depth
		case c == ':':
			size++
		}
	}
	return size
}
