package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// roleStore holds the discoboxes the role's routes are checked against — ones
// the lead created, one a person did, one that may not call the API — and
// secret requests filed by them and by no discobox at all.
func roleStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	st := store.New(db.Write, db.Read)
	if err := st.UpsertProject(ctx, &model.Project{ID: "proj-1", OwnerUserID: "user-1", Name: "proj-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := st.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "prov-1", ProjectID: "proj-1", Type: "docker", Name: "prov-1"}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := st.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "proj-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "prov-1"}}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	by := func(id string) *string { return &id }
	restricted := func(allow ...string) egress.Policy { return egress.Policy{DenyByDefault: true, Allow: allow} }
	for _, sandbox := range []*model.Sandbox{
		{ID: "sbx-lead", Name: "lead", DiscoboxAPI: true},
		{ID: "sbx-worker", Name: "worker", CreatedBySandboxID: by("sbx-lead"), DiscoboxAPI: true},
		{ID: "sbx-persons", Name: "persons"},
		// A discobox that may not call the API at all, whatever it created.
		{ID: "sbx-noapi", Name: "noapi", CreatedBySandboxID: by("sbx-lead")},
		{ID: "sbx-noapi-child", Name: "noapi-child", CreatedBySandboxID: by("sbx-noapi")},
		// Restricted discoboxes (ADR 26-10-01-032 §4): one reaching GitHub
		// with two it created, one reaching only its API and one reaching
		// everything; and one reaching nothing, with one it created that
		// reaches more.
		{ID: "sbx-github", Name: "github", Egress: restricted("*.github.com", "github.com"), CreatedBySandboxID: by("sbx-lead"), DiscoboxAPI: true},
		{ID: "sbx-github-api", Name: "github-api", Egress: restricted("api.github.com"), CreatedBySandboxID: by("sbx-github")},
		{ID: "sbx-github-wide", Name: "github-wide", CreatedBySandboxID: by("sbx-github")},
		{ID: "sbx-sealed", Name: "sealed", Egress: restricted(), CreatedBySandboxID: by("sbx-lead"), DiscoboxAPI: true},
		{ID: "sbx-sealed-wider", Name: "sealed-wider", Egress: restricted("api.github.com"), CreatedBySandboxID: by("sbx-sealed")},
		// A box with passthrough its unrestricted creator does not hold, as a
		// person may set (ADR 26-10-31-819 §5).
		{ID: "sbx-unread", Name: "unread", Egress: egress.Policy{Passthrough: []string{"db.corp.example"}}, CreatedBySandboxID: by("sbx-lead")},
		// Being deleted, and so refused whatever it may call.
		{ID: "sbx-deleting", Name: "deleting", DesiredState: model.DesiredStateDeleted},
		// Purged once it has asked, below.
		{ID: "sbx-gone", Name: "gone"},
	} {
		sandbox.ProjectID, sandbox.PoolID, sandbox.CreatedByUserID = "proj-1", "pool-1", "user-1"
		if err := st.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create sandbox %s: %v", sandbox.ID, err)
		}
	}
	// A request from each: the lead's worker, a person's discobox, a discobox
	// that is gone, and none at all — a person's own ask.
	for _, req := range []*model.SecretRequest{
		{ID: "sreq-worker", SandboxID: "sbx-worker"},
		{ID: "sreq-persons", SandboxID: "sbx-persons"},
		{ID: "sreq-gone", SandboxID: "sbx-gone"},
		{ID: "sreq-person", RequestedBy: "user-1"},
	} {
		req.ProjectID, req.Status = "proj-1", model.SecretRequestStatusPending
		if req.RequestedBy == "" {
			req.RequestedBy = "agent:" + req.SandboxID
		}
		if err := st.CreateSecretRequest(ctx, req); err != nil {
			t.Fatalf("create secret request %s: %v", req.ID, err)
		}
	}
	if err := st.DeleteSandbox(ctx, "proj-1", "sbx-gone"); err != nil {
		t.Fatalf("purge sbx-gone: %v", err)
	}
	return st
}

// roleCase is one call the sandbox role answers, and the status it answers
// with: 200 for a call it lets through.
type roleCase struct {
	name         string
	caller       Principal
	method, path string
	want         int
}

var (
	roleLead   = Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-lead", ProjectID: "proj-1", UserID: "user-1"}
	roleWorker = Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-worker", ProjectID: "proj-1", UserID: "user-1"}
)

func checkRole(t *testing.T, cases []roleCase) {
	t.Helper()
	authorizer := SandboxRoleAuthorizer{Store: roleStore(t)}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(WithPrincipal(context.Background(), tc.caller), tc.method, tc.path, nil)
			ok, err := authorizer.Authorize(r)
			got := http.StatusOK
			if err != nil {
				var status interface{ StatusCode() int }
				if !errors.As(err, &status) {
					t.Fatalf("error %v carries no status", err)
				}
				got = status.StatusCode()
			} else if !ok {
				t.Fatal("the role stepped aside for a sandbox's call; it must answer every one")
			}
			if got != tc.want {
				t.Fatalf("status = %d (%v), want %d", got, err, tc.want)
			}
		})
	}
}

// A sandbox delivers source into the discoboxes it created, only by pushing
// (ADR 26-09-24-630 §2, ADR 26-10-27-880 §9).
func TestSandboxRoleDeliversSourceToTheDiscoboxesItCreated(t *testing.T) {
	checkRole(t, []roleCase{
		{"push refs of its worker", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/git-origins/primary.git/info/refs?service=git-receive-pack", http.StatusOK},
		{"push into its worker", roleLead, http.MethodPost, "/api/projects/proj-1/sandboxes/sbx-worker/git-origins/primary.git/git-receive-pack", http.StatusOK},
		{"complete its worker's push", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/complete-source-push", http.StatusOK},
		{"pin its worker's source", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/git-origins/primary.git/pin", http.StatusOK},
		{"pin a person's source", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/git-origins/primary.git/pin", http.StatusForbidden},
		{"refresh its worker's source", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/sources/primary/pull", http.StatusOK},
		{"refresh a person's source", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/sources/primary/pull", http.StatusForbidden},
		{"push into a person's discobox", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/git-origins/primary.git/git-receive-pack", http.StatusForbidden},
		{"push into its creator", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-lead/git-origins/primary.git/git-receive-pack", http.StatusForbidden},
		// What a pool's cache remembers of a remote is a project member's to
		// fetch, never a sandbox's (ADR 26-10-10-545 §7).
		{"fetch refs of its worker's cache", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/git-caches/primary.git/info/refs?service=git-upload-pack", http.StatusForbidden},
		{"fetch from its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/git-origins/primary.git/git-upload-pack", http.StatusForbidden},
		{"push into nothing", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-none/complete-source-push", http.StatusNotFound},
		{"push into another project", roleLead, http.MethodPost, "/api/projects/proj-2/sandboxes/sbx-worker/complete-source-push", http.StatusForbidden},
	})
}

// A discobox reads and types into the terminals of the discoboxes it created,
// one call at a time, and reads an exec's record, transcript and events;
// attaching and starting or ending an exec stay out (ADR 26-10-01-397).
func TestSandboxRoleDrivesTheTerminalsOfTheDiscoboxesItCreated(t *testing.T) {
	checkRole(t, []roleCase{
		{"list its worker's terminals", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/agent/execs", http.StatusOK},
		{"read its worker's screen", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/agent/execs/primary/screen", http.StatusOK},
		{"wait on its worker's terminal", roleLead, http.MethodPost, "/api/projects/proj-1/sandboxes/sbx-worker/agent/execs/primary/wait", http.StatusOK},
		{"type into its worker's terminal", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/agent/execs/exec-1/input", http.StatusOK},
		{"read an exec's events", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/agent/execs/exec-1/events", http.StatusOK},
		{"read a person's discobox's screen", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-persons/agent/execs/primary/screen", http.StatusForbidden},
		{"type into a person's discobox", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/agent/execs/primary/input", http.StatusForbidden},
		{"read its own screen", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-lead/agent/execs/primary/screen", http.StatusForbidden},
		{"read nothing's screen", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-none/agent/execs/primary/screen", http.StatusNotFound},
		{"attach to its worker", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/agent/execs/primary/attach", http.StatusOK},
		{"start an exec in its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/agent/execs", http.StatusOK},
		{"end its worker's exec", roleLead, http.MethodDelete, "/api/projects/default/sandboxes/sbx-worker/agent/execs/exec-1", http.StatusOK},
	})
}

// A discobox reads the diagnostic snapshots of the discoboxes it leads and no
// others, its own among them: one holds the end of a discobox's journal
// (ADR 26-12-12-243 §5). None of them reports one.
func TestSandboxRoleReadsTheDiagnosticsOfTheDiscoboxesItLeads(t *testing.T) {
	checkRole(t, []roleCase{
		{"list its worker's", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/diagnostics", http.StatusOK},
		{"read its worker's", roleLead, http.MethodGet, "/api/projects/proj-1/sandboxes/sbx-worker/diagnostics/01D", http.StatusOK},
		{"list a person's discobox's", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-persons/diagnostics", http.StatusForbidden},
		{"read a person's discobox's", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-persons/diagnostics/01D", http.StatusForbidden},
		{"read its creator's", roleWorker, http.MethodGet, "/api/projects/default/sandboxes/sbx-lead/diagnostics/01D", http.StatusForbidden},
		{"read its own", roleWorker, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/diagnostics/01D", http.StatusForbidden},
		{"read nothing's", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-none/diagnostics", http.StatusNotFound},
		{"read its worker's in another project", roleLead, http.MethodGet, "/api/projects/proj-2/sandboxes/sbx-worker/diagnostics", http.StatusForbidden},
		{"report one", roleLead, http.MethodPost, "/api/pool-agent/pool-1/sandbox-diagnostics", http.StatusForbidden},
	})
}

// A discobox starts, stops, restarts, repairs, upgrades and reprovisions the
// discoboxes it created (ADR 26-10-02-478, ADR 26-11-11-560 §5).
func TestSandboxRolePowersTheDiscoboxesItCreated(t *testing.T) {
	checkRole(t, []roleCase{
		{"start its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/start", http.StatusOK},
		{"stop its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/stop", http.StatusOK},
		{"restart its worker", roleLead, http.MethodPost, "/api/projects/proj-1/sandboxes/sbx-worker/restart", http.StatusOK},
		{"repair its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/repair", http.StatusOK},
		{"upgrade its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/upgrade", http.StatusOK},
		{"reprovision its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/agent/reprovision", http.StatusOK},
		{"reprovision a person's discobox", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/agent/reprovision", http.StatusForbidden},
		{"reprovision its creator", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-lead/agent/reprovision", http.StatusForbidden},
		{"read its worker's provisioning log", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/agent/provision/logs", http.StatusOK},
		{"read a person's provisioning log", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-persons/agent/provision/logs", http.StatusForbidden},
		{"start a person's discobox", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/start", http.StatusForbidden},
		{"stop its creator", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-lead/stop", http.StatusForbidden},
		{"stop itself", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/stop", http.StatusForbidden},
		{"start nothing", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-none/start", http.StatusNotFound},
		{"start its worker in another project", roleLead, http.MethodPost, "/api/projects/proj-2/sandboxes/sbx-worker/start", http.StatusForbidden},
	})
}

// A discobox cannot pause one, not even one it created: suspend is a person's
// (ADR 26-10-16-420 §3, ADR 26-10-20-317 §5).
func TestSandboxRoleCannotSuspend(t *testing.T) {
	checkRole(t, []roleCase{
		{"suspend its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/suspend", http.StatusForbidden},
		{"suspend itself", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/suspend", http.StatusForbidden},
	})
}

// A discobox archives the discoboxes it created, and only those within its
// egress; purge and unarchive stay a person's, for every discobox
// (ADR 26-11-03-724).
func TestSandboxRoleArchivesTheDiscoboxesItCreated(t *testing.T) {
	github := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-github", ProjectID: "proj-1", UserID: "user-1"}
	sealed := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-sealed", ProjectID: "proj-1", UserID: "user-1"}
	noAPI := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-noapi", ProjectID: "proj-1", UserID: "user-1"}
	checkRole(t, []roleCase{
		{"archive its worker", roleLead, http.MethodDelete, "/api/projects/default/sandboxes/sbx-worker", http.StatusOK},
		{"archive its worker by its project", roleLead, http.MethodDelete, "/api/projects/proj-1/sandboxes/sbx-worker", http.StatusOK},
		{"archive a narrower one it created", github, http.MethodDelete, "/api/projects/default/sandboxes/sbx-github-api", http.StatusOK},
		{"archive a person's discobox", roleLead, http.MethodDelete, "/api/projects/default/sandboxes/sbx-persons", http.StatusForbidden},
		{"archive one its worker created", roleLead, http.MethodDelete, "/api/projects/default/sandboxes/sbx-github-api", http.StatusForbidden},
		{"archive its creator", roleWorker, http.MethodDelete, "/api/projects/default/sandboxes/sbx-lead", http.StatusForbidden},
		{"archive itself", roleWorker, http.MethodDelete, "/api/projects/default/sandboxes/sbx-worker", http.StatusForbidden},
		{"archive a wider one it created", sealed, http.MethodDelete, "/api/projects/default/sandboxes/sbx-sealed-wider", http.StatusForbidden},
		{"archive one it created without the API", noAPI, http.MethodDelete, "/api/projects/default/sandboxes/sbx-noapi-child", http.StatusForbidden},
		{"archive nothing", roleLead, http.MethodDelete, "/api/projects/default/sandboxes/sbx-none", http.StatusNotFound},
		{"archive its worker in another project", roleLead, http.MethodDelete, "/api/projects/proj-2/sandboxes/sbx-worker", http.StatusForbidden},
		{"purge its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/purge", http.StatusForbidden},
		{"purge by its project", roleLead, http.MethodPost, "/api/projects/proj-1/sandboxes/sbx-worker/purge", http.StatusForbidden},
		{"purge a person's discobox", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/purge", http.StatusForbidden},
		{"purge itself", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/purge", http.StatusForbidden},
		{"unarchive its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/unarchive", http.StatusForbidden},
	})
}

// A discobox protects the discoboxes it leads, and only those within its
// egress, as it archives them; it never protects itself, and never clears
// protection, which is a person's (ADR 26-12-21-993 §§2-3).
func TestSandboxRoleProtectsTheDiscoboxesItLeads(t *testing.T) {
	sealed := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-sealed", ProjectID: "proj-1", UserID: "user-1"}
	noAPI := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-noapi", ProjectID: "proj-1", UserID: "user-1"}
	checkRole(t, []roleCase{
		{"protect its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/protect", http.StatusOK},
		{"protect its worker by its project", roleLead, http.MethodPost, "/api/projects/proj-1/sandboxes/sbx-worker/protect", http.StatusOK},
		{"protect a person's discobox", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/protect", http.StatusForbidden},
		{"protect its creator", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-lead/protect", http.StatusForbidden},
		{"protect itself", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/protect", http.StatusForbidden},
		{"protect a wider one it created", sealed, http.MethodPost, "/api/projects/default/sandboxes/sbx-sealed-wider/protect", http.StatusForbidden},
		{"protect one it created without the API", noAPI, http.MethodPost, "/api/projects/default/sandboxes/sbx-noapi-child/protect", http.StatusForbidden},
		{"protect nothing", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-none/protect", http.StatusNotFound},
		{"unprotect its worker", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/unprotect", http.StatusForbidden},
		{"unprotect by its project", roleLead, http.MethodPost, "/api/projects/proj-1/sandboxes/sbx-worker/unprotect", http.StatusForbidden},
		{"unprotect itself", roleWorker, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/unprotect", http.StatusForbidden},
	})
}

// A discobox changes the meta of the discoboxes it created, and reaches their
// update, where the service refuses it everything but passthrough within its
// own (ADR 26-10-08-447, ADR 26-10-31-819 §5).
func TestSandboxRoleTagsTheDiscoboxesItCreated(t *testing.T) {
	checkRole(t, []roleCase{
		{"tag its worker", roleLead, http.MethodPatch, "/api/projects/default/sandboxes/sbx-worker/meta", http.StatusOK},
		{"tag its worker by its project", roleLead, http.MethodPatch, "/api/projects/proj-1/sandboxes/sbx-worker/meta", http.StatusOK},
		{"tag a person's discobox", roleLead, http.MethodPatch, "/api/projects/default/sandboxes/sbx-persons/meta", http.StatusForbidden},
		{"tag nothing", roleLead, http.MethodPatch, "/api/projects/default/sandboxes/sbx-none/meta", http.StatusNotFound},
		{"update its worker", roleLead, http.MethodPatch, "/api/projects/default/sandboxes/sbx-worker", http.StatusOK},
		{"update a person's discobox", roleLead, http.MethodPatch, "/api/projects/default/sandboxes/sbx-persons", http.StatusForbidden},
		{"update itself", roleWorker, http.MethodPatch, "/api/projects/default/sandboxes/sbx-worker", http.StatusForbidden},
	})
}

// A discobox reads, starts and stops the services of the discoboxes it
// created, and reaches any of their ports over HTTP with any method. A dot
// segment never reaches a port: where it resolves is not what the route
// named.
func TestSandboxRoleReachesTheServicesAndPortsOfTheDiscoboxesItCreated(t *testing.T) {
	checkRole(t, []roleCase{
		{"list services", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/agent/services", http.StatusOK},
		{"read a service's logs", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/agent/services/web/logs", http.StatusOK},
		{"restart a service", roleLead, http.MethodPost, "/api/projects/proj-1/sandboxes/sbx-worker/agent/services/web/restart", http.StatusOK},
		{"stop a person's discobox's service", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/agent/services/web/stop", http.StatusForbidden},
		{"delete a service", roleLead, http.MethodDelete, "/api/projects/default/sandboxes/sbx-worker/agent/services/web", http.StatusForbidden},
		{"post to a port", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/http/3000/api/items", http.StatusOK},
		{"get a person's discobox's port", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-persons/http/8080", http.StatusForbidden},
		{"a dot segment on a port", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/http/3000/a/../b", http.StatusForbidden},
		{"climb out of a port", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/http/3000/../../execs", http.StatusForbidden},
		{"a port of nothing", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-none/http/8080", http.StatusNotFound},
		{"tunnel TCP", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-worker/tcp/attach", http.StatusForbidden},
	})
}

// A discobox that may not call the discobox API is refused every route of the
// role, the ones naming discoboxes it created and the listings alike (ADR
// 26-10-27-880 §9).
func TestSandboxRoleRefusesADiscoboxWithoutTheAPI(t *testing.T) {
	noAPI := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-noapi", ProjectID: "proj-1", UserID: "user-1"}
	gone := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-gone", ProjectID: "proj-1", UserID: "user-1"}
	checkRole(t, []roleCase{
		{"list discoboxes", noAPI, http.MethodGet, "/api/projects/default/sandboxes", http.StatusForbidden},
		{"create a discobox", noAPI, http.MethodPost, "/api/projects/default/sandboxes", http.StatusForbidden},
		{"start the one it created", noAPI, http.MethodPost, "/api/projects/default/sandboxes/sbx-noapi-child/start", http.StatusForbidden},
		{"list requests", noAPI, http.MethodGet, "/api/projects/default/secret-requests", http.StatusForbidden},
		{"a caller that is gone", gone, http.MethodGet, "/api/projects/default/sandboxes", http.StatusForbidden},
		{"list discoboxes with it", roleLead, http.MethodGet, "/api/projects/default/sandboxes", http.StatusOK},
	})
}

// The refusal tells a discobox without the API how to ask a person for it,
// and tells one being deleted only that it is: it has nothing left to ask.
// The HTTP gate and the check at service entry say the same.
func TestSandboxRoleRefusalSaysHowToAskForTheAPI(t *testing.T) {
	authorizer := SandboxRoleAuthorizer{Store: roleStore(t)}
	for _, tc := range []struct {
		name, sandboxID, want string
	}{
		{"without the API", "sbx-noapi", "this discobox may not call the discobox API; ask a person for it with `discobox api-access request --reason <why>`"},
		{"being deleted", "sbx-deleting", "the calling discobox has been deleted"},
	} {
		caller := Principal{Type: PrincipalTypeSandbox, SandboxID: tc.sandboxID, ProjectID: "proj-1", UserID: "user-1"}
		t.Run(tc.name+" at the gate", func(t *testing.T) {
			r := httptest.NewRequestWithContext(WithPrincipal(context.Background(), caller), http.MethodGet, "/api/projects/default/sandboxes", nil)
			_, err := authorizer.Authorize(r)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("refusal = %v, want %q", err, tc.want)
			}
		})
		t.Run(tc.name+" at service entry", func(t *testing.T) {
			_, err := authorizer.AuthorizeChild(context.Background(), caller, "sbx-noapi-child", false, "read")
			if err == nil || err.Error() != tc.want {
				t.Fatalf("refusal = %v, want %q", err, tc.want)
			}
		})
	}
}

// A discobox reads and answers only the requests of discoboxes it created
// (ADR 26-09-30-782 §2). A request from a discobox a person made, from one that
// is gone, or from no discobox at all is a person's to answer.
func TestSandboxRoleAnswersOnlyItsOwnDiscoboxesRequests(t *testing.T) {
	checkRole(t, []roleCase{
		{"read its worker's request", roleLead, http.MethodGet, "/api/projects/default/secret-requests/sreq-worker", http.StatusOK},
		{"approve its worker's request", roleLead, http.MethodPost, "/api/projects/default/secret-requests/sreq-worker/approve", http.StatusOK},
		{"deny its worker's request", roleLead, http.MethodPost, "/api/projects/proj-1/secret-requests/sreq-worker/deny", http.StatusOK},
		{"list requests", roleLead, http.MethodGet, "/api/projects/default/secret-requests", http.StatusOK},
		{"list the project's skills sources", roleLead, http.MethodGet, "/api/projects/default/skills-sources", http.StatusOK},
		{"add a skills source", roleLead, http.MethodPost, "/api/projects/default/skills-sources", http.StatusForbidden},
		{"remove a skills source", roleLead, http.MethodDelete, "/api/projects/default/skills-sources/skills-1", http.StatusForbidden},
		// A discobox that could read or rewrite its project's gateways could
		// send its own credentials anywhere (ADR 26-10-16-470 §6).
		{"list the project's gateways", roleLead, http.MethodGet, "/api/projects/default/gateways", http.StatusForbidden},
		{"get a gateway", roleLead, http.MethodGet, "/api/projects/default/gateways/anthropic", http.StatusForbidden},
		{"put a gateway", roleLead, http.MethodPut, "/api/projects/default/gateways/anthropic", http.StatusForbidden},
		{"delete a gateway", roleLead, http.MethodDelete, "/api/projects/default/gateways/anthropic", http.StatusForbidden},
		{"read a person's discobox's request", roleLead, http.MethodGet, "/api/projects/default/secret-requests/sreq-persons", http.StatusForbidden},
		{"approve a person's discobox's request", roleLead, http.MethodPost, "/api/projects/default/secret-requests/sreq-persons/approve", http.StatusForbidden},
		{"approve a gone discobox's request", roleLead, http.MethodPost, "/api/projects/default/secret-requests/sreq-gone/approve", http.StatusForbidden},
		{"approve a person's own request", roleLead, http.MethodPost, "/api/projects/default/secret-requests/sreq-person/approve", http.StatusForbidden},
		// A discobox is never its own creator, so it never answers its own
		// request: a delegation it holds is not a use.
		{"approve its own request", roleWorker, http.MethodPost, "/api/projects/default/secret-requests/sreq-worker/approve", http.StatusForbidden},
		{"approve nothing", roleLead, http.MethodPost, "/api/projects/default/secret-requests/sreq-none/approve", http.StatusNotFound},
		// The listing is filtered to what it was delegated where it is served
		// (ADR 26-09-30-782 §3); the route itself is open to it.
		{"list secrets", roleLead, http.MethodGet, "/api/projects/default/secrets", http.StatusOK},
	})
}

// The listing a discobox reads is filtered to the requests it owns, since the
// route that serves it cannot filter what it answers with.
func TestADiscoboxListsOnlyTheRequestsItOwns(t *testing.T) {
	st := roleStore(t)
	owned, err := st.ListSecretRequests(context.Background(), "proj-1", "", store.OwnedBy("sbx-lead"))
	if err != nil {
		t.Fatalf("list owned: %v", err)
	}
	if len(owned) != 1 || owned[0].ID != "sreq-worker" {
		t.Fatalf("owned = %+v, want only its worker's request", owned)
	}
	all, err := st.ListSecretRequests(context.Background(), "proj-1", "")
	if err != nil || len(all) != 4 {
		t.Fatalf("all = %d requests, %v; want every one for a person", len(all), err)
	}
}

// A discobox writes to or sends into one it created only when that one
// reaches nothing it cannot (ADR 26-10-01-032 §4): otherwise a restricted
// discobox would reach the world by typing into, or posting to, a wider one.
// Reading brings data to the caller and stays open.
func TestSandboxRoleActsOnlyOnDiscoboxesWithinItsEgress(t *testing.T) {
	github := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-github", ProjectID: "proj-1", UserID: "user-1"}
	sealed := Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-sealed", ProjectID: "proj-1", UserID: "user-1"}
	checkRole(t, []roleCase{
		{"type into an unrestricted discobox", github, http.MethodPost, "/api/projects/default/sandboxes/sbx-github-wide/agent/execs/primary/input", http.StatusForbidden},
		{"post to an unrestricted discobox's port", github, http.MethodPost, "/api/projects/default/sandboxes/sbx-github-wide/http/8080/x", http.StatusForbidden},
		{"start an unrestricted discobox", github, http.MethodPost, "/api/projects/default/sandboxes/sbx-github-wide/start", http.StatusForbidden},
		{"write an unrestricted discobox's meta", github, http.MethodPatch, "/api/projects/default/sandboxes/sbx-github-wide/meta", http.StatusForbidden},
		{"push into an unrestricted discobox", github, http.MethodPost, "/api/projects/default/sandboxes/sbx-github-wide/git-origins/primary.git/git-receive-pack", http.StatusForbidden},
		{"read an unrestricted discobox's screen", github, http.MethodGet, "/api/projects/default/sandboxes/sbx-github-wide/agent/execs/primary/screen", http.StatusOK},
		{"type into a narrower discobox", github, http.MethodPost, "/api/projects/default/sandboxes/sbx-github-api/agent/execs/primary/input", http.StatusOK},
		{"type into a wider discobox", sealed, http.MethodPost, "/api/projects/default/sandboxes/sbx-sealed-wider/agent/execs/primary/input", http.StatusForbidden},
		{"wait on a wider discobox", sealed, http.MethodPost, "/api/projects/default/sandboxes/sbx-sealed-wider/agent/execs/primary/wait", http.StatusOK},
		{"an unrestricted caller types into a restricted one", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-sealed/agent/execs/primary/input", http.StatusOK},
		// Passthrough is held to the caller's whether or not either is
		// restricted: an unrestricted caller's traffic is all read.
		{"type into one with passthrough the caller lacks", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-unread/agent/execs/primary/input", http.StatusForbidden},
		{"update one with passthrough the caller lacks", roleLead, http.MethodPatch, "/api/projects/default/sandboxes/sbx-unread", http.StatusForbidden},
		{"read the screen of one with passthrough", roleLead, http.MethodGet, "/api/projects/default/sandboxes/sbx-unread/agent/execs/primary/screen", http.StatusOK},
	})
}

// A discobox reads its whole project's event stream, as it lists its
// sandboxes, and narrows it itself; another project's stays refused (ADR
// 26-11-01-560 §1).
func TestSandboxRoleReadsItsProjectsEventStream(t *testing.T) {
	checkRole(t, []roleCase{
		{"read the project's events", roleLead, http.MethodGet, "/api/projects/default/events", http.StatusOK},
		{"read them by the project's ID", roleWorker, http.MethodGet, "/api/projects/proj-1/events", http.StatusOK},
		{"read another project's events", roleLead, http.MethodGet, "/api/projects/proj-2/events", http.StatusForbidden},
		{"write to the stream", roleLead, http.MethodPost, "/api/projects/default/events", http.StatusForbidden},
	})
}

// A discobox lists and reads its project's pools, so it can create on one by
// name or ID; every other pool route stays a person's, and another project's
// pools stay refused (ADR 26-11-23-743 §1).
func TestSandboxRoleReadsItsProjectsPools(t *testing.T) {
	checkRole(t, []roleCase{
		{"list the project's pools", roleLead, http.MethodGet, "/api/projects/default/pools", http.StatusOK},
		{"read one pool", roleLead, http.MethodGet, "/api/projects/default/pools/pool-1", http.StatusOK},
		{"read one by the project's ID", roleWorker, http.MethodGet, "/api/projects/proj-1/pools/pool-1", http.StatusOK},
		{"list another project's pools", roleLead, http.MethodGet, "/api/projects/proj-2/pools", http.StatusForbidden},
		{"create a pool", roleLead, http.MethodPost, "/api/projects/default/pools", http.StatusForbidden},
		{"update a pool", roleLead, http.MethodPatch, "/api/projects/default/pools/pool-1", http.StatusForbidden},
		{"delete a pool", roleLead, http.MethodDelete, "/api/projects/default/pools/pool-1", http.StatusForbidden},
		{"make a pool the default", roleLead, http.MethodPost, "/api/projects/default/pools/pool-1/default", http.StatusForbidden},
		{"clear a pool's cache", roleLead, http.MethodPost, "/api/projects/default/pools/pool-1/clear-cache", http.StatusForbidden},
		{"read a pool's logs", roleLead, http.MethodGet, "/api/projects/default/pools/pool-1/logs", http.StatusForbidden},
		{"profile a pool's process", roleLead, http.MethodGet, "/api/projects/default/pools/pool-1/pprof/proxy/profile", http.StatusForbidden},
		{"read the project", roleLead, http.MethodGet, "/api/projects/default", http.StatusForbidden},
		{"read pools without the API", Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-persons", ProjectID: "proj-1", UserID: "user-1"}, http.MethodGet, "/api/projects/default/pools", http.StatusForbidden},
	})
}

func TestAdoptionTransfersEveryChildRouteAndNoSecretValues(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	// A person's sandbox has no creator. Adoption alone gives the lead authority.
	req := &model.AdoptionRequest{ProjectID: "proj-1", RequesterSandboxID: "sbx-lead", ChildSandboxID: "sbx-persons", Justification: "manage work"}
	if err := st.CreateAdoptionRequest(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApproveAdoptionRequest(ctx, "proj-1", req.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	authorizer := SandboxRoleAuthorizer{Store: st}
	call := func(principal Principal, method, path string, want bool) {
		t.Helper()
		r := httptest.NewRequestWithContext(WithPrincipal(ctx, principal), method, "/api/projects/proj-1/"+path, nil)
		ok, err := authorizer.Authorize(r)
		if ok != want || (want && err != nil) {
			t.Fatalf("%s %s: %v %v", method, path, ok, err)
		}
	}
	for _, route := range sandboxRole {
		if route.names != childDiscobox && route.names != withinCaller {
			continue
		}
		path := strings.Replace(route.path, "*", "sbx-persons", 1)
		path = strings.ReplaceAll(path, "*", "primary")
		if route.service != "" {
			path += "?service=" + route.service
		}
		method := route.method
		if method == anyMethod {
			method = http.MethodPost
		}
		call(roleLead, method, path, true)
	}
	for _, path := range []string{"sandboxes/sbx-persons/secrets", "secrets/secret/value", "adoption-requests/" + req.ID + "/approve", "adoption-requests/" + req.ID + "/deny"} {
		call(roleLead, http.MethodPost, path, false)
	}
	// Answering the child's requests follows the parent; values never join it.
	call(roleLead, http.MethodPost, "secret-requests/sreq-persons/approve", true)
	owned, err := st.ListSecretRequests(ctx, "proj-1", "", store.OwnedBy("sbx-lead"))
	if err != nil || len(owned) != 2 {
		t.Fatalf("parent request listing: %v %v", owned, err)
	}
	if err := st.ReleaseSandbox(ctx, "proj-1", "sbx-persons", "sbx-lead"); err != nil {
		t.Fatal(err)
	}
	call(roleLead, http.MethodGet, "sandboxes/sbx-persons", false)
	call(roleLead, http.MethodPost, "secret-requests/sreq-persons/approve", false)
}

func TestAdoptionAwayRevokesCreatorAndRestrictedParentCanRelease(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	req := &model.AdoptionRequest{ProjectID: "proj-1", RequesterSandboxID: "sbx-sealed", ChildSandboxID: "sbx-worker", Justification: "read the work"}
	if err := st.CreateAdoptionRequest(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApproveAdoptionRequest(ctx, "proj-1", req.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	authorizer := SandboxRoleAuthorizer{Store: st}
	for _, tc := range []struct {
		caller       string
		method, path string
		allowed      bool
	}{
		{"sbx-lead", "GET", "sandboxes/sbx-worker", false},
		{"sbx-sealed", "GET", "sandboxes/sbx-worker", true},
		{"sbx-sealed", "POST", "sandboxes/sbx-worker/start", false},
		{"sbx-sealed", "POST", "sandboxes/sbx-worker/release", true},
		{"sbx-sealed", "GET", "adoption-requests/" + req.ID, true},
		{"sbx-lead", "GET", "adoption-requests/" + req.ID, false},
	} {
		r := httptest.NewRequestWithContext(WithPrincipal(ctx, Principal{Type: PrincipalTypeSandbox, ProjectID: "proj-1", SandboxID: tc.caller}), tc.method, "/api/projects/proj-1/"+tc.path, nil)
		ok, err := authorizer.Authorize(r)
		if ok != tc.allowed || (tc.allowed && err != nil) {
			t.Fatalf("%+v: %v %v", tc, ok, err)
		}
	}
}

// A discobox refused a box it does not lead is told how to lead it: an
// adoption request a person approves in the console (ADR 26-11-03-970). When
// the adoption rules would refuse that request — the box itself, or one of
// its own leads — it is told why instead, and not told to adopt.
func TestSandboxRoleRefusalNamesAdoption(t *testing.T) {
	authorizer := SandboxRoleAuthorizer{Store: roleStore(t)}
	refusal := func(caller Principal, sandboxID string) string {
		t.Helper()
		ok, err := authorizer.AuthorizeChild(context.Background(), caller, sandboxID, false, "read")
		var status interface{ StatusCode() int }
		if ok || !errors.As(err, &status) || status.StatusCode() != http.StatusForbidden {
			t.Fatalf("%s on %s: ok = %v, err = %v; want a 403", caller.SandboxID, sandboxID, ok, err)
		}
		return err.Error()
	}
	for _, target := range []string{"sbx-persons", "sbx-github-api"} {
		msg := refusal(roleLead, target)
		for _, want := range []string{"direct parent permission required", "discobox adopt " + target + " --reason", "console's inbox"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("refusal for %s = %q, want it to contain %q", target, msg, want)
			}
		}
	}
	for _, tc := range []struct {
		caller Principal
		target string
		why    string
	}{
		{roleLead, "sbx-lead", "cannot adopt itself"},
		{roleWorker, "sbx-lead", "would create a cycle"},
	} {
		msg := refusal(tc.caller, tc.target)
		if strings.Contains(msg, "discobox adopt") || !strings.Contains(msg, "cannot be adopted: ") || !strings.Contains(msg, tc.why) {
			t.Fatalf("refusal of %s on %s = %q, want why it cannot be adopted (%q) and no `discobox adopt`", tc.caller.SandboxID, tc.target, msg, tc.why)
		}
	}
}

func TestSandboxRoleAddressesOnlyLedBindingTargets(t *testing.T) {
	checkRole(t, []roleCase{
		{"grant to child", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-worker/secret-bindings", 200},
		{"unled target", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-persons/secret-bindings", 403},
		{"self", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-lead/secret-bindings", 403},
		{"grandchild", roleLead, http.MethodPost, "/api/projects/default/sandboxes/sbx-noapi-child/secret-bindings", 403},
		{"body cannot choose project target", roleLead, http.MethodPost, "/api/projects/default/secret-bindings", 403},
		{"binding list private", roleLead, http.MethodGet, "/api/projects/default/secret-bindings?target=sbx-worker", 403},
		{"binding get private", roleLead, http.MethodGet, "/api/projects/default/secret-bindings/bind-granted", 403},
		{"cross project", roleLead, http.MethodPost, "/api/projects/elsewhere/sandboxes/sbx-worker/secret-bindings", 403},
	})
}
