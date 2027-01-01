package pools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func usageEntry(sandboxID, seriesID string, models ...serverapi.ModelTokenCounts) serverapi.SandboxResourceConsumption {
	return serverapi.SandboxResourceConsumption{
		SandboxId: sandboxID,
		Models: serverapi.NewOptSandboxModelUsageReport(serverapi.SandboxModelUsageReport{
			SeriesId: serverapi.NewOptString(seriesID),
			Models:   models,
		}),
	}
}

func reportUsage(t *testing.T, svc *Service, poolID string, at time.Time, entries ...serverapi.SandboxResourceConsumption) {
	t.Helper()
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: poolID})
	if err := svc.ReportPoolResources(ctx, poolID, services.ReportPoolResourcesBody{
		Report:    serverapi.PoolResourceReport{ReportedAt: at, Storage: serverapi.PoolStorageUsage{Root: "/var/lib/discobox"}},
		Sandboxes: entries,
	}); err != nil {
		t.Fatalf("report resources: %v", err)
	}
}

func sandboxUsage(t *testing.T, svc *Service, sandboxID string) (modelusage.Usage, *model.Sandbox) {
	t.Helper()
	sandbox, err := svc.store.GetSandbox(context.Background(), "project-1", sandboxID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	var usage modelusage.Usage
	if stored := storedUsage(t, svc, sandboxID); len(stored) > 0 {
		if err := json.Unmarshal(stored, &usage); err != nil {
			t.Fatalf("decode usage %s: %v", stored, err)
		}
	}
	return usage, sandbox
}

// storedUsage is the usage document the store holds for a sandbox, empty when
// it has none.
func storedUsage(t *testing.T, svc *Service, sandboxID string) model.RawJSON {
	t.Helper()
	totals, err := svc.store.SandboxModelUsageTotals(context.Background(), sandboxID)
	if err != nil {
		t.Fatalf("read usage: %v", err)
	}
	return totals[sandboxID]
}

// A sandbox's total is the latest running total of each series its pools
// reported, summed: a report replaces its own series' figure, never adds to
// it, and a new series (a pool rebuilt, or the sandbox moved) adds to the
// old one rather than starting the total again.
func TestReportedModelUsageSumsTheLatestOfEachSeries(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	at := time.Now().UTC().Truncate(time.Second)
	opus := func(requests, input, cacheRead, output int64) serverapi.ModelTokenCounts {
		return serverapi.ModelTokenCounts{Model: "claude-opus-5-5", Requests: requests, InputTokens: input, CacheReadTokens: cacheRead, OutputTokens: output}
	}

	reportUsage(t, svc, "pool-a", at, usageEntry("sandbox-a", "series-1", opus(1, 10, 100, 5)))
	reportUsage(t, svc, "pool-a", at.Add(30*time.Second), usageEntry("sandbox-a", "series-1", opus(3, 30, 900, 20)))
	usage, _ := sandboxUsage(t, svc, "sandbox-a")
	if usage.Total.Requests != 3 || usage.Total.Input != 30 || usage.Total.CacheRead != 900 {
		t.Fatalf("total after two reports of one series = %+v, want the latest report's", usage.Total)
	}
	// The tokens are not stored twice: the resource entry is without them.
	if resources := reportsOf(t, svc, "sandbox-a").Resources.Resources; strings.Contains(string(resources), "claude-opus-5-5") {
		t.Fatalf("resources carry the model tokens: %s", resources)
	}

	reportUsage(t, svc, "pool-a", at.Add(time.Minute), usageEntry("sandbox-a", "series-2", opus(1, 7, 0, 2),
		serverapi.ModelTokenCounts{Model: "claude-haiku-5-5", Requests: 2, InputTokens: 4, OutputTokens: 1}))
	usage, _ = sandboxUsage(t, svc, "sandbox-a")
	if len(usage.Models) != 2 || usage.Models[0].Model != "claude-haiku-5-5" || usage.Models[1].Model != "claude-opus-5-5" {
		t.Fatalf("models = %+v, want haiku and opus", usage.Models)
	}
	if got := usage.Models[1]; got.Requests != 4 || got.Input != 37 || got.Output != 22 {
		t.Fatalf("opus summed over two series = %+v, want 4 requests, 37 input, 22 output", got)
	}
	if usage.Total.Requests != 6 || !usage.ReportedAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("total = %+v at %v", usage.Total, usage.ReportedAt)
	}

	// A report is its series' whole total: a model it no longer names, whose
	// records the proxy cleared, leaves that series, and the other series
	// keeps its own.
	reportUsage(t, svc, "pool-a", at.Add(2*time.Minute), usageEntry("sandbox-a", "series-2", opus(1, 7, 0, 2)))
	usage, _ = sandboxUsage(t, svc, "sandbox-a")
	if len(usage.Models) != 1 || usage.Models[0].Model != "claude-opus-5-5" || usage.Total.Requests != 4 {
		t.Fatalf("models after haiku left series-2 = %+v, total %+v", usage.Models, usage.Total)
	}
	reportUsage(t, svc, "pool-a", at.Add(3*time.Minute), usageEntry("sandbox-a", "series-2"))
	usage, _ = sandboxUsage(t, svc, "sandbox-a")
	if usage.Total.Requests != 3 || usage.Total.Input != 30 {
		t.Fatalf("total after series-2 emptied = %+v, want series-1's alone", usage.Total)
	}
}

// A pool cannot write tokens onto a sandbox it does not host, and a report
// with no tokens leaves the usage absent, which is what says none were
// counted.
func TestReportedModelUsageIsTheHostingPoolsOnly(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	at := time.Now().UTC().Truncate(time.Second)
	reportUsage(t, svc, "pool-a", at,
		usageEntry("sandbox-b", "series-1", serverapi.ModelTokenCounts{Model: "m", Requests: 1, InputTokens: 1}),
		serverapi.SandboxResourceConsumption{SandboxId: "sandbox-a"})
	for _, id := range []string{"sandbox-a", "sandbox-b"} {
		if stored := storedUsage(t, svc, id); len(stored) != 0 {
			t.Fatalf("%s usage = %s, want none", id, stored)
		}
	}
}

// The task is the latest report's, and the reported plan windows land on the
// secret that spent them, an older observation never replacing a newer one.
// Only a secret delivered to the sandbox takes them: another of the
// project's, or one of no project, is not the pool's to write.
func TestReportedTaskAndPlans(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := context.Background()
	for _, id := range []string{"secret-1", "secret-undelivered"} {
		if err := svc.store.CreateSecret(ctx, &model.Secret{ID: id, ProjectID: "project-1", Name: id, Type: model.SecretTypeOAuth}); err != nil {
			t.Fatalf("create secret: %v", err)
		}
	}
	if err := svc.store.CreateSandboxSecret(ctx, &model.SandboxSecret{ID: "assignment-1", ProjectID: "project-1", SandboxID: "sandbox-a",
		SecretID: "secret-1", EnvName: "CLAUDE_CODE_OAUTH_TOKEN", Sentinel: "sentinel-1"}); err != nil {
		t.Fatalf("deliver secret: %v", err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	since := at.Add(-10 * time.Minute)
	entry := func(observed time.Time, utilization float64) serverapi.SandboxResourceConsumption {
		e := usageEntry("sandbox-a", "series-1", serverapi.ModelTokenCounts{Model: "m", Requests: 2, InputTokens: 50, OutputTokens: 5})
		e.Models.Value.Task = serverapi.NewOptSandboxTaskUsageReport(serverapi.SandboxTaskUsageReport{
			Since: since, Start: since,
			Models: []serverapi.ModelTokenCounts{{Model: "m", Requests: 1, InputTokens: 20, OutputTokens: 2}},
		})
		e.Models.Value.Plans = []serverapi.SandboxPlanReport{
			{SecretId: "secret-1", ObservedAt: observed, Windows: []serverapi.PlanWindow{{Name: "5h", Utilization: utilization}}},
			{SecretId: "secret-elsewhere", ObservedAt: observed, Windows: []serverapi.PlanWindow{{Name: "5h", Utilization: 1}}},
			{SecretId: "secret-undelivered", ObservedAt: observed, Windows: []serverapi.PlanWindow{{Name: "5h", Utilization: 1}}},
		}
		return e
	}
	reportUsage(t, svc, "pool-a", at, entry(at.Add(-time.Minute), 0.4))
	usage, _ := sandboxUsage(t, svc, "sandbox-a")
	if usage.Task == nil || !usage.Task.Since.Equal(since) || usage.Task.Total.Input != 20 || usage.Task.Total.Requests != 1 {
		t.Fatalf("task = %+v, want the reported one with its total", usage.Task)
	}

	// An older observation of the same account, such as another pool's, does not win.
	reportUsage(t, svc, "pool-a", at.Add(30*time.Second), entry(at.Add(-5*time.Minute), 0.1))
	plan, err := svc.store.SecretPlan(ctx, "project-1", "secret-1")
	if err != nil || plan == nil {
		t.Fatalf("secret plan = %v, %v", plan, err)
	}
	if len(plan.Windows) != 1 || plan.Windows[0].Utilization != 0.4 || !plan.ObservedAt.Equal(at.Add(-time.Minute)) {
		t.Fatalf("plan = %+v, want the newer observation's 0.4", plan)
	}
	reportUsage(t, svc, "pool-a", at.Add(time.Minute), entry(at, 0.6))
	if plan, _ = svc.store.SecretPlan(ctx, "project-1", "secret-1"); plan.Windows[0].Utilization != 0.6 {
		t.Fatalf("plan = %+v, want the newest observation's 0.6", plan)
	}
	plans, err := svc.store.SecretPlans(ctx, "project-1")
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans = %v, %v; want only the secret delivered to the sandbox", plans, err)
	}

	// The plan is the account's, on its secret: the sandbox's usage names its
	// login, the delivered secret alone, and carries no windows.
	usage, _ = sandboxUsage(t, svc, "sandbox-a")
	stored := storedUsage(t, svc, "sandbox-a")
	if strings.Contains(string(stored), "windows") || len(usage.PlanSecretIDs) != 1 || usage.PlanSecretIDs[0] != "secret-1" {
		t.Fatalf("the sandbox's usage = %s, want its login named and no windows", stored)
	}

	// The tokens go with their sandbox, and the plan with its secret.
	if err := svc.store.DeleteSandbox(ctx, "project-1", "sandbox-a"); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}
	if err := svc.store.DeleteSecret(ctx, "project-1", "secret-1"); err != nil {
		t.Fatalf("delete secret: %v", err)
	}
	var left int64
	if err := svc.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Model(&model.SandboxModelUsage{}).Count(&left).Error
	}); err != nil || left != 0 {
		t.Fatalf("model usage rows left = %d, %v", left, err)
	}
	if stored := storedUsage(t, svc, "sandbox-a"); stored != nil {
		t.Fatalf("usage left after the sandbox's delete = %s", stored)
	}
	if plan, _ = svc.store.SecretPlan(ctx, "project-1", "secret-1"); plan != nil {
		t.Fatalf("plan after its secret's delete = %+v", plan)
	}
}

// The stored usage reads back through the API's projection.
func TestReportedModelUsageSurvivesTheAPIProjection(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	reportUsage(t, svc, "pool-a", time.Now().UTC(), usageEntry("sandbox-a", "series-1", serverapi.ModelTokenCounts{Model: "m", Requests: 1, InputTokens: 3}))
	_, sandbox := sandboxUsage(t, svc, "sandbox-a")
	got, err := services.SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, storedUsage(t, svc, "sandbox-a"), services.SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	usage, ok := got.Usage.Get()
	if !ok || usage.Total.InputTokens != 3 || usage.Total.Requests != 1 || len(usage.Models) != 1 {
		t.Fatalf("usage = %+v (set %v), want the total", usage, ok)
	}
	// Every field the server keeps is the contract's: nothing is carried
	// as a field the schema does not name.
	if len(usage.AdditionalProps) != 0 || len(usage.Total.AdditionalProps) != 0 {
		t.Fatalf("usage carries fields the schema does not name: %v, %v", usage.AdditionalProps, usage.Total.AdditionalProps)
	}
}

// A usage document stored under an older shape, or one that cannot be read,
// never fails the read of its sandbox: the first is served with every field
// the schema requires, the second as no usage.
func TestAStoredUsageOfAnOlderShapeStillServes(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	reportUsage(t, svc, "pool-a", time.Now().UTC(), usageEntry("sandbox-a", "series-1", serverapi.ModelTokenCounts{Model: "m", Requests: 1, InputTokens: 3}))
	_, sandbox := sandboxUsage(t, svc, "sandbox-a")

	got, err := services.SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, model.RawJSON(`{"models":[{"model":"m","requests":1}]}`), services.SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI of an older document: %v", err)
	}
	if usage, ok := got.Usage.Get(); !ok || len(usage.Models) != 1 || usage.Total.Requests != 1 {
		t.Fatalf("usage = %+v (set %v), want the older document served whole", usage, ok)
	}

	got, err = services.SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, model.RawJSON(`["not an object"]`), services.SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI of an unreadable document: %v", err)
	}
	if _, ok := got.Usage.Get(); ok {
		t.Fatalf("an unreadable usage document was served")
	}
}

// A report that empties a sandbox's only series, with no task, clears the
// usage it held: the box no longer shows tokens its proxy no longer counts.
func TestReportedModelUsageClearsWhenItsSeriesEmpties(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	at := time.Now().UTC().Truncate(time.Second)
	reportUsage(t, svc, "pool-a", at, usageEntry("sandbox-a", "series-1", serverapi.ModelTokenCounts{Model: "m", Requests: 1, InputTokens: 3}))
	if stored := storedUsage(t, svc, "sandbox-a"); len(stored) == 0 {
		t.Fatal("no usage after the first report")
	}
	reportUsage(t, svc, "pool-a", at.Add(30*time.Second), usageEntry("sandbox-a", "series-1"))
	_, sandbox := sandboxUsage(t, svc, "sandbox-a")
	got, err := services.SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, storedUsage(t, svc, "sandbox-a"), services.SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	if usage, ok := got.Usage.Get(); ok {
		t.Fatalf("usage served after its only series emptied = %+v, want none", usage)
	}
}

// A report that arrives after its sandbox's delete has committed writes
// nothing: the delete took the usage rows, and none come back under a sandbox
// that is gone. This is the sequential case; a report racing the delete is
// store's TestModelUsageReportRacingTheSandboxsDeleteWritesNoRows, on Postgres.
func TestReportedModelUsageAfterTheSandboxsDeleteWritesNoRows(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := context.Background()
	if err := svc.store.DeleteSandbox(ctx, "project-1", "sandbox-a"); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}
	err := svc.store.RecordSandboxModelUsage(ctx, "project-1", "pool-a", "sandbox-a", store.SandboxModelUsageReport{
		SeriesID: "series-1", Models: []modelusage.ModelCounts{{Model: "m", Requests: 1}}, ReportedAt: time.Now().UTC(),
	})
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("record after delete = %v, want ErrNotFound", err)
	}
	var left int64
	if err := svc.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Model(&model.SandboxModelUsage{}).Count(&left).Error
	}); err != nil || left != 0 {
		t.Fatalf("model usage rows after a report of a deleted sandbox = %d, %v", left, err)
	}
}

// A usage write that fails does not fail the report: that sandbox's
// resources, and every later sandbox's, are still stored.
func TestAFailedModelUsageWriteKeepsTheReportsResources(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := context.Background()
	if err := svc.store.CreateSandbox(ctx, &model.Sandbox{
		ID: "sandbox-c", ProjectID: "project-1", PoolID: "pool-a", CreatedByUserID: "user-1", Name: "sandbox-c",
	}); err != nil {
		t.Fatalf("create sandbox-c: %v", err)
	}
	// Without its table every usage write fails.
	if err := svc.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Migrator().DropTable(&model.SandboxModelUsage{})
	}); err != nil {
		t.Fatalf("drop the usage table: %v", err)
	}
	reportUsage(t, svc, "pool-a", time.Now().UTC(),
		usageEntry("sandbox-a", "series-1", serverapi.ModelTokenCounts{Model: "m", Requests: 1, InputTokens: 3}),
		serverapi.SandboxResourceConsumption{SandboxId: "sandbox-c"})
	for _, id := range []string{"sandbox-a", "sandbox-c"} {
		if len(reportsOf(t, svc, id).Resources.Resources) == 0 {
			t.Fatalf("%s resources not stored after a failed usage write", id)
		}
	}
}

// A plan observation dated well ahead of the server's clock is skipped: a
// pool sends its last observation again on every report, so one kept (or
// taken as now) would win over every other pool's until its time came.
func TestAPlanObservedFarInTheFutureIsSkipped(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := context.Background()
	if err := svc.store.CreateSecret(ctx, &model.Secret{ID: "secret-1", ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth}); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	if err := svc.store.CreateSandboxSecret(ctx, &model.SandboxSecret{ID: "assignment-1", ProjectID: "project-1", SandboxID: "sandbox-a",
		SecretID: "secret-1", EnvName: "CLAUDE_CODE_OAUTH_TOKEN", Sentinel: "sentinel-1"}); err != nil {
		t.Fatalf("deliver secret: %v", err)
	}
	record := func(observed time.Time, utilization float64) {
		t.Helper()
		if err := svc.store.RecordSecretPlan(ctx, "project-1", "sandbox-a", modelusage.Plan{SecretID: "secret-1", ObservedAt: observed, Windows: []modelusage.PlanWindow{{Name: "5h", Utilization: utilization}}}); err != nil {
			t.Fatalf("record plan: %v", err)
		}
	}
	fast := time.Now().UTC().Add(time.Hour)
	record(fast, 0.9)
	if plan, err := svc.store.SecretPlan(ctx, "project-1", "secret-1"); err != nil || plan != nil {
		t.Fatalf("plan = %+v, %v; want the future observation skipped", plan, err)
	}
	record(time.Now().UTC(), 0.2)
	// The fast pool's next report sends the same observation again.
	record(fast, 0.9)
	if plan, _ := svc.store.SecretPlan(ctx, "project-1", "secret-1"); plan == nil || plan.Windows[0].Utilization != 0.2 {
		t.Fatalf("plan = %+v, want the honest observation's 0.2 kept", plan)
	}
	// A clock a few seconds ahead is drift, and is kept.
	record(time.Now().UTC().Add(5*time.Second), 0.3)
	if plan, _ := svc.store.SecretPlan(ctx, "project-1", "secret-1"); plan == nil || plan.Windows[0].Utilization != 0.3 {
		t.Fatalf("plan = %+v, want the slightly-ahead observation's 0.3", plan)
	}
}
