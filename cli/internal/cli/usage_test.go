package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/modelusage"
)

func TestFormatTokenCount(t *testing.T) {
	for value, want := range map[int64]string{
		0:             "0",
		950:           "950",
		1000:          "1.0K",
		41_234:        "41.2K",
		999_960:       "1.0M",
		41_200_000:    "41.2M",
		3_000_000_000: "3.0B",
	} {
		if got := formatTokenCount(value); got != want {
			t.Errorf("formatTokenCount(%d) = %q, want %q", value, got, want)
		}
	}
}

func TestFormatTokensShowsTheCachedShare(t *testing.T) {
	got := formatTokens(modelusage.Counts{Input: 1_000_000, CacheRead: 38_316_000, CacheWrite: 1_500_000, Output: 384_000, Reasoning: 100_000})
	if want := "41.2M (93% cached)"; got != want {
		t.Fatalf("formatTokens = %q, want %q", got, want)
	}
	if got := formatTokens(modelusage.Counts{}); got != "0" {
		t.Fatalf("formatTokens of nothing = %q, want 0", got)
	}
}

// TOKENS and TASK are a discobox's tokens in all and since its latest send,
// and "-" where nothing was counted, never 0.
func TestWriteSandboxesTableShowsEachDiscoboxsTokens(t *testing.T) {
	app := &App{output: "table"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	counted := sandboxRuntime("sandbox-1", "alpha", "")
	counted = strings.TrimSuffix(counted, "}") + `,"usage":{` +
		`"models":[{"model":"claude-opus-5-5","requests":3,"inputTokens":100,"cacheReadTokens":9000,"cacheWriteTokens":400,"outputTokens":500,"reasoningTokens":0}],` +
		`"total":{"requests":3,"inputTokens":100,"cacheReadTokens":9000,"cacheWriteTokens":400,"outputTokens":500,"reasoningTokens":0},` +
		`"task":{"since":"2026-01-01T00:00:00Z","start":"2026-01-01T00:00:00Z","models":[],"total":{"requests":1,"inputTokens":20,"cacheReadTokens":0,"cacheWriteTokens":0,"outputTokens":30,"reasoningTokens":0}},` +
		`"reportedAt":"2026-01-01T00:00:30Z"}}`
	var withUsage, without apimodel.Sandbox
	if err := withUsage.UnmarshalJSON([]byte(counted)); err != nil {
		t.Fatalf("decode counted: %v", err)
	}
	if err := without.UnmarshalJSON([]byte(sandboxRuntime("sandbox-2", "beta", ""))); err != nil {
		t.Fatalf("decode uncounted: %v", err)
	}
	if err := app.writeSandboxes(cmd, []apimodel.Sandbox{withUsage, without}, nil, false); err != nil {
		t.Fatalf("writeSandboxes: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	tokensAt, taskAt := strings.Index(lines[0], "TOKENS"), strings.Index(lines[0], "TASK")
	if tokensAt < 0 || taskAt < 0 {
		t.Fatalf("sandboxes output = %q, want TOKENS and TASK columns", out.String())
	}
	cells := map[string][2]string{}
	for _, line := range lines[1:] {
		cells[strings.Fields(line)[0]] = [2]string{strings.TrimSpace(line[tokensAt:taskAt]), strings.Fields(line[taskAt:])[0]}
	}
	if got, want := cells["sandbox-1"], [2]string{"10.0K (90% cached)", "50"}; got[0] != want[0] || !strings.HasPrefix(got[1], want[1]) {
		t.Fatalf("sandbox-1 TOKENS, TASK = %q, want %q\n%s", got, want, out.String())
	}
	if got := cells["sandbox-2"]; got[0] != "-" || got[1] != "-" {
		t.Fatalf("sandbox-2 TOKENS, TASK = %q, want -\n%s", got, out.String())
	}
}

func TestSecretPlanColumn(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	secret := apimodel.Secret{PlanUsage: apiclientgen.NewOptSecretPlan(apimodel.SecretPlan{
		ObservedAt: now.Add(-4 * time.Minute),
		Windows: []apimodel.PlanWindow{
			{Name: "5h", Utilization: 0.42, ResetsAt: apiclientgen.NewOptDateTime(now.Add(2*time.Hour + 13*time.Minute))},
			{Name: "7d", Utilization: 0.9},
		},
	})}
	if got, want := secretPlanColumn(secret, now), "5h 42% resets 2h13m, 7d 90% · 4 minutes ago"; got != want {
		t.Fatalf("secretPlanColumn = %q, want %q", got, want)
	}
	if got := secretPlanColumn(apimodel.Secret{}, now); got != "-" {
		t.Fatalf("secretPlanColumn of a secret with none = %q, want -", got)
	}
}

func TestHTTPAuditTokens(t *testing.T) {
	if got := httpAuditTokens(apiclientgen.OptHTTPAuditUsage{}); got != "-" {
		t.Fatalf("tokens of an undeclared exchange = %q", got)
	}
	pending := apiclientgen.NewOptHTTPAuditUsage(apimodel.HTTPAuditUsage{State: "pending"})
	if got := httpAuditTokens(pending); got != "pending" {
		t.Fatalf("tokens of a pending exchange = %q", got)
	}
	recorded := apimodel.HTTPAuditUsage{State: "recorded", Model: apiclientgen.NewOptString("claude-opus-5-5"),
		InputTokens: apiclientgen.NewOptInt64(12), CacheReadTokens: apiclientgen.NewOptInt64(4000), CacheWriteTokens: apiclientgen.NewOptInt64(300), OutputTokens: apiclientgen.NewOptInt64(57)}
	if got, want := httpAuditTokens(apiclientgen.NewOptHTTPAuditUsage(recorded)), "4.4K (91% cached)"; got != want {
		t.Fatalf("tokens of a recorded exchange = %q, want %q", got, want)
	}
	if got, want := formatAuditUsage(recorded), "recorded, claude-opus-5-5, 12 input, 4000 cache read, 300 cache write, 57 output"; got != want {
		t.Fatalf("formatAuditUsage = %q, want %q", got, want)
	}
}

// A discobox's tokens carry the logins its responses reported plan windows
// for, whose windows the console then takes from each secret.
func TestToTUITokensCarriesTheLogins(t *testing.T) {
	sandbox := apimodel.Sandbox{Usage: apiclientgen.NewOptSandboxModelUsage(apimodel.SandboxModelUsage{
		Total:         apimodel.TokenTotals{Requests: 1, InputTokens: 10},
		PlanSecretIds: []string{"sec_1"},
	})}
	tokens := toTUITokens(sandbox)
	if !tokens.Known || tokens.Total.Input != 10 || len(tokens.LoginIDs) != 1 || tokens.LoginIDs[0] != "sec_1" || tokens.Task != nil {
		t.Fatalf("tokens = %+v", tokens)
	}
	secret := apimodel.Secret{ID: "sec_1", PlanUsage: apiclientgen.NewOptSecretPlan(apimodel.SecretPlan{
		ObservedAt: time.Now(), Windows: []apimodel.PlanWindow{{Name: "5h", Utilization: 0.5}},
	})}
	if plan, ok := tuiSecretPlan(secret); !ok || len(plan.Windows) != 1 || plan.Windows[0].Utilization != 0.5 {
		t.Fatalf("tuiSecretPlan = %+v, %v", plan, ok)
	}
	if _, ok := tuiSecretPlan(apimodel.Secret{ID: "sec_2"}); ok {
		t.Fatalf("a secret with no plan has one")
	}
}
