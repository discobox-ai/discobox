package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// poolJSON is one pool as the server returns it, named name.
func poolJSON(id, name string) string {
	// The server's listing shape: the instance by ID only, never preloaded
	// (store.ListPools).
	return `{"id":"` + id + `","projectId":"project-1","name":"` + name + `","providerInstanceId":"provider-1",` +
		`"cpuVcpus":2,"memoryBytes":4294967296,"storageBytes":0,"health":"ready","ready":true,"schedulable":true,"degraded":false,` +
		`"availableCpuVcpus":0,"availableMemoryBytes":0,"availableStorageBytes":0,"desiredState":"present","state":"active",` +
		`"generation":1,"observedGeneration":1,"createdAt":"2026-08-27T12:00:00Z","updatedAt":"2026-08-27T12:00:00Z"}`
}

const poolsTestProject = `{"id":"project-1","name":"p","defaultPoolId":"pool-1","default":true,"ownerUserId":"user-1",` +
	`"harnessChangesExplained":true,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`

var poolsTestProviders = `{"providers":[` + providerJSON("provider-1", "lab") + `]}`

// poolsTestSource is a data source on a fake API that answers with handler.
func poolsTestSource(t *testing.T, handler http.HandlerFunc) *apiDataSource {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(handler))
	t.Cleanup(server.Close)
	client, err := apiclientgen.NewClient(server.URL, apiclientgen.WithClient(&http.Client{Transport: textPlainErrorTransport{}}))
	if err != nil {
		t.Fatal(err)
	}
	return &apiDataSource{app: &App{}, client: client, projectID: "project-1"}
}

// The Pools page's listing carries what its rows draw, the provider by name,
// and every server-written text made safe to draw.
func TestPoolsCarryStateReadinessProviderAndSizes(t *testing.T) {
	ds := poolsTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/projects/project-1/pools":
			_, _ = w.Write([]byte(`{"pools":[` + poolJSON("pool-1", `evil\u001b[2J`) + `]}`))
		case "/api/projects/project-1":
			_, _ = w.Write([]byte(poolsTestProject))
		case "/api/projects/project-1/providers":
			_, _ = w.Write([]byte(poolsTestProviders))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	pools, err := ds.Pools(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 1 {
		t.Fatalf("pools = %+v, want one", pools)
	}
	got := pools[0]
	if !got.Default || got.State != "active" || !got.Ready || got.ProviderID != "provider-1" || got.Provider != "lab" ||
		got.CPUVCPUs != 2 || got.MemoryBytes != 4<<30 {
		t.Fatalf("pool = %+v, want the default, active and ready on lab at 2 vCPUs and 4 GiB", got)
	}
	if strings.ContainsRune(got.Name, 0x1b) || got.Name != `evil\x1b[2J` {
		t.Fatalf("name = %q, want the escape sequence made inert", got.Name)
	}
}

// The create form's provider rows are `admin provider ls`'s listing.
func TestProviderInstancesListsTheProjectsInstances(t *testing.T) {
	ds := poolsTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/projects/project-1/providers" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"providers":[` + providerJSON("prov_1", "lab") + `]}`))
	})
	providers, err := ds.ProviderInstances(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || providers[0] != (tui.ProviderInstance{ID: "prov_1", Name: "lab", Type: "docker"}) {
		t.Fatalf("providers = %+v, want lab", providers)
	}
}

// Create sends what `admin pool create` sends for a name, a provider and an
// OS, and nothing for the sizes the page leaves to the provider.
func TestCreatePoolSendsNameProviderAndOS(t *testing.T) {
	ds := poolsTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/projects/project-1/pools" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body) != 3 || body["name"] != "work" || body["providerInstanceId"] != "provider-1" || body["sandboxOs"] != "darwin" {
			t.Errorf("body = %+v, want the name, provider and OS only", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(poolJSON("pool-new", "work")))
	})
	got, err := ds.CreatePool(context.Background(), "", tui.NewPool{Name: "work", ProviderID: "provider-1", SandboxOS: "darwin"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "pool-new" || got.Name != "work" {
		t.Fatalf("created = %+v, want pool-new", got)
	}
}

// An edit sends only what changed, as `admin pool update` sends only the flags
// given.
func TestUpdatePoolSendsOnlyTheName(t *testing.T) {
	ds := poolsTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/projects/project-1/pools/pool-1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body) != 1 || body["name"] != "renamed" {
			t.Errorf("body = %+v, want the name only", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(poolJSON("pool-1", "renamed")))
	})
	name := "renamed"
	if err := ds.UpdatePool(context.Background(), "", "pool-1", tui.PoolUpdate{Name: &name}); err != nil {
		t.Fatal(err)
	}
}

// The sizes given go in the create and the edit, in the API's units; a size
// left zero is not sent, so the provider's default holds.
func TestPoolSizesAreSentOnlyWhenGiven(t *testing.T) {
	var bodies []map[string]any
	ds := poolsTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(poolJSON("pool-1", "work")))
	})
	if _, err := ds.CreatePool(context.Background(), "", tui.NewPool{Name: "work", ProviderID: "provider-1", CPUVCPUs: 2, MemoryBytes: 8 << 30}); err != nil {
		t.Fatal(err)
	}
	storage := int64(20 << 30)
	if err := ds.UpdatePool(context.Background(), "", "pool-1", tui.PoolUpdate{StorageBytes: &storage}); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 {
		t.Fatalf("bodies = %+v, want a create and an update", bodies)
	}
	create, update := bodies[0], bodies[1]
	if create["cpuVcpus"] != float64(2) || create["memoryBytes"] != float64(8<<30) || create["storageBytes"] != nil {
		t.Errorf("create = %+v, want cpus and memory, no storage", create)
	}
	if len(update) != 1 || update["storageBytes"] != float64(20<<30) {
		t.Errorf("update = %+v, want the storage alone", update)
	}
}

// Remove, set default and clear default are each the one call the matching
// `admin pool` command makes.
func TestPoolActionsCallTheirRoutes(t *testing.T) {
	var got []string
	ds := poolsTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodDelete:
			if strings.HasSuffix(r.URL.Path, "/default") {
				_, _ = w.Write([]byte(poolsTestProject))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = w.Write([]byte(poolsTestProject))
		}
	})
	ctx := context.Background()
	if err := ds.SetDefaultPool(ctx, "", "pool-2"); err != nil {
		t.Fatalf("set default: %v", err)
	}
	if err := ds.UnsetDefaultPool(ctx, "", "pool-2"); err != nil {
		t.Fatalf("unset default: %v", err)
	}
	if err := ds.DeletePool(ctx, "", "pool-2"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	want := []string{
		"PUT /api/projects/project-1/pools/pool-2/default",
		"DELETE /api/projects/project-1/pools/pool-2/default",
		"DELETE /api/projects/project-1/pools/pool-2",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests = %v, want %v", got, want)
	}
}

// A discobox reads its project's pools but neither the project nor its provider
// instances (ADR 26-11-23-743 §1): the page lists them all the same, with none
// marked the default and each provider shown by its ID (ProviderID). Any other
// failure is the read's, not a column quietly turned into IDs.
func TestPoolsListWhenTheProjectAndProviderNamesAreRefused(t *testing.T) {
	status := http.StatusForbidden
	ds := poolsTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/projects/project-1/pools" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pools":[` + poolJSON("pool-1", "work") + `]}`))
			return
		}
		code := http.StatusForbidden
		if r.URL.Path == "/api/projects/project-1/providers" {
			code = status
		}
		// The server's role check answers in plain text.
		http.Error(w, "sandbox role permission required", code)
	})
	pools, err := ds.Pools(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 1 || pools[0].ProviderID != "provider-1" || pools[0].Provider != "" || pools[0].Default {
		t.Fatalf("pools = %+v, want the pool unmarked, with its provider by ID only", pools)
	}
	status = http.StatusInternalServerError
	if _, err := ds.Pools(context.Background(), ""); err == nil {
		t.Fatal("a provider listing that failed, not refused, should fail the read")
	}
}

// A pool's recorded error is carried on one line, made safe to draw.
func TestPoolsCarryTheirError(t *testing.T) {
	pool := apimodel.Pool{ErrorMessage: apiclientgen.NewOptString("no\nroom\x1b[2J")}
	if got := toTUIPool(pool, "").Message; got != `no room\x1b[2J` {
		t.Fatalf("message = %q, want one inert line", got)
	}
}

// A pool the server has been told to delete is listed until it is torn down,
// and carries that.
func TestPoolsCarryRemoval(t *testing.T) {
	pool := apimodel.Pool{ID: "pool-1", DesiredState: apiclientgen.PoolDesiredStateDeleted, Ready: true}
	if !toTUIPool(pool, "").Removing {
		t.Fatal("a pool whose desired state is deleted should be Removing")
	}
	pool.DesiredState = apiclientgen.PoolDesiredStatePresent
	if toTUIPool(pool, "").Removing {
		t.Fatal("a pool meant to be present should not be Removing")
	}
}

// An instance with no name is offered by its ID, made safe to draw, while the
// ID a create sends stays as the server wrote it.
func TestProviderInstanceWithNoNameIsShownByItsID(t *testing.T) {
	ds := poolsTestSource(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"providers":[` + providerJSON(`p\u001b[2J`, "") + `]}`))
	})
	providers, err := ds.ProviderInstances(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || providers[0].Name != `p\x1b[2J` || providers[0].ID != "p\x1b[2J" {
		t.Fatalf("providers = %+v, want the escaped ID as the name and the raw ID kept", providers)
	}
}

// Every text a pool's own agent or server writes is made inert in the single
// pool's table, as it is in the listing.
func TestWritePoolEscapesServerText(t *testing.T) {
	const evil = "x\x1b[2J"
	pool := &apimodel.Pool{ID: evil, Name: evil, ProviderInstanceId: evil, State: apiclientgen.PoolState(evil), ErrorMessage: apiclientgen.NewOptString("exit status 1\noutput: " + evil),
		LastRestart:  apiclientgen.NewOptPoolRestart(apimodel.PoolRestart{Reason: evil}),
		ApplyFailure: apiclientgen.NewOptPoolApplyFailure(apimodel.PoolApplyFailure{Reason: evil})}
	var out strings.Builder
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	if err := (&App{output: "table"}).writePool(cmd, pool, readPoolSnapshots(t.Context(), nil, "", *pool)); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(out.String(), 0x1b) {
		t.Fatalf("output holds a raw escape: %q", out.String())
	}
	if want := `exit status 1 output: x\x1b[2J`; !strings.Contains(out.String(), want) {
		t.Fatalf("output = %q, want the message on one line as %q", out.String(), want)
	}
}
