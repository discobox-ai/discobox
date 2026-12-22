package database_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/gormdb"
)

// upgraded is the route a legacy route {host, path, blocked} is stored as
// once its database is upgraded (ADR 26-10-27-880 §8): the host and every host
// beneath it, `*` alone for `*`, and the path and everything beneath it.
func upgraded(host, path string, _ bool) model.SecretRoute {
	route := model.SecretRoute{Hosts: []string{"*." + host, host}}
	if host == secretroute.AnyHost {
		route.Hosts = []string{host}
	}
	if path != "" {
		route.Paths = []string{path + "/**"}
	}
	return route
}

// Every stored route of the shape before host patterns is converted to the
// shape routes have now, widening nothing, wherever it is stored: a secret's,
// a binding's and a request's routes, a binding event's snapshot, the routes
// a harness config's declared credentials and save-back providers carry. A
// route list already in the new shape is left alone, a second run changes
// nothing, and the discoboxes holding a converted secret or binding are
// marked, so their pools are sent the lists in the new shape.
func TestMigrateUpgradesRouteShapes(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{
		Driver: gormdb.DriverSQLite,
		DSN:    "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"),
	})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	// Written after the first start's scan, as a database from before the
	// upgrade holds them.
	if err := db.ForgetRouteScans(); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcile.New(db.Write, reconcile.Options{}); err != nil {
		t.Fatalf("reconcile table: %v", err)
	}
	// A request's routes were one list until it was split into parts (ADR
	// 26-11-02-022 §6).
	for _, stmt := range []string{
		`ALTER TABLE secret_requests ADD COLUMN purpose text NOT NULL DEFAULT 'use'`,
		`ALTER TABLE secret_requests ADD COLUMN routes text`,
		`ALTER TABLE secret_requests ADD COLUMN binding_id text NOT NULL DEFAULT ''`,
	} {
		if err := db.Write.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	write := db.Write.WithContext(ctx)
	current := []model.SecretRoute{{Hosts: []string{"api.github.com"}, Methods: []string{"GET"}, Paths: []string{"/repos/**"}}}
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "docker", Name: "Docker"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: "provider-1"}},
		&model.Sandbox{ID: "sbx-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "one"},
		&model.Secret{ID: "sec-legacy", ProjectID: "project-1", Name: "legacy", Type: model.SecretTypeToken},
		&model.Secret{ID: "sec-current", ProjectID: "project-1", Name: "current", Type: model.SecretTypeToken, Routes: current},
		&model.Secret{ID: "sec-refused", ProjectID: "project-1", Name: "refused", Type: model.SecretTypeToken},
		&model.SecretBinding{ID: "bind-1", ProjectID: "project-1", SecretID: "sec-legacy", TargetKind: model.SecretBindingTargetSandbox, TargetID: "sbx-1", Use: true, EnvName: "GH_TOKEN"},
		// Held only to a route the old CLI took literally, which converts to
		// nothing open.
		&model.SecretBinding{ID: "bind-2", ProjectID: "project-1", SecretID: "sec-current", TargetKind: model.SecretBindingTargetSandbox, TargetID: "sbx-1", Use: true, EnvName: "OTHER_TOKEN"},
		&model.SandboxSecret{ID: "ss-1", ProjectID: "project-1", SandboxID: "sbx-1", BindingID: "bind-1", SecretID: "sec-legacy", EnvName: "GH_TOKEN", Sentinel: "SENT-1"},
		&model.SecretRequest{ID: "req-1", ProjectID: "project-1", RequestedBy: "agent:sbx-1", SandboxID: "sbx-1", Name: "github", Status: model.SecretRequestStatusPending},
		&model.SecretBindingEvent{ID: "bev-1", ProjectID: "project-1", BindingID: "bind-1", SecretID: "sec-legacy", Event: model.SecretBindingEventCreated, Actor: "user-1", At: time.Now().UTC(),
			Binding: model.SecretBinding{ID: "bind-1", ProjectID: "project-1", SecretID: "sec-legacy", TargetKind: model.SecretBindingTargetSandbox, TargetID: "sbx-1", Use: true, EnvName: "GH_TOKEN"}},
		&model.HarnessConfig{ID: "hc-1", ProjectID: "project-1", Slug: "copilot", Name: "Copilot",
			Secrets: []model.HarnessConfigSecret{{Name: "COPILOT_GITHUB_TOKEN"}}},
	} {
		if err := write.Create(row).Error; err != nil {
			t.Fatalf("create %T: %v", row, err)
		}
	}
	// What a server before host patterns stored.
	for _, stmt := range []string{
		`UPDATE secrets SET routes = '[{"host":"github.com"},{"host":"github.com","path":"/admin/","blocked":true},{"host":"*","path":"/x"},{"host":"api.github.com","path":"/a*b"},{"host":"api.github.com","path":"/repos/acme/we*b/x","blocked":true},{"host":"gist.github.com","path":"/g","use":"reads"}]' WHERE id = 'sec-legacy'`,
		`UPDATE secrets SET routes = '[{"host":"github.com"},{"host":"git,hub.com","blocked":true}]' WHERE id = 'sec-refused'`,
		`UPDATE secret_bindings SET routes = '[{"host":"api.github.com"}]' WHERE id = 'bind-1'`,
		`UPDATE secret_bindings SET routes = '[{"host":"api.github.com","path":"/repos/acme/*"}]' WHERE id = 'bind-2'`,
		`UPDATE secret_requests SET routes = '[{"host":"api.github.com"},{"host":"uploads.github.com"}]' WHERE id = 'req-1'`,
		`UPDATE secret_binding_events SET binding = '{"id":"bind-1","projectId":"project-1","secretId":"sec-legacy","targetKind":"sandbox","targetId":"sbx-1","use":true,"delegate":false,"envVar":"GH_TOKEN","routes":[{"host":"api.github.com"}],"createdAt":"2026-10-01T00:00:00Z","updatedAt":"2026-10-01T00:00:00Z"}' WHERE id = 'bev-1'`,
		`UPDATE harness_configs SET secrets = '[{"name":"COPILOT_GITHUB_TOKEN","required":true,"routes":[{"host":"githubcopilot.com"},{"host":"githubcopilot.com","path":"/mcp","blocked":true}],"rejectionScope":[{"host":"api.githubcopilot.com"}]}]',
			save_back = '{"version":1,"watch":null,"exportCommand":null,"handoffCommand":null,"providers":[{"id":"github","envName":"COPILOT_GITHUB_TOKEN","types":["token"],"host":"github.com","routes":[{"host":"githubcopilot.com"},{"host":"github.com","blocked":true}]}],"settings":null}',
			providers = '[{"id":"github","envName":"COPILOT_GITHUB_TOKEN","types":["token","oauth"],"routes":[{"host":"githubcopilot.com"},{"host":"github.com","blocked":true}],"typeRoutes":{"oauth":[{"host":"githubcopilot.com"},{"host":"github.com","blocked":true}]}}]' WHERE id = 'hc-1'`,
	} {
		if err := write.Exec(stmt).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })

	for run := 1; run <= 2; run++ {
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("migrate %d: %v", run, err)
		}
		secrets := map[string][]model.SecretRoute{}
		var rows []model.Secret
		if err := write.Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			secrets[row.ID] = row.Routes
		}
		wantLegacy := secretroute.RefusingList()
		for id, want := range map[string][]model.SecretRoute{
			"sec-legacy":  wantLegacy,
			"sec-current": current,
			// A blocked route on a host no route can name refuses its list.
			"sec-refused": secretroute.RefusingList(),
		} {
			if !reflect.DeepEqual(secrets[id], want) {
				t.Fatalf("run %d: %s routes = %+v, want %+v", run, id, secrets[id], want)
			}
		}
		var binding model.SecretBinding
		if err := write.First(&binding, "id = ?", "bind-1").Error; err != nil {
			t.Fatal(err)
		}
		if want := []model.SecretRoute{upgraded("api.github.com", "", false)}; !reflect.DeepEqual(binding.Routes, want) {
			t.Fatalf("run %d: binding routes = %+v, want %+v", run, binding.Routes, want)
		}
		// A binding whose every route is dropped refuses everything: left
		// empty it would inherit its secret's routes, and send the credential
		// wherever they allow.
		var emptied model.SecretBinding
		if err := write.First(&emptied, "id = ?", "bind-2").Error; err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(emptied.Routes, secretroute.RefusingList()) {
			t.Fatalf("run %d: emptied binding routes = %+v, want %+v", run, emptied.Routes, secretroute.RefusingList())
		}
		var currentSecret model.Secret
		if err := write.First(&currentSecret, "id = ?", "sec-current").Error; err != nil {
			t.Fatal(err)
		}
		lists := store.RouteLists(&currentSecret, &emptied, nil)
		if len(lists) != 2 || secretroute.HostAllowed(lists, "api.github.com") {
			t.Fatalf("run %d: emptied binding's route lists = %+v, want its own list held, refusing api.github.com", run, lists)
		}
		var event model.SecretBindingEvent
		if err := write.First(&event, "id = ?", "bev-1").Error; err != nil {
			t.Fatal(err)
		}
		if want := []model.SecretRoute{upgraded("api.github.com", "", false)}; !reflect.DeepEqual(event.Binding.Routes, want) || event.Binding.EnvName != "GH_TOKEN" {
			t.Fatalf("run %d: event snapshot = %+v, want its routes converted and the rest kept", run, event.Binding)
		}
		var req model.SecretRequest
		if err := write.First(&req, "id = ?", "req-1").Error; err != nil {
			t.Fatal(err)
		}
		if want := []model.SecretRoute{upgraded("api.github.com", "", false), upgraded("uploads.github.com", "", false)}; !reflect.DeepEqual(req.Use.Routes, want) {
			t.Fatalf("run %d: request routes = %+v, want %+v", run, req.Use.Routes, want)
		}
		var config model.HarnessConfig
		if err := write.First(&config, "id = ?", "hc-1").Error; err != nil {
			t.Fatal(err)
		}
		declared := secretroute.RefusingList()
		if len(config.Secrets) != 1 || !reflect.DeepEqual(config.Secrets[0].Routes, declared) || !config.Secrets[0].Required ||
			len(config.Secrets[0].RejectionScope) != 1 || config.Secrets[0].RejectionScope[0].Host != "api.githubcopilot.com" {
			t.Fatalf("run %d: declared secrets = %+v, want their routes converted and the rest kept", run, config.Secrets)
		}
		saved := []harness.Route{harness.Route(secretroute.RefusingList()[0])}
		// The save_back column a server of a save-back release wrote: read
		// raw, since nothing in the model decodes its providers any more.
		var rawSaveBack string
		if err := write.Raw("SELECT save_back FROM harness_configs WHERE id = ?", "hc-1").Scan(&rawSaveBack).Error; err != nil {
			t.Fatal(err)
		}
		var saveBack struct {
			Providers []struct {
				Host   string          `json:"host"`
				Routes []harness.Route `json:"routes"`
			} `json:"providers"`
		}
		if err := json.Unmarshal([]byte(rawSaveBack), &saveBack); err != nil {
			t.Fatal(err)
		}
		if len(saveBack.Providers) != 1 || !reflect.DeepEqual(saveBack.Providers[0].Routes, saved) || saveBack.Providers[0].Host != "github.com" {
			t.Fatalf("run %d: save-back = %s, want its providers' routes converted", run, rawSaveBack)
		}
		if len(config.Providers) != 1 || !reflect.DeepEqual(config.Providers[0].Routes, saved) || !reflect.DeepEqual(config.Providers[0].TypeRoutes["oauth"], saved) {
			t.Fatalf("run %d: providers = %+v, want their routes and type routes converted", run, config.Providers)
		}

		var marks []string
		if err := write.Table("reconcile_dirty").Where("resource_type = ?", sandboxes.SentinelsResourceType).
			Order("resource_id").Pluck("resource_id", &marks).Error; err != nil {
			t.Fatal(err)
		}
		if want := []string{sandboxes.SandboxDirtyID("project-1", "sbx-1")}; !reflect.DeepEqual(marks, want) {
			t.Fatalf("run %d: sentinel marks = %v, want %v", run, marks, want)
		}
	}

	said := logged.String()
	for _, want := range []string{
		"converted the routes of secret sec-legacy",
		"converted the routes of secret_binding bind-1",
		"converted the routes of secret_binding_event bev-1",
		"converted the routes of harness_config hc-1",
		"the routes of secret sec-legacy now refuse every request",
		"the routes of secret sec-refused now refuse every request",
		"the routes of secret_binding bind-2: the list now refuses every request",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("log = %q, want it to say %q", said, want)
		}
	}
	// A secret with no harness constraints holds NULL there: read whole
	// for its routes, its NULL column is nothing to convert.
	if strings.Contains(said, "cannot be read") {
		t.Errorf("log = %q, want no row said to be unreadable", said)
	}
	if strings.Contains(said, "sec-current") {
		t.Errorf("log = %q, want nothing said of the routes already in the new shape", said)
	}
	if strings.Count(said, "converted the routes of secret sec-legacy") != 1 {
		t.Errorf("log = %q, want the second run to convert nothing", said)
	}
}

// A route list holding an active block or a retired judge reference becomes
// a refusal wherever it is stored (ADR 26-12-08-015), the history columns
// included: a rebound event's snapshot of the binding it replaced, receipts,
// a request's grant. Each list of a receipt converts on its own. A pending
// request asking for such a list is refused, a decided one keeps its answer.
// The history stays readable through the strict decoder. The conversion
// reads a table of any size in batches, and leaves a row it cannot read as it
// is, logging what each row held. A start whose stamps no longer match scans
// again; one whose stamps match reads nothing. Every sentinel holder
// on a pool whose agent has not declared strict methods is marked once, so
// an older agent is sent its grants again without POST.
func TestMigrateRetiresBlockedRoutes(t *testing.T) {
	db, err := database.New(database.Config{
		Driver: gormdb.DriverSQLite,
		DSN:    "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"),
	})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	retiresBlockedRoutes(t, db)
}

// On PostgreSQL, whose LIKE is case-sensitive and whose keyset paging orders
// ids by its own collation, the same scan reaches the same rows.
func TestMigrateRetiresBlockedRoutesOnPostgres(t *testing.T) {
	db, err := database.New(database.Config{Driver: gormdb.DriverPostgres, DSN: database.PostgresTarget(t)})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	retiresBlockedRoutes(t, db)
}

func retiresBlockedRoutes(t *testing.T, db *database.DB) {
	t.Helper()
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	// Written after the first start's scan, as a database from before the
	// upgrade holds them.
	if err := db.ForgetRouteScans(); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcile.New(db.Write, reconcile.Options{}); err != nil {
		t.Fatalf("reconcile table: %v", err)
	}
	write := db.Write.WithContext(ctx)
	// Its pools' agents not yet sent their grants again for strict methods.
	if err := write.Exec(`DELETE FROM server_state WHERE key = 'sentinel-strict-methods'`).Error; err != nil {
		t.Fatal(err)
	}
	open := []model.SecretRoute{{Hosts: []string{"api.github.com"}, Methods: []string{"GET"}}}
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "docker", Name: "Docker"},
		&model.Pool{ID: "pool-old", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "old", ProviderInstanceID: "provider-1"}},
		&model.Pool{ID: "pool-strict", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "strict", ProviderInstanceID: "provider-1"}, SentinelStrictMethods: true},
		&model.Sandbox{ID: "sbx-old", ProjectID: "project-1", PoolID: "pool-old", CreatedByUserID: "user-1", Name: "old"},
		&model.Sandbox{ID: "sbx-strict", ProjectID: "project-1", PoolID: "pool-strict", CreatedByUserID: "user-1", Name: "strict"},
		&model.Secret{ID: "sec-1", ProjectID: "project-1", Name: "github", Type: model.SecretTypeToken, Routes: open},
		&model.SecretBinding{ID: "bind-old", ProjectID: "project-1", SecretID: "sec-1", TargetKind: model.SecretBindingTargetSandbox, TargetID: "sbx-old", Use: true, EnvName: "GH_TOKEN"},
		&model.SecretBinding{ID: "bind-strict", ProjectID: "project-1", SecretID: "sec-1", TargetKind: model.SecretBindingTargetSandbox, TargetID: "sbx-strict", Use: true, EnvName: "GH_TOKEN"},
		&model.SandboxSecret{ID: "ss-old", ProjectID: "project-1", SandboxID: "sbx-old", BindingID: "bind-old", SecretID: "sec-1", EnvName: "GH_TOKEN", Sentinel: "SENT-OLD"},
		&model.SandboxSecret{ID: "ss-strict", ProjectID: "project-1", SandboxID: "sbx-strict", BindingID: "bind-strict", SecretID: "sec-1", EnvName: "GH_TOKEN", Sentinel: "SENT-STRICT"},
		&model.SecretRequest{ID: "req-pending", ProjectID: "project-1", RequestedBy: "agent:sbx-old", SandboxID: "sbx-old", Name: "github", Status: model.SecretRequestStatusPending,
			Use: model.SecretRequestPart{Asked: true}},
		&model.SecretRequest{ID: "req-open", ProjectID: "project-1", RequestedBy: "agent:sbx-old", SandboxID: "sbx-old", Name: "github", Status: model.SecretRequestStatusPending,
			Use: model.SecretRequestPart{Asked: true, Routes: open}},
		&model.SecretRequest{ID: "req-approved", ProjectID: "project-1", RequestedBy: "agent:sbx-old", SandboxID: "sbx-old", Name: "github", Status: model.SecretRequestStatusApproved,
			Use: model.SecretRequestPart{Asked: true, Outcome: model.SecretRequestPartApproved, BindingID: "bind-old"}},
		&model.SecretBindingEvent{ID: "bev-rebound", ProjectID: "project-1", BindingID: "bind-strict", SecretID: "sec-1", Event: model.SecretBindingEventRebound, Actor: "user-1", At: time.Now().UTC(),
			Binding:           model.SecretBinding{ID: "bind-strict", ProjectID: "project-1", SecretID: "sec-1", TargetKind: model.SecretBindingTargetSandbox, TargetID: "sbx-strict", Use: true, EnvName: "GH_TOKEN"},
			ReplacedBindingID: "bind-gone", ReplacedSecretID: "sec-1"},
	} {
		if err := write.Create(row).Error; err != nil {
			t.Fatalf("create %T: %v", row, err)
		}
	}
	// What a server with blocked routes stored.
	blocked := `[{"hosts":["api.github.com"]},{"hosts":["api.github.com"],"paths":["/admin/**"],"blocked":true}]`
	judged := `[{"hosts":["api.github.com"],"use":"reads"}]`
	allowed := `[{"hosts":["api.github.com"],"methods":["GET"],"blocked":false}]`
	receipt := `{"bindingId":"bind-gone","secretId":"sec-1","routeLists":[` + blocked + `,` + allowed + `]}`
	for _, stmt := range []string{
		`UPDATE secret_requests SET use_routes = '` + blocked + `' WHERE id = 'req-pending'`,
		`UPDATE secret_requests SET use_receipt = '` + receipt + `', use_grant = '{"secretId":"sec-1","routeLists":[{"sourceId":"sec-1","source":"secret","routes":` + judged + `}]}' WHERE id = 'req-approved'`,
		`UPDATE secret_bindings SET receipt = '` + receipt + `' WHERE id = 'bind-old'`,
		`UPDATE secret_binding_events SET replaced = '{"id":"bind-gone","projectId":"project-1","secretId":"sec-1","targetKind":"sandbox","targetId":"sbx-strict","use":true,"envVar":"GH_TOKEN","routes":` + blocked + `,"receipt":` + receipt + `}' WHERE id = 'bev-rebound'`,
	} {
		if err := write.Exec(stmt).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	// More binding events than one batch reads, each with a false "blocked"
	// marker the scan finds, the last of them holding a blocked route.
	if err := write.Transaction(func(tx *gorm.DB) error {
		for i := range 1201 {
			if err := tx.Exec(`INSERT INTO secret_binding_events (id, project_id, binding_id, secret_id, event, actor, at, binding) VALUES (?, 'project-1', 'bind-old', 'sec-1', 'updated', 'user-1', ?, ?)`,
				fmt.Sprintf("bev-%05d", i), time.Now().UTC(), `{"id":"bind-old","use":true,"envVar":"GH_TOKEN","routes":`+allowed+`}`).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`UPDATE secret_binding_events SET binding = ? WHERE id = 'bev-01200'`, `{"id":"bind-old","use":true,"envVar":"GH_TOKEN","routes":`+blocked+`}`).Error
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	refusing := secretroute.RefusingList()
	allowedRoutes := []model.SecretRoute{{Hosts: []string{"api.github.com"}, Methods: []string{"GET"}}}

	// The rebound event, read the way its history is.
	st := store.New(db.Write, db.Read)
	events, err := st.ListSecretBindingEvents(ctx, "project-1", store.SecretBindingEventFilter{BindingID: "bind-gone"})
	if err != nil {
		t.Fatalf("history of the replaced binding: %v", err)
	}
	if len(events) != 1 || events[0].Replaced == nil {
		t.Fatalf("history = %+v, want the rebound event with its replaced binding", events)
	}
	replaced := events[0].Replaced
	if !reflect.DeepEqual(replaced.Routes, refusing) || replaced.EnvName != "GH_TOKEN" {
		t.Fatalf("replaced binding = %+v, want its routes refusing and the rest kept", replaced)
	}
	if replaced.Receipt == nil || !reflect.DeepEqual(replaced.Receipt.RouteLists, [][]model.SecretRoute{refusing, allowedRoutes}) {
		t.Fatalf("replaced binding's receipt = %+v, want each list converted on its own", replaced.Receipt)
	}
	// Every event's snapshot, across batches, reads; the last one refuses.
	all, err := st.ListSecretBindingEvents(ctx, "project-1", store.SecretBindingEventFilter{BindingID: "bind-old", Limit: 1000})
	if err != nil {
		t.Fatalf("history of bind-old: %v", err)
	}
	if len(all) != 1000 {
		t.Fatalf("history of bind-old has %d events, want 1000", len(all))
	}
	var last model.SecretBindingEvent
	if err := write.First(&last, "id = ?", "bev-01200").Error; err != nil {
		t.Fatalf("event past the first batches: %v", err)
	}
	if !reflect.DeepEqual(last.Binding.Routes, refusing) {
		t.Fatalf("event past the first batches = %+v, want it refusing", last.Binding.Routes)
	}
	var first model.SecretBindingEvent
	if err := write.First(&first, "id = ?", "bev-00000").Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first.Binding.Routes, allowedRoutes) {
		t.Fatalf("event with only allowed routes = %+v, want them kept, the false marker stripped", first.Binding.Routes)
	}

	var binding model.SecretBinding
	if err := write.First(&binding, "id = ?", "bind-old").Error; err != nil {
		t.Fatal(err)
	}
	if binding.Receipt == nil || !reflect.DeepEqual(binding.Receipt.RouteLists, [][]model.SecretRoute{refusing, allowedRoutes}) {
		t.Fatalf("binding receipt = %+v, want each list converted on its own", binding.Receipt)
	}

	var pending, stillOpen, approved model.SecretRequest
	for id, req := range map[string]*model.SecretRequest{"req-pending": &pending, "req-open": &stillOpen, "req-approved": &approved} {
		if err := write.First(req, "id = ?", id).Error; err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
	}
	if pending.Status != model.SecretRequestStatusDenied || pending.Use.Outcome != model.SecretRequestPartDenied ||
		pending.DecidedBy != model.SecretBindingActorSystem || pending.Delegate.Outcome != "" || !reflect.DeepEqual(pending.Use.Routes, refusing) {
		t.Fatalf("pending request = %+v, want it refused by the system, its use part denied and its routes refusing", pending)
	}
	// The denial wakes the asking box, as every other answer does.
	var woken int64
	if err := write.Table("reconcile_dirty").Where("resource_type = ? AND resource_id = ?", sandboxes.SandboxPowerResourceType, sandboxes.SandboxDirtyID("project-1", "sbx-old")).Count(&woken).Error; err != nil {
		t.Fatal(err)
	}
	if woken != 1 {
		t.Fatalf("sandboxPower marks for the box whose request was denied = %d, want 1", woken)
	}
	if stillOpen.Status != model.SecretRequestStatusPending {
		t.Fatalf("request with allow-only routes = %s, want it still pending", stillOpen.Status)
	}
	if approved.Status != model.SecretRequestStatusApproved || approved.Use.Outcome != model.SecretRequestPartApproved {
		t.Fatalf("decided request = %s/%s, want its answer kept", approved.Status, approved.Use.Outcome)
	}
	if approved.Use.Receipt == nil || !reflect.DeepEqual(approved.Use.Receipt.RouteLists, [][]model.SecretRoute{refusing, allowedRoutes}) {
		t.Fatalf("decided request's receipt = %+v, want each list converted on its own", approved.Use.Receipt)
	}
	if approved.Use.Grant == nil || len(approved.Use.Grant.RouteLists) != 1 || !reflect.DeepEqual(approved.Use.Grant.RouteLists[0].Routes, refusing) {
		t.Fatalf("decided request's grant = %+v, want its judged list refusing", approved.Use.Grant)
	}

	// Only the holder on the pool that has not declared strict methods.
	marks := func() []string {
		var ids []string
		if err := write.Table("reconcile_dirty").Where("resource_type = ?", sandboxes.SentinelsResourceType).
			Order("resource_id").Pluck("resource_id", &ids).Error; err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got, want := marks(), []string{sandboxes.SandboxDirtyID("project-1", "sbx-old")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("sentinel marks = %v, want %v", got, want)
	}

	// A later start whose stamps no longer match, as when a column, a place
	// or a retired member is listed after the upgrade, converts a row still
	// holding a retired route and logs the text it held; but marks the
	// holders on pools without strict methods only once.
	if err := write.Exec(`DELETE FROM reconcile_dirty`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.ForgetRouteScans(); err != nil {
		t.Fatal(err)
	}
	if err := write.Exec(`UPDATE secret_binding_events SET binding = ? WHERE id = 'bev-00000'`, `{"id":"bind-old","use":true,"routes":`+blocked+`}`).Error; err != nil {
		t.Fatal(err)
	}
	// A row no route can be read from is logged and left as it is, never
	// failing the start.
	if err := write.Exec(`UPDATE secret_binding_events SET binding = ? WHERE id = 'bev-00001'`, `{"id":"bind-old","routes":[{"host":42}]}`).Error; err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if err := write.First(&first, "id = ?", "bev-00000").Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first.Binding.Routes, refusing) {
		t.Fatalf("second start left %+v, want the retired route converted", first.Binding.Routes)
	}
	var damaged string
	if err := write.Table("secret_binding_events").Where("id = ?", "bev-00001").Pluck("binding", &damaged).Error; err != nil {
		t.Fatal(err)
	}
	if damaged != `{"id":"bind-old","routes":[{"host":42}]}` || !strings.Contains(logged.String(), "the routes of secret_binding_event bev-00001 (binding) cannot be read") {
		t.Fatalf("damaged row = %s, log = %q; want it left as it is, and said", damaged, logged.String())
	}
	if want := `converted the routes of secret_binding_event bev-00000 (binding) to allow-only policy; it was {"id":"bind-old","use":true,"routes":` + blocked + `}`; !strings.Contains(logged.String(), want) {
		t.Fatalf("log = %q, want it to say %q", logged.String(), want)
	}
	if got := marks(); len(got) != 0 {
		t.Fatalf("second start marked %v, want nothing", got)
	}

	// The scan stamped every column, the one holding the damaged row
	// included, so a start after it reads none of them and logs the damaged
	// row no more.
	logged.Reset()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("third migrate: %v", err)
	}
	if strings.Contains(logged.String(), "bev-00001") {
		t.Fatalf("third start logged %q, want the damaged row logged once", logged.String())
	}
}
