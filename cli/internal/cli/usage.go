package cli

import (
	"fmt"
	"math"
	"strings"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/modelusage"
)

// sandboxModelUsage is a discobox's model tokens as the server keeps them,
// false when no pool has reported any.
func sandboxModelUsage(sandbox apimodel.Sandbox) (apimodel.SandboxModelUsage, bool) {
	return sandbox.Usage.Get()
}

// tokenTotals is a summed count's tokens.
func tokenTotals(total apimodel.TokenTotals) modelusage.Counts {
	return modelusage.Counts{
		Input:      total.InputTokens,
		CacheRead:  total.CacheReadTokens,
		CacheWrite: total.CacheWriteTokens,
		Output:     total.OutputTokens,
		Reasoning:  total.ReasoningTokens,
	}
}

// sandboxTokensColumn is every token a discobox's model responses processed,
// as formatTokens spells it (ADR 26-12-01-953 §7). It is "-" until a pool has
// reported a count, never 0, which would claim the discobox used nothing.
func sandboxTokensColumn(sandbox apimodel.Sandbox) string {
	usage, ok := sandboxModelUsage(sandbox)
	if !ok {
		return "-"
	}
	return formatTokens(tokenTotals(usage.Total))
}

// sandboxTaskColumn is the tokens since the discobox's latest send, "-" for a
// discobox nothing was sent to.
func sandboxTaskColumn(sandbox apimodel.Sandbox) string {
	usage, ok := sandboxModelUsage(sandbox)
	if !ok {
		return "-"
	}
	task, ok := usage.Task.Get()
	if !ok {
		return "-"
	}
	return formatTokens(tokenTotals(task.Total))
}

// formatTokens is the tokens processed, compact, followed by the share of them
// that were cache reads: "41.2M (93% cached)". The share is what tells a
// conversation re-sent whole, read back from the cache, from fresh work.
func formatTokens(counts modelusage.Counts) string {
	processed := counts.Processed()
	if processed <= 0 {
		return "0"
	}
	return fmt.Sprintf("%s (%d%% cached)", formatTokenCount(processed), counts.CacheRead*100/processed)
}

// formatTokenCount is a token count in decimal units, as providers count
// them: 950, 41.2K, 3.0M, 1.2B.
func formatTokenCount(value int64) string {
	// Divided until it would print under 1000.0, so 999,960 is 1.0M rather
	// than 1000.0K.
	scaled, exp := float64(value), -1
	for scaled >= 999.95 && exp < 3 {
		scaled /= 1000
		exp++
	}
	if exp < 0 {
		return fmt.Sprintf("%d", value)
	}
	return fmt.Sprintf("%.1f%c", scaled, "KMBT"[exp])
}

// secretPlanColumn is the subscription plan windows the newest response that
// spent a secret reported: each window's share used and when it resets, then
// how old the observation is, since it is only as fresh as the last response
// that carried it. "-" for a secret no response reported a plan for.
func secretPlanColumn(secret apimodel.Secret, now time.Time) string {
	plan, ok := secret.PlanUsage.Get()
	if !ok || len(plan.Windows) == 0 {
		return "-"
	}
	windows := make([]string, 0, len(plan.Windows))
	for _, window := range plan.Windows {
		windows = append(windows, formatPlanWindow(window, now))
	}
	return terminalSafe(strings.Join(windows, ", ") + " · " + formatRelativeTime(now, plan.ObservedAt))
}

// formatPlanWindow is one plan window: "5h 42% resets 2h13m".
func formatPlanWindow(window apimodel.PlanWindow, now time.Time) string {
	text := fmt.Sprintf("%s %d%%", window.Name, int(math.Round(window.Utilization*100)))
	if resets, ok := window.ResetsAt.Get(); ok && resets.After(now) {
		text += " resets " + formatUntil(resets.Sub(now))
	}
	return text
}

// formatUntil is a duration to come, to the minute: 45m, 2h13m, 3d4h.
func formatUntil(d time.Duration) string {
	minutes := int64(d.Round(time.Minute) / time.Minute)
	switch {
	case minutes < 1:
		return "<1m"
	case minutes < 60:
		return fmt.Sprintf("%dm", minutes)
	case minutes < 24*60:
		return fmt.Sprintf("%dh%dm", minutes/60, minutes%60)
	}
	return fmt.Sprintf("%dd%dh", minutes/(24*60), minutes%(24*60)/60)
}

// httpAuditUsageCounts is an audit record's tokens.
func httpAuditUsageCounts(usage apimodel.HTTPAuditUsage) modelusage.Counts {
	return modelusage.Counts{
		Input:      usage.InputTokens.Or(0),
		CacheRead:  usage.CacheReadTokens.Or(0),
		CacheWrite: usage.CacheWriteTokens.Or(0),
		Output:     usage.OutputTokens.Or(0),
		Reasoning:  usage.ReasoningTokens.Or(0),
	}
}

// httpAuditTokens is an audited exchange's tokens in the http table: the
// tokens a recorded response processed, or its state while there are none to
// show. "-" for an exchange on no route a harness declared a usage format for.
func httpAuditTokens(opt apiclientgen.OptHTTPAuditUsage) string {
	usage, ok := opt.Get()
	if !ok {
		return "-"
	}
	if usage.State != "recorded" {
		return terminalSafe(usage.State)
	}
	return formatTokens(httpAuditUsageCounts(usage))
}

// httpAuditUsageField is one record's tokens in full: the model, each kind of
// token, or why there are none.
func httpAuditUsageField(opt apiclientgen.OptHTTPAuditUsage) string {
	usage, ok := opt.Get()
	if !ok {
		return ""
	}
	return formatAuditUsage(usage)
}

func formatAuditUsage(usage apimodel.HTTPAuditUsage) string {
	parts := []string{terminalSafe(usage.State)}
	if model := usage.Model.Or(""); model != "" {
		parts = append(parts, terminalSafe(model))
	}
	if usage.State == "recorded" {
		c := httpAuditUsageCounts(usage)
		parts = append(parts, fmt.Sprintf("%d input, %d cache read, %d cache write, %d output", c.Input, c.CacheRead, c.CacheWrite, c.Output))
		if c.Reasoning > 0 {
			parts = append(parts, fmt.Sprintf("%d of it reasoning", c.Reasoning))
		}
	}
	if reason := usage.Reason.Or(""); reason != "" {
		parts = append(parts, terminalSafe(reason))
	}
	return strings.Join(parts, ", ")
}

// httpAuditResponsesField is the model responses a WebSocket connection
// carried, one a line, by their position in its recording.
func httpAuditResponsesField(responses []apimodel.HTTPAuditWebSocketResponse) string {
	lines := make([]string, 0, len(responses))
	for _, response := range responses {
		lines = append(lines, fmt.Sprintf("#%d %s %s", response.Position, response.CreatedAt.Format(time.RFC3339), formatAuditUsage(response.Usage)))
	}
	return strings.Join(lines, "\n")
}
