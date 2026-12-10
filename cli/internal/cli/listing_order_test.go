package cli

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
)

// Harness configs and pools made in the same second keep the order the server
// lists them in, which is their creation order to the nanosecond; the API's
// whole-second times cannot tell them apart, and an ID tie-break would put the
// built-in harnesses, seeded together, in random-ID order: in run's picker and
// the console (listHarnessConfigs), in admin harness ls (sortedByRecency), and
// in the console's pools.
func TestRegistrationOrderedListingsKeepTheServersOrderForTies(t *testing.T) {
	const at = `"createdAt":"2026-12-10T02:28:06Z","updatedAt":"2026-12-10T02:28:06Z"`
	const pool = `"projectId":"project-1","providerInstanceId":"prov_1","cpuVcpus":0,"memoryBytes":0,"storageBytes":0,` +
		`"ready":true,"schedulable":true,"degraded":false,"availableCpuVcpus":0,"availableMemoryBytes":0,"availableStorageBytes":0,` +
		`"desiredState":"present","state":"active","generation":1,"observedGeneration":1,` + at
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/project-1":
			_, _ = w.Write([]byte(`{"id":"project-1","name":"P","ownerUserId":"user-1","default":true,"harnessChangesExplained":true,` + at + `}`))
		case "/projects/project-1/harness-configs":
			// Registry order, with IDs that sort the other way round; the last
			// was registered a second earlier, so it still leads.
			_, _ = w.Write([]byte(`{"harnessConfigs":[` +
				`{"id":"hc_z","projectId":"project-1","name":"Claude Code","slug":"claude-code","builtIn":true,"runCommand":[],` + at + `},` +
				`{"id":"hc_m","projectId":"project-1","name":"Codex","slug":"codex","builtIn":true,"runCommand":[],` + at + `},` +
				`{"id":"hc_a","projectId":"project-1","name":"Shell","slug":"shell","builtIn":true,"runCommand":[],` + at + `},` +
				`{"id":"hc_q","projectId":"project-1","name":"Old","slug":"old","builtIn":false,"runCommand":[],"createdAt":"2026-12-10T02:28:05Z","updatedAt":"2026-12-10T02:28:05Z"}]}`))
		case "/projects/project-1/pools":
			_, _ = w.Write([]byte(`{"pools":[` +
				`{"id":"pool_z","name":"first",` + pool + `},` +
				`{"id":"pool_a","name":"second",` + pool + `}]}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	ds := followDataSource(t, server.URL)

	configs, err := ds.app.listHarnessConfigs(t.Context(), ds.client, "project-1")
	if err != nil {
		t.Fatalf("listHarnessConfigs() error = %v", err)
	}
	var slugs []string
	for _, cfg := range configs {
		slugs = append(slugs, cfg.Slug)
	}
	if want := []string{"old", "claude-code", "codex", "shell"}; !slices.Equal(slugs, want) {
		t.Fatalf("harness choices = %v, want %v", slugs, want)
	}
	slugs = slugs[:0]
	for _, cfg := range sortedByRecency(configs, func(cfg apimodel.HarnessConfig) time.Time { return cfg.UpdatedAt }) {
		slugs = append(slugs, cfg.Slug)
	}
	if want := []string{"claude-code", "codex", "shell", "old"}; !slices.Equal(slugs, want) {
		t.Fatalf("harnesses listed = %v, want %v", slugs, want)
	}

	pools, _, err := ds.projectPools(t.Context())
	if err != nil {
		t.Fatalf("projectPools() error = %v", err)
	}
	var names []string
	for _, pool := range pools {
		names = append(names, pool.Name)
	}
	if want := []string{"first", "second"}; !slices.Equal(names, want) {
		t.Fatalf("pools = %v, want %v", names, want)
	}
}
