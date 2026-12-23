package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// snapshotsSource is the console's data source against a server holding one
// pool with reportedSnapshots and one box made from its first held snapshot.
func snapshotsSource(t *testing.T, startedFrom string) *apiDataSource {
	t.Helper()
	box := strings.Replace(sandboxRuntime("sandbox-1", "one", ""), `"observedGeneration":1`, `"observedGeneration":1`+startedFrom, 1)
	var pool bytes.Buffer
	if err := writeJSON(&pool, poolWithSnapshots(reportedSnapshots)); err != nil {
		t.Fatal(err)
	}
	server := completionServer(t, map[string]string{
		"/projects/project-1":                     `{"id":"project-1","name":"one","default":true,"ownerUserId":"user-1","defaultPoolId":"pool-1","createdAt":"2026-08-27T11:00:00Z","updatedAt":"2026-08-27T11:00:00Z"}`,
		"/projects/project-1/pools":               `{"pools":[` + pool.String() + `]}`,
		"/projects/project-1/pools/pool-1":        pool.String(),
		"/projects/project-1/sandboxes/sandbox-1": box,
	})
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	return &apiDataSource{app: &App{serverURL: server.URL}, client: client, projectID: "project-1"}
}

// The console's pool card lists what each pool holds, builds and failed to
// build, as `admin pool get` does, with a failed build's reason whole and
// escaped (ADR 26-11-17-316 §7).
func TestPoolSnapshotsCardShowsHeldBuildingAndFailed(t *testing.T) {
	card, err := snapshotsSource(t, "").PoolSnapshots(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Pool Default (default)",
		"Snapshots: 2 held, 2 building, 1 failed",
		"3f2a91c0e4d1  held, built ",
		" · 3.0GiB, 2 boxes\n  discobox-platform@aaaaaaaaaaaa discobox-harness-shell@bbbbbbbbbbbb off: docker,brew\n",
		"9b9b9b9b9b9b  building, started ",
		// What a running build runs in and is provisioning (ADR 26-11-23-004 §7).
		" · in snap-9b9b9b9b, docker: install\\x1b[2J, 2/3 done\n",
		"7c7c7c7c7c7c  queued, asked ",
		"e1e1e1e1e1e1  failed ",
		" · retry after ",
		"\n  (not recorded)\n  its provisioning failed (status 2): \\x1b[31mfeature go failed",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("card lacks %q:\n%s", want, card)
		}
	}
	if strings.Contains(card, "\x1b") {
		t.Errorf("a build's error reached the card raw:\n%q", card)
	}
}

// The started-from card names the snapshot and the plan its pool lists it
// under, says "not reported" rather than guessing the base for a box whose
// agent did not say, and follows with the pool's snapshots.
func TestStartedFromCard(t *testing.T) {
	for name, tc := range map[string]struct {
		startedFrom string
		want        []string
	}{
		"a listed snapshot": {`,"startedFrom":{"from":"snapshot","snapshot":"3f2a91c0e4d1aaaaaaaaaaaa"}`, []string{
			"Started from: snapshot 3f2a91c0e4d1\n",
			"Plan:         discobox-platform@aaaaaaaaaaaa discobox-harness-shell@bbbbbbbbbbbb off: docker,brew",
			"Pool Default\n",
		}},
		"a snapshot no longer listed": {`,"startedFrom":{"from":"snapshot","snapshot":"ffffffffffffffff"}`, []string{
			"Started from: snapshot ffffffffffff", "not listed by its pool",
		}},
		"a warm image no longer listed": {`,"startedFrom":{"from":"warm","warm":"eeeeeeeeeeeeeeee","commit":"abcdef0123456789"}`, []string{
			"Started from: warm eeeeeeeeeeee at abcdef012345", "Warm image:   not listed by its pool",
		}},
		"the base":     {`,"startedFrom":{"from":"base"}`, []string{"Started from: base"}},
		"not reported": {"", []string{"Started from: not reported"}},
	} {
		card, err := snapshotsSource(t, tc.startedFrom).StartedFrom(t.Context(), "", "sandbox-1")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, want := range tc.want {
			if !strings.Contains(card, want) {
				t.Errorf("%s: card lacks %q:\n%s", name, want, card)
			}
		}
		if !strings.Contains(card, "Snapshots: 2 held") {
			t.Errorf("%s: card lacks its pool's snapshots:\n%s", name, card)
		}
	}
}

// A pool that cannot be read is said to be, never taken for one that no longer
// lists the snapshot: a passing error must not make a held snapshot look gone.
func TestStartedFromCardSaysItsPoolCannotBeRead(t *testing.T) {
	box := strings.Replace(sandboxRuntime("sandbox-1", "one", ""), `"observedGeneration":1`, `"observedGeneration":1,"startedFrom":{"from":"snapshot","snapshot":"3f2a91c0e4d1aaaaaaaaaaaa"}`, 1)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/projects/project-1/sandboxes/sandbox-1" {
			_, _ = w.Write([]byte(box))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"forbidden"}`))
	}))
	t.Cleanup(server.Close)
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	ds := &apiDataSource{app: &App{serverURL: server.URL}, client: client, projectID: "project-1"}
	card, err := ds.StartedFrom(t.Context(), "", "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(card, "Started from: snapshot 3f2a91c0e4d1") || !strings.Contains(card, "Plan:         its pool cannot be read: ") {
		t.Errorf("card = %q, want the pool's read failure named", card)
	}
	if strings.Contains(card, "not listed") || strings.Contains(card, "Snapshots:") {
		t.Errorf("an unread pool was described:\n%s", card)
	}
}
