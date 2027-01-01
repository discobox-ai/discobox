package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentlayer"
	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// liveReadRuntime is a pool with two running sandboxes and a stopped one, that
// lists snapshots or fails to.
type liveReadRuntime struct {
	*sandboxruntime.MemorySandboxRuntime
	snapshots *sandboxruntime.SnapshotReport
	err       error
}

func (r *liveReadRuntime) Snapshots(context.Context) (*sandboxruntime.SnapshotReport, error) {
	return r.snapshots, r.err
}

var liveReadSampledAt = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

func newLiveReadRouter(t *testing.T) (*liveReadRuntime, func(path, token string) *httptest.ResponseRecorder, func(projectID, poolID, sandboxID string, scopes ...string) string) {
	t.Helper()
	publicKey, sign := testPoolTokenSigner(t)
	runtime := &liveReadRuntime{MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime()}
	for _, sandboxID := range []string{"box-b", "box-off", "box-a"} {
		if _, err := runtime.CreateSandbox(t.Context(), &poolapimodel.PoolSandboxCreateRequest{SandboxId: sandboxID}); err != nil {
			t.Fatal(err)
		}
	}
	if err := runtime.StopSandbox(t.Context(), "box-off", nil); err != nil {
		t.Fatal(err)
	}
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: "project-1", PoolID: "pool-1"},
		Runtime:               runtime,
		ControlPlanePublicKey: publicKey,
		Processes: func(sandboxID string) (poolapimodel.SandboxProcesses, bool) {
			if sandboxID == "box-b" {
				return poolapimodel.SandboxProcesses{}, false
			}
			return poolapimodel.SandboxProcesses{SandboxId: sandboxID, ObservedAt: workerapi.NewOptDateTime(liveReadSampledAt), WindowSeconds: workerapi.NewOptFloat64(30),
				Processes: []poolapimodel.ProcessUsage{{Pid: 7, Command: "go", Cmdline: workerapi.NewOptString("go test"), CpuUsec: 9, Vcpus: workerapi.NewOptFloat64(1.5), VirtualBytes: 2, ResidentBytes: 1}}}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return runtime, func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/project/project-1/pool/pool-1/"+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}, sign
}

// The pool's processes are its running sandboxes', in the shape the control
// plane decodes, and one not measured yet is listed without a sample time.
func TestThePoolListsItsRunningSandboxesProcesses(t *testing.T) {
	_, get, sign := newLiveReadRouter(t)
	resp := get("processes", sign("project-1", "pool-1", "", ScopeProcessRead))
	var body apimodel.ListPoolProcessesBody
	if resp.Code != http.StatusOK || body.UnmarshalJSON(resp.Body.Bytes()) != nil {
		t.Fatalf("processes = %d %s", resp.Code, resp.Body)
	}
	if len(body.Sandboxes) != 2 || body.Sandboxes[0].SandboxId != "box-a" || body.Sandboxes[1].SandboxId != "box-b" {
		t.Fatalf("sandboxes = %+v, want the two running, by ID", body.Sandboxes)
	}
	measured := body.Sandboxes[0]
	if !measured.ObservedAt.Or(time.Time{}).Equal(liveReadSampledAt) || measured.WindowSeconds.Or(0) != 30 || len(measured.Processes) != 1 {
		t.Fatalf("measured = %+v", measured)
	}
	if p := measured.Processes[0]; p.Pid != 7 || p.Command != "go" || p.Cmdline.Or("") != "go test" || p.Vcpus.Or(0) != 1.5 || p.CpuUsec != 9 || p.VirtualBytes != 2 || p.ResidentBytes != 1 {
		t.Errorf("process = %+v", p)
	}
	if unmeasured := body.Sandboxes[1]; unmeasured.ObservedAt.Set || unmeasured.WindowSeconds.Set || len(unmeasured.Processes) != 0 {
		t.Errorf("unmeasured = %+v, want no sample time", unmeasured)
	}
}

// One sandbox's processes are refused for a stopped one with the header that
// tells it from any other conflict, and each route needs its own scope. A token
// that names a sandbox reads no other's.
func TestLiveReadsAreRefusedOutsideTheirScopeAndForAStoppedSandbox(t *testing.T) {
	_, get, sign := newLiveReadRouter(t)
	pool := sign("project-1", "pool-1", "", ScopeProcessRead)
	for name, tc := range map[string]struct {
		path, token string
		want        int
	}{
		"a running sandbox":                       {"sandboxes/box-a/processes", sign("project-1", "pool-1", "box-a", ScopeProcessRead), http.StatusOK},
		"one not measured yet":                    {"sandboxes/box-b/processes", sign("project-1", "pool-1", "box-b", ScopeProcessRead), http.StatusOK},
		"a stopped sandbox":                       {"sandboxes/box-off/processes", sign("project-1", "pool-1", "box-off", ScopeProcessRead), http.StatusConflict},
		"no such sandbox":                         {"sandboxes/box-none/processes", sign("project-1", "pool-1", "box-none", ScopeProcessRead), http.StatusNotFound},
		"another sandbox's token":                 {"sandboxes/box-a/processes", sign("project-1", "pool-1", "box-b", ScopeProcessRead), http.StatusForbidden},
		"a sandbox's token for the whole pool":    {"processes", sign("project-1", "pool-1", "box-a", ScopeProcessRead), http.StatusForbidden},
		"a sandbox's token for the snapshots":     {"snapshots", sign("project-1", "pool-1", "box-a", ScopeSnapshotRead), http.StatusForbidden},
		"processes with the snapshots' scope":     {"processes", sign("project-1", "pool-1", "", ScopeSnapshotRead), http.StatusForbidden},
		"a sandbox's with the snapshots' scope":   {"sandboxes/box-a/processes", sign("project-1", "pool-1", "box-a", ScopeSnapshotRead), http.StatusForbidden},
		"snapshots with the processes' scope":     {"snapshots", pool, http.StatusForbidden},
		"processes with another pool's own token": {"processes", sign("project-1", "pool-2", "", ScopeProcessRead), http.StatusForbidden},
	} {
		resp := get(tc.path, tc.token)
		if resp.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, resp.Code, resp.Body, tc.want)
		}
	}
}

// Snapshots are listed when asked, in the shape the control plane decodes, and
// a listing that fails is an error rather than a pool that holds none.
func TestThePoolListsItsSnapshotsWhenAsked(t *testing.T) {
	runtime, get, sign := newLiveReadRouter(t)
	token := sign("project-1", "pool-1", "", ScopeSnapshotRead)
	builtAt := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	started, retry, size := builtAt.Add(time.Minute), builtAt.Add(time.Hour), int64(3<<30)
	plan := sandboxruntime.SnapshotPlanName{
		Base: "sha256:base", Agent: "sha256:agent", Off: []string{"docker"},
		Bundles: agentlayer.Pins{{Name: "discobox-platform", Digest: "sha256:" + strings.Repeat("a", 64)}, {Name: "discobox-harness-shell", Digest: "sha256:" + strings.Repeat("b", 64)}},
	}
	runtime.snapshots = &sandboxruntime.SnapshotReport{
		Held:     []sandboxruntime.HeldSnapshot{{Key: "k1", Plan: &plan, BuiltAt: builtAt, SizeBytes: &size, LastUsedAt: &builtAt, Boxes: 2}, {Key: "k0", BuiltAt: builtAt}},
		Building: []sandboxruntime.BuildingSnapshot{{Key: "k2", Plan: plan, RequestedAt: builtAt, StartedAt: &started}, {Key: "k3", Plan: plan, RequestedAt: started}},
		Failed:   []sandboxruntime.FailedSnapshot{{Key: "k4", Plan: &plan, FailedAt: builtAt, RetryAfter: retry, Error: "feature go failed"}},
	}
	resp := get("snapshots", token)
	var got apimodel.PoolSnapshots
	if resp.Code != http.StatusOK || got.UnmarshalJSON(resp.Body.Bytes()) != nil {
		t.Fatalf("snapshots = %d %s", resp.Code, resp.Body)
	}
	if len(got.Held) != 2 || len(got.Building) != 2 || len(got.Failed) != 1 {
		t.Fatalf("snapshots = %+v", got)
	}
	held, heldPlan := got.Held[0], got.Held[0].Plan.Or(apimodel.PoolSnapshotPlan{})
	if held.Key != "k1" || held.Boxes != 2 || held.SizeBytes.Or(0) != size || !held.BuiltAt.Equal(builtAt) || !held.LastUsedAt.Set {
		t.Errorf("held = %+v", held)
	}
	if heldPlan.Base != plan.Base || heldPlan.Agent.Or("") != plan.Agent || len(heldPlan.Bundles) != 2 || heldPlan.Bundles[1].Name != "discobox-harness-shell" || len(heldPlan.Off) != 1 {
		t.Errorf("held plan = %+v", heldPlan)
	}
	if got.Held[1].Plan.Set || got.Held[1].SizeBytes.Set {
		t.Errorf("a snapshot with no plan or size was given one: %+v", got.Held[1])
	}
	if !got.Building[0].StartedAt.Set || got.Building[1].StartedAt.Set {
		t.Errorf("building = %+v, want a start on the running build alone", got.Building)
	}
	if f := got.Failed[0]; f.Error.Or("") != "feature go failed" || !f.RetryAfter.Equal(retry) {
		t.Errorf("failed = %+v", f)
	}

	runtime.err = errors.New("the image store is away")
	if resp := get("snapshots", token); resp.Code < 500 || !strings.Contains(resp.Body.String(), "the image store is away") {
		t.Errorf("a failed listing = %d %s, want an error", resp.Code, resp.Body)
	}
}
