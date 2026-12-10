package database

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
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

	// An enrollment from before roles, where the release has peers at all.
	enrolledPeers := db.Write.Migrator().HasTable("peers")
	if enrolledPeers {
		insert("peers", map[string]any{"id": "d1peer", "name": "laptop", "created_at": now, "updated_at": now})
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
	if len(sandboxes) != 2 || sandboxes[0].ParentSandboxID != nil || sandboxes[1].ParentSandboxID != nil {
		t.Fatalf("sandboxes: %+v", sandboxes)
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
	// It keeps the access it had: an admin of the whole server, acting as the
	// default user (ADR 26-12-09-609 §6).
	if enrolledPeers {
		var peer model.Peer
		if err := db.Write.First(&peer, "id = ?", "d1peer").Error; err != nil {
			t.Fatal(err)
		}
		if peer.Role != model.PeerRoleAdmin || peer.User != "" || peer.ProjectID != "" || peer.Name != "laptop" {
			t.Fatalf("an enrollment from before roles became %+v, want an admin of the whole server", peer)
		}
	}
	var secret model.Secret
	if err := db.Write.First(&secret, "id = ?", "sec_use").Error; err != nil {
		t.Fatal(err)
	}
	if secret.MaxBindingTTL != 7200 {
		t.Fatalf("secret limit = %d, want 7200", secret.MaxBindingTTL)
	}
	var bindings []model.SecretBinding
	if err := db.Write.Find(&bindings).Error; err != nil {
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
