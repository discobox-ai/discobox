package agentcontainers

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
)

func TestOwnedBy(t *testing.T) {
	labels := func(project, pool string, managed bool) map[string]string {
		l := map[string]string{LabelProject: project, LabelPool: pool}
		if managed {
			l[LabelManaged] = "true"
		}
		return l
	}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		names  []string
		want   bool
	}{
		{"sandbox", labels("prj", "pool_1", true), []string{"/sb"}, true},
		{"snapshot build", labels("prj", "pool_1", false), []string{"/" + SnapshotBuildName("pool_1", "abc")}, true},
		{"build named without the slash", labels("prj", "pool_1", false), []string{SnapshotBuildName("pool_1", "abc")}, true},
		{"sibling pool's sandbox", labels("prj", "pool_2", true), []string{"/sb"}, false},
		{"sibling pool's build", labels("prj", "pool_2", false), []string{"/" + SnapshotBuildName("pool_2", "abc")}, false},
		{"build named for another pool", labels("prj", "pool_1", false), []string{"/" + SnapshotBuildName("pool_10", "abc")}, false},
		{"another project's sandbox", labels("prj_2", "pool_1", true), []string{"/sb"}, false},
		{"labeled container of no agent kind", labels("prj", "pool_1", false), []string{"/console"}, false},
		{"no labels", nil, []string{"/" + SnapshotBuildName("pool_1", "abc")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := OwnedBy("prj", "pool_1", tc.labels, tc.names); got != tc.want {
				t.Errorf("OwnedBy = %v, want %v", got, tc.want)
			}
		})
	}
	if OwnedBy("", "", map[string]string{LabelManaged: "true"}, nil) {
		t.Error("an empty project and pool own a container with neither label")
	}
}

// fakeDaemon lists containers and records removals; one removal can be made
// to fail, and one to answer that the container is already gone.
type fakeDaemon struct {
	list     string
	refuse   string
	gone     string
	mu       sync.Mutex
	query    string
	removed  []string
	listCode int
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
		if d.listCode != 0 {
			w.WriteHeader(d.listCode)
			_, _ = w.Write([]byte(`{"message":"daemon is unwell"}`))
			return
		}
		d.query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(d.list))
	case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		d.removed = append(d.removed, id+"?"+r.URL.RawQuery)
		switch id {
		case d.refuse:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"device or resource busy"}`))
		case d.gone:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no such container"}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (d *fakeDaemon) removedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var ids []string
	for _, r := range d.removed {
		ids = append(ids, r[:strings.Index(r, "?")])
	}
	return ids
}

func newClient(t *testing.T, d *fakeDaemon) *client.Client {
	t.Helper()
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithAPIVersion("1.44"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

const listing = `[
	{"Id":"sb-1","Names":["/sb-1"],"Labels":{"discobox.sandbox.managed":"true","discobox.project_id":"prj","discobox.pool_id":"pool_1"}},
	{"Id":"build-1","Names":["/discobox-snapshot-pool_1-abc"],"Labels":{"discobox.project_id":"prj","discobox.pool_id":"pool_1"}},
	{"Id":"sb-2","Names":["/sb-2"],"Labels":{"discobox.sandbox.managed":"true","discobox.project_id":"prj","discobox.pool_id":"pool_2"}},
	{"Id":"other","Names":["/other"],"Labels":{"discobox.project_id":"prj","discobox.pool_id":"pool_1"}}
]`

func TestRemovePoolRemovesOnlyThePoolsAgentContainers(t *testing.T) {
	d := &fakeDaemon{list: listing, gone: "build-1"}
	if err := RemovePool(t.Context(), newClient(t, d), "prj", "pool_1"); err != nil {
		t.Fatalf("RemovePool: %v", err)
	}
	if got := d.removedIDs(); !slices.Equal(got, []string{"sb-1", "build-1"}) {
		t.Errorf("removed %v, want [sb-1 build-1]", got)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range d.removed {
		if !strings.Contains(r, "force=1") || !strings.Contains(r, "v=1") {
			t.Errorf("removal %s is not forced with its volumes", r)
		}
	}
	for _, want := range []string{"all=1", "discobox.project_id%3Dprj", "discobox.pool_id%3Dpool_1"} {
		if !strings.Contains(d.query, want) {
			t.Errorf("listing query %q lacks %s", d.query, want)
		}
	}
}

func TestRemovePoolReportsEveryFailureAfterTryingAll(t *testing.T) {
	d := &fakeDaemon{list: listing, refuse: "sb-1"}
	err := RemovePool(t.Context(), newClient(t, d), "prj", "pool_1")
	if err == nil || !strings.Contains(err.Error(), "sb-1") {
		t.Fatalf("RemovePool = %v, want sb-1's failure", err)
	}
	if got := d.removedIDs(); !slices.Equal(got, []string{"sb-1", "build-1"}) {
		t.Errorf("removed %v, want both tried", got)
	}
}

func TestRemovePoolFailsWhenTheListFails(t *testing.T) {
	d := &fakeDaemon{listCode: http.StatusInternalServerError}
	if err := RemovePool(t.Context(), newClient(t, d), "prj", "pool_1"); err == nil {
		t.Fatal("RemovePool succeeded without a listing")
	}
}

func TestRemovePoolRequiresBothIDs(t *testing.T) {
	d := &fakeDaemon{list: listing}
	for _, ids := range [][2]string{{"", "pool_1"}, {"prj", ""}} {
		if err := RemovePool(t.Context(), newClient(t, d), ids[0], ids[1]); err == nil {
			t.Errorf("RemovePool(%q, %q) succeeded", ids[0], ids[1])
		}
	}
	if got := d.removedIDs(); len(got) != 0 {
		t.Errorf("removed %v without both IDs", got)
	}
}
