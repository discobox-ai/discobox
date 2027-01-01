package database

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A database is never too old to migrate: each of these is the schema a
// release's own Migrate made, holding rows that release could have stored. Here
// are the oldest release, each of v0.1.0 to v0.12.0 at which a start or a
// request's data depended on a column the next one added, and v0.18.1, the last
// patch release that stored grants. A step that assumes a column a newer release
// added fails here.
func TestMigrateFromReleaseSchemas(t *testing.T) {
	for _, release := range []string{"v0.1.0-alpha.2", "v0.1.0", "v0.10.0", "v0.10.2", "v0.12.0", "v0.18.1"} {
		t.Run(release, func(t *testing.T) { testMigrateFromRelease(t, release) })
	}
}

func testMigrateFromRelease(t *testing.T, release string) {
	db, err := New(Config{DSN: filepath.Join(t.TempDir(), "legacy.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, err := os.ReadFile(filepath.Join("testdata", "releases", release+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec(string(schema)).Error; err != nil {
		t.Fatal(err)
	}
	has := func(table, column string) bool { return db.Write.Migrator().HasColumn(table, column) }
	// insert writes the columns of row that the release's table has.
	insert := func(table string, row map[string]any) {
		t.Helper()
		for column := range row {
			if !has(table, column) {
				delete(row, column)
			}
		}
		if err := db.Write.Table(table).Create(row).Error; err != nil {
			t.Fatalf("insert into %s: %v", table, err)
		}
	}
	// A release's hosts, which cover the hosts beneath them once converted.
	covering := func(host string) []string { return []string{"*." + host, host} }
	// What the release stores decides what there is to find afterwards.
	namedRequests := has("secret_requests", "name")
	judgedGrants := has("secret_grants", "uses")
	requestLifetimes := has("secret_requests", "grant_ttl_seconds")

	now := time.Now().UTC()
	insert("users", map[string]any{"id": "usr_1", "email": "a@example.com", "provider": "local", "subject": "a"})
	insert("projects", map[string]any{"id": "prj_1", "owner_user_id": "usr_1", "name": "default", "slug": "default"})
	insert("sandbox_provider_instances", map[string]any{"id": "pi_1", "project_id": "prj_1", "type": "docker", "name": "docker"})
	insert("pools", map[string]any{"id": "pool_1", "project_id": "prj_1", "name": "default", "provider_instance_id": "pi_1"})
	// sbx_1 runs and sbx_2 has stopped: only sbx_2's stored agent status is
	// from a run that has ended.
	for id, sb := range map[string]struct{ name, runtime string }{"sbx_1": {"one", "running"}, "sbx_2": {"two", "stopped"}} {
		insert("sandboxes", map[string]any{"id": id, "project_id": "prj_1", "created_by_user_id": "usr_1", "pool_id": "pool_1",
			"name": sb.name, "desired_state": "present", "state": "ready", "runtime_state": sb.runtime,
			"agent_status": `{"autostop":{"idle":true}}`, "created_at": now, "updated_at": now})
	}
	// Two wait for their source: sbx_3 for the first time, and sbx_4 again,
	// after a repair.
	for id, repaired := range map[string]int{"sbx_3": 0, "sbx_4": 2} {
		insert("sandboxes", map[string]any{"id": id, "project_id": "prj_1", "created_by_user_id": "usr_1", "pool_id": "pool_1",
			"name": id, "desired_state": "present", "state": "awaiting_source", "runtime_state": "", "generation": 2,
			"repair_generation": repaired, "created_at": now, "updated_at": now})
	}
	for id, name := range map[string]string{"sec_use": "github", "sec_judged": "uploads"} {
		insert("secrets", map[string]any{"id": id, "project_id": "prj_1", "name": name, "type": "token", "host": name + ".example.com",
			"unique_key": id, "default_grant_ttl_seconds": 7200, "max_grant_ttl_seconds": 7200, "created_at": now, "updated_at": now})
	}
	insert("secret_grants", map[string]any{"id": "sgr_use", "project_id": "prj_1", "secret_id": "sec_use", "scope": "sandbox",
		"scope_key": "sbx_1", "host": "github.example.com", "hosts": `["github.example.com"]`, "created_at": now, "updated_at": now})
	insert("sandbox_secrets", map[string]any{"id": "sbs_1", "project_id": "prj_1", "sandbox_id": "sbx_1", "secret_id": "sec_use",
		"env_name": "GITHUB_TOKEN", "sentinel": "sentinel-1", "created_at": now})
	if judgedGrants {
		insert("secret_grants", map[string]any{"id": "sgr_judged", "project_id": "prj_1", "secret_id": "sec_judged", "scope": "sandbox",
			"scope_key": "sbx_2", "host": "uploads.example.com", "hosts": `["uploads.example.com"]`, "uses": `["upload a file"]`, "env_name": "UPLOAD_TOKEN",
			"created_at": now, "updated_at": now})
	}
	// A login a harness's configure flow saved: a secret under the default
	// limit of the time, bound to its config, with a grant covering it where
	// the release took one.
	savedLogin := has("harness_configs", "configured_secret_ids") && db.Write.Migrator().HasTable("harness_config_secret_bindings")
	if savedLogin {
		insert("secrets", map[string]any{"id": "sec_login", "project_id": "prj_1", "name": "CLAUDE_CODE_OAUTH_TOKEN", "type": "token",
			"host": "api.anthropic.com", "unique_key": "sec_login", "default_grant_ttl_seconds": 3600, "max_grant_ttl_seconds": 3600,
			"created_at": now, "updated_at": now})
		insert("harness_configs", map[string]any{"id": "hc_1", "project_id": "prj_1", "slug": "claude-code", "name": "Claude Code", //nolint:gosec // G101: a column name, not a credential.
			"configured_secret_ids": `["sec_login"]`, "created_at": now, "updated_at": now})
		insert("harness_config_secret_bindings", map[string]any{"id": "hcsb_login", "project_id": "prj_1", "harness_config_id": "hc_1",
			"env_name": "CLAUDE_CODE_OAUTH_TOKEN", "secret_id": "sec_login", "created_at": now, "updated_at": now})
		insert("secret_grants", map[string]any{"id": "sgr_login", "project_id": "prj_1", "secret_id": "sec_login", "scope": "harnessConfig",
			"scope_key": "hc_1", "host": "api.anthropic.com", "hosts": `["api.anthropic.com"]`, "created_at": now, "updated_at": now})
	}
	request := func(id string, more map[string]any) {
		row := map[string]any{"id": id, "project_id": "prj_1", "requested_by": "agent:sbx_1", "sandbox_id": "sbx_1",
			"type": "token", "host": "npm.example.com", "hosts": `["npm.example.com"]`, "status": "pending", "created_at": now, "updated_at": now}
		for column, value := range more {
			row[column] = value
		}
		insert("secret_requests", row)
	}
	// One the proxy opened, which names no credential, and one an agent asked.
	request("srq_proxy", map[string]any{"secret_id": "sec_use"})
	if namedRequests {
		request("srq_agent", map[string]any{"name": "npm", "env_name": "NPM_TOKEN", "grant_ttl_seconds": 600})
	}

	for pass := range 2 {
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatalf("migrate, start %d: %v", pass+1, err)
		}
	}

	var sandboxes []model.Sandbox
	if err := db.Write.Select("id", "parent_sandbox_id").Find(&sandboxes).Error; err != nil {
		t.Fatal(err)
	}
	if len(sandboxes) != 4 || slices.ContainsFunc(sandboxes, func(sb model.Sandbox) bool { return sb.ParentSandboxID != nil }) {
		t.Fatalf("sandboxes: %+v", sandboxes)
	}
	var provisioned []string
	if err := db.Write.Model(&model.Sandbox{}).Where("provisioning_ended").Order("id").Pluck("id", &provisioned).Error; err != nil {
		t.Fatal(err)
	}
	if want := []string{"sbx_1", "sbx_2", "sbx_4"}; !slices.Equal(provisioned, want) {
		t.Fatalf("sandboxes whose first create ended: %v, want %v", provisioned, want)
	}
	earlierRun := map[string]bool{}
	var runs []model.Sandbox
	if err := db.Write.Select("id", "agent_status_earlier_run").Find(&runs).Error; err != nil {
		t.Fatal(err)
	}
	for _, sb := range runs {
		earlierRun[sb.ID] = sb.AgentStatusEarlierRun
	}
	if earlierRun["sbx_1"] || !earlierRun["sbx_2"] {
		t.Fatalf("agent status from an earlier run: %v, want only the stopped sbx_2's", earlierRun)
	}
	var secret model.Secret
	if err := db.Write.First(&secret, "id = ?", "sec_use").Error; err != nil {
		t.Fatal(err)
	}
	if secret.MaxBindingTTL != 7200 {
		t.Fatalf("secret limit = %d, want 7200", secret.MaxBindingTTL)
	}
	if savedLogin {
		var login model.Secret
		if err := db.Write.First(&login, "id = ?", "sec_login").Error; err != nil {
			t.Fatal(err)
		}
		if login.MaxBindingTTL != 0 {
			t.Fatalf("saved login: limit %d, want no limit", login.MaxBindingTTL)
		}
	}
	// The harness's binding is the saved login's.
	var bindings []model.SecretBinding
	if err := db.Write.Where("target_kind <> ?", model.SecretBindingTargetHarnessConfig).Find(&bindings).Error; err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].TargetID != "sbx_1" || bindings[0].SecretID != "sec_use" || !bindings[0].Use ||
		len(bindings[0].Routes) != 1 || !slices.Equal(bindings[0].Routes[0].Hosts, covering("github.example.com")) {
		t.Fatalf("the covered grant became %+v", bindings)
	}

	var requests []model.SecretRequest
	if err := db.Write.Order("name").Find(&requests).Error; err != nil {
		t.Fatal(err)
	}
	asked := map[string]model.SecretRequest{}
	for _, got := range requests {
		asked[got.Name] = got
	}
	want := 0
	checkAsked := func(name, sandboxID, host string, ttl int64) {
		t.Helper()
		want++
		got := asked[name]
		if got.SandboxID != sandboxID || got.Status != model.SecretRequestStatusPending || !got.Use.Asked || got.TTL != ttl ||
			len(got.Use.Routes) != 1 || !slices.Equal(got.Use.Routes[0].Hosts, covering(host)) {
			t.Fatalf("request for %s = %+v, want a pending use of %s by %s for %ds", name, got, host, sandboxID, ttl)
		}
	}
	if namedRequests {
		ttl := int64(0)
		if requestLifetimes {
			ttl = 600
		}
		checkAsked("npm", "sbx_1", "npm.example.com", ttl)
	}
	if judgedGrants {
		checkAsked("uploads", "sbx_2", "uploads.example.com", 0)
	}
	// The proxy's own is gone, and nothing else was made up.
	if len(requests) != want {
		t.Fatalf("requests = %+v, want %d", requests, want)
	}
}

// A start stopped part way through the column drops runs the move again with
// the hosts and lifetime already gone. It leaves what the start before wrote.
func TestMoveRetiredRequestsAfterAPartialDrop(t *testing.T) {
	db, err := New(Config{DSN: filepath.Join(t.TempDir(), "partial.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const routes = `[{"hosts":["npm.example.com"]}]`
	for _, statement := range []string{
		`CREATE TABLE secret_requests (id text PRIMARY KEY, project_id text, secret_id text, sandbox_id text, status text,
			name text, routes text, ttl_seconds integer, binding_id text, grant_id text, reason text, closed_at datetime, created_at datetime)`,
		`INSERT INTO secret_requests (id, name, status, routes, ttl_seconds, binding_id, grant_id, reason)
			VALUES ('srq_1', 'npm', 'approved', '` + routes + `', 600, 'sbn_1', 'sgr_1', '')`,
	} {
		if err := db.Write.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := moveRetiredRequests(db.Write, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Routes     string
		TTLSeconds int64
		BindingID  string
	}
	if err := db.Write.Table("secret_requests").Select("routes", "ttl_seconds", "binding_id").Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got.Routes != routes || got.TTLSeconds != 600 || got.BindingID != "sbn_1" {
		t.Fatalf("the second run rewrote the request: %+v", got)
	}
}

// A database v0.20.0 made holds saved logins as bindings, with the limit under
// its present name: the upgrade lifts the old default and records the variable
// without any grant to convert.
func TestMigrateSavedLoginFromAReleaseWithBindings(t *testing.T) {
	ctx := context.Background()
	db, err := New(Config{DSN: filepath.Join(t.TempDir(), "legacy.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, err := os.ReadFile(filepath.Join("testdata", "releases", "v0.20.0.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec(string(schema)).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, insert := range []struct {
		table string
		row   map[string]any
	}{
		{"users", map[string]any{"id": "usr_1", "email": "a@example.com", "provider": "local", "subject": "a"}},
		{"projects", map[string]any{"id": "prj_1", "owner_user_id": "usr_1", "name": "default"}},
		{"secrets", map[string]any{"id": "sec_login", "project_id": "prj_1", "name": "CLAUDE_CODE_OAUTH_TOKEN", "type": "token",
			"max_binding_ttl_seconds": 3600, "created_at": now, "updated_at": now}},
		{"harness_configs", map[string]any{"id": "hc_1", "project_id": "prj_1", "slug": "claude-code", "name": "Claude Code", //nolint:gosec // G101: a column name, not a credential.
			"configured_secret_ids": `["sec_login"]`, "created_at": now, "updated_at": now}},
		{"secret_bindings", map[string]any{"id": "bind_1", "project_id": "prj_1", "secret_id": "sec_login", "target_kind": "harnessConfig",
			"target_id": "hc_1", "use": true, "env_name": "CLAUDE_CODE_OAUTH_TOKEN", "created_at": now, "updated_at": now}},
	} {
		if err := db.Write.Table(insert.table).Create(insert.row).Error; err != nil {
			t.Fatalf("insert into %s: %v", insert.table, err)
		}
	}
	for pass := range 2 {
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("migrate, start %d: %v", pass+1, err)
		}
	}
	var login model.Secret
	if err := db.Write.First(&login, "id = ?", "sec_login").Error; err != nil {
		t.Fatal(err)
	}
	if login.MaxBindingTTL != 0 {
		t.Fatalf("saved login: limit %d, want no limit", login.MaxBindingTTL)
	}
}

// A database v0.21.0-rc.2 made, the first release with model usage in the
// sandboxes row, migrates to usage totals, and a second start changes nothing.
func TestMigrateMovesModelUsageFromAReleaseSchema(t *testing.T) {
	db, err := New(Config{DSN: filepath.Join(t.TempDir(), "legacy.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, err := os.ReadFile(filepath.Join("testdata", "releases", "v0.21.0-rc.2.sql"))
	if err != nil {
		t.Fatal(err)
	}
	const usage = `{"models":[{"model":"m","requests":1}],"reportedAt":"2026-12-31T10:00:00Z"}`
	for _, statement := range []string{
		string(schema),
		`INSERT INTO users (id, email, provider, subject) VALUES ('usr_1', 'a@example.com', 'local', 'a')`,
		`INSERT INTO projects (id, owner_user_id, name) VALUES ('prj_1', 'usr_1', 'default')`,
		`INSERT INTO sandbox_provider_instances (id, project_id, type, name) VALUES ('pi_1', 'prj_1', 'docker', 'docker')`,
		`INSERT INTO pools (id, project_id, name, provider_instance_id) VALUES ('pool_1', 'prj_1', 'default', 'pi_1')`,
		`INSERT INTO sandboxes (id, project_id, created_by_user_id, pool_id, name, model_usage) VALUES
			('sbx_used', 'prj_1', 'usr_1', 'pool_1', 'used', '` + usage + `'), ('sbx_unused', 'prj_1', 'usr_1', 'pool_1', 'unused', NULL)`,
	} {
		if err := db.Write.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	for pass := range 2 {
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatalf("migrate, start %d: %v", pass+1, err)
		}
		var totals []model.SandboxModelUsageTotal
		if err := db.Write.Find(&totals).Error; err != nil {
			t.Fatal(err)
		}
		if len(totals) != 1 || totals[0].SandboxID != "sbx_used" || string(totals[0].Usage) != usage {
			t.Fatalf("model usage totals after start %d = %+v", pass+1, totals)
		}
	}
}

// A database v0.20.0 made, the last release with blocked routes, migrates to
// allow-only routes (ADR 26-12-08-015): a list holding a blocked route, a
// rebound event's replaced binding and a pending request asking for one are
// converted, the history reads through the strict route decoder, the pending
// request is refused, and the holder on a pool whose agent has not declared
// strict methods (none had: the column is new) is marked to be sent its
// grants again.
func TestMigrateFromTheLastReleaseWithBlockedRoutes(t *testing.T) {
	ctx := context.Background()
	db, err := New(Config{DSN: filepath.Join(t.TempDir(), "legacy.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, err := os.ReadFile(filepath.Join("testdata", "releases", "v0.20.0.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec(string(schema)).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	blocked := `[{"hosts":["api.github.com"]},{"hosts":["api.github.com"],"paths":["/admin/**"],"blocked":true}]`
	binding := `{"id":"bind_gone","projectId":"prj_1","secretId":"sec_1","targetKind":"sandbox","targetId":"sbx_1","use":true,"delegate":false,"envVar":"GH_TOKEN","routes":` + blocked + `}`
	for _, insert := range []struct {
		table string
		row   map[string]any
	}{
		{"users", map[string]any{"id": "usr_1", "email": "a@example.com", "provider": "local", "subject": "a"}},
		{"projects", map[string]any{"id": "prj_1", "owner_user_id": "usr_1", "name": "default"}},
		{"sandbox_provider_instances", map[string]any{"id": "pi_1", "project_id": "prj_1", "type": "docker", "name": "docker"}},
		{"pools", map[string]any{"id": "pool_1", "project_id": "prj_1", "name": "default", "provider_instance_id": "pi_1"}},
		{"sandboxes", map[string]any{"id": "sbx_1", "project_id": "prj_1", "created_by_user_id": "usr_1", "pool_id": "pool_1", "name": "one",
			"desired_state": "present", "state": "ready", "created_at": now, "updated_at": now}},
		{"secrets", map[string]any{"id": "sec_1", "project_id": "prj_1", "name": "github", "type": "token", "max_binding_ttl_seconds": 0,
			"routes": blocked, "created_at": now, "updated_at": now}},
		{"secret_bindings", map[string]any{"id": "bind_1", "project_id": "prj_1", "secret_id": "sec_1", "target_kind": "sandbox", "target_id": "sbx_1",
			"use": true, "env_name": "GH_TOKEN", "created_at": now, "updated_at": now}},
		{"sandbox_secrets", map[string]any{"id": "sbs_1", "project_id": "prj_1", "sandbox_id": "sbx_1", "secret_id": "sec_1", "binding_id": "bind_1",
			"env_name": "GH_TOKEN", "sentinel": "sentinel-1", "created_at": now}},
		{"secret_binding_events", map[string]any{"id": "sbe_1", "project_id": "prj_1", "binding_id": "bind_1", "secret_id": "sec_1", "event": "rebound",
			"actor": "usr_1", "at": now, "binding": `{"id":"bind_1","use":true,"envVar":"GH_TOKEN"}`, "replaced": binding,
			"replaced_binding_id": "bind_gone", "replaced_secret_id": "sec_1"}},
		{"secret_requests", map[string]any{"id": "srq_1", "project_id": "prj_1", "requested_by": "agent:sbx_1", "sandbox_id": "sbx_1", "name": "github",
			"status": "pending", "use_asked": true, "use_routes": blocked, "created_at": now, "updated_at": now}},
	} {
		if err := db.Write.Table(insert.table).Create(insert.row).Error; err != nil {
			t.Fatalf("insert into %s: %v", insert.table, err)
		}
	}
	for pass := range 2 {
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("migrate, start %d: %v", pass+1, err)
		}
	}

	refusing := secretroute.RefusingList()
	var secret model.Secret
	if err := db.Write.First(&secret, "id = ?", "sec_1").Error; err != nil {
		t.Fatalf("read secret: %v", err)
	}
	if !reflect.DeepEqual(secret.Routes, refusing) {
		t.Fatalf("secret routes = %+v, want %+v", secret.Routes, refusing)
	}
	events, err := store.New(db.Write, db.Read).ListSecretBindingEvents(ctx, "prj_1", store.SecretBindingEventFilter{BindingID: "bind_gone"})
	if err != nil {
		t.Fatalf("history of the replaced binding: %v", err)
	}
	if len(events) != 1 || events[0].Replaced == nil || !reflect.DeepEqual(events[0].Replaced.Routes, refusing) {
		t.Fatalf("history = %+v, want the rebound event, its replaced binding refusing", events)
	}
	var request model.SecretRequest
	if err := db.Write.First(&request, "id = ?", "srq_1").Error; err != nil {
		t.Fatalf("read request: %v", err)
	}
	if request.Status != model.SecretRequestStatusDenied || request.Use.Outcome != model.SecretRequestPartDenied {
		t.Fatalf("request = %s/%s, want it refused", request.Status, request.Use.Outcome)
	}
	var marked int64
	if err := db.Write.Table("reconcile_dirty").Where("resource_type = ? AND resource_id = ?", sentinelsResourceType,
		sandboxDirtyID(sandboxRef{ProjectID: "prj_1", ID: "sbx_1"})).Count(&marked).Error; err != nil {
		t.Fatal(err)
	}
	if marked != 1 {
		t.Fatalf("sbx_1's sentinel delivery marked %d times, want once", marked)
	}
	// The denial wakes the box that asked, on the last release's schema:
	// sandboxPower has no scan to find it later. This schema already has the
	// request's parts, so the upgrade's split of them is not covered here. The
	// test of the current schema pins this type to its owner.
	if err := db.Write.Table("reconcile_dirty").Where("resource_type = ? AND resource_id = ?", sandboxPowerResourceType,
		sandboxDirtyID(sandboxRef{ProjectID: "prj_1", ID: "sbx_1"})).Count(&marked).Error; err != nil {
		t.Fatal(err)
	}
	if marked != 1 {
		t.Fatalf("sbx_1's power marked %d times after its pending request was denied, want once", marked)
	}
}
