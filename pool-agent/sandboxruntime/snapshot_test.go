package sandboxruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"
	"github.com/discobox-ai/discobox/pool-agent/boxvolumes"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

func snapshotCreate(sandboxID string, platform string) *workerapimodel.PoolSandboxCreateRequest {
	return &workerapimodel.PoolSandboxCreateRequest{
		SandboxId: sandboxID,
		Agent:     workerclient.NewOptBundlePin(testAgentPin),
		Bundles: workerclient.NewOptNilBundlePinArray([]workerapimodel.BundlePin{
			{Name: "discobox-platform", Digest: "sha256:" + strings.Repeat(platform, 64)},
			{Name: "discobox-harness-shell", Digest: "sha256:" + strings.Repeat("b", 64)},
		}),
		ProvisionEgress: workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{}),
	}
}

// A snapshot is keyed by what it holds depends on — the base, the pins, the
// features turned off, and the egress it is provisioned under — and by
// nothing of the sandbox whose create asked for it, so every sandbox of a
// plan shares one (ADR 26-10-16-423 §8).
func TestASnapshotIsKeyedByItsPlanAndNothingOfTheSandbox(t *testing.T) {
	r := testDockerRuntime(&DockerSandboxRuntime{projectID: "proj_1", poolID: "pool_1"})
	key := func(base string, req *workerapimodel.PoolSandboxCreateRequest) string {
		t.Helper()
		plan, err := r.newSnapshotPlan(base, req)
		if err != nil {
			t.Fatal(err)
		}
		return plan.Key()
	}
	plain := key("sha256:base", snapshotCreate("sbx_1", "a"))

	other := snapshotCreate("sbx_2", "a")
	other.Egress = workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{DenyByDefault: workerclient.NewOptBool(true)})
	other.SecretEnv = workerclient.NewOptNilPoolSandboxCreateRequestSecretEnv(workerclient.PoolSandboxCreateRequestSecretEnv{"TOKEN": "sentinel"})
	other.Config.Name = workerclient.NewOptString("another")
	if got := key("sha256:base", other); got != plain {
		t.Fatal("the sandbox's own ID, egress level, secrets or name changed its snapshot's key")
	}

	off := snapshotCreate("sbx_1", "a")
	off.Config.Features = workerclient.NewOptSandboxConfigFeatures(workerclient.SandboxConfigFeatures{"brew": {Enabled: false}})
	restricted := snapshotCreate("sbx_1", "a")
	restricted.ProvisionEgress = workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{DenyByDefault: workerclient.NewOptBool(true)})
	for name, got := range map[string]string{
		"another base":             key("sha256:other", snapshotCreate("sbx_1", "a")),
		"another platform":         key("sha256:base", snapshotCreate("sbx_1", "c")),
		"a feature turned off":     key("sha256:base", off),
		"another provision egress": key("sha256:base", restricted),
	} {
		if got == plain {
			t.Errorf("%s: same key as the plain plan", name)
		}
	}
	on := snapshotCreate("sbx_1", "a")
	on.Config.Features = workerclient.NewOptSandboxConfigFeatures(workerclient.SandboxConfigFeatures{"brew": {Enabled: true}})
	if key("sha256:base", on) != plain {
		t.Error("a feature turned on, as every feature is unless turned off, changed the key")
	}
}

// snapshotDaemon answers inspects of one snapshot and of containers running
// it, and nothing else: no build it is asked for can succeed.
func snapshotDaemon(t *testing.T, snapshot, base string) *client.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case snapshot != "" && strings.HasSuffix(r.URL.Path, "/images/"+snapshot+"/json"),
			strings.HasSuffix(r.URL.Path, "/images/img_snap/json"):
			_, _ = w.Write([]byte(`{"Id":"img_snap","RepoTags":["` + snapshotRepository + `:k"],"Config":{"Labels":{"` + snapshotBaseLabel + `":"` + base + `"}}}`))
		case strings.HasSuffix(r.URL.Path, "/containers/ctr_snap/json"):
			_, _ = w.Write([]byte(`{"Id":"ctr_snap","Image":"img_snap","State":{"Status":"running"},"Config":{"Labels":{}}}`))
		case strings.HasSuffix(r.URL.Path, "/images/discobox-sandbox-base:test/json"):
			_, _ = w.Write([]byte(`{"Id":"sha256:base-v2"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return cli
}

// A delivered create starts from its plan's snapshot when the pool has one
// built on the base it would run, and otherwise from the base, with the
// snapshot built behind it — once, and not again soon after it failed.
func TestADeliveredCreateStartsFromItsPlansSnapshot(t *testing.T) {
	req := snapshotCreate("sbx_1", "a")
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	plan, err := r.newSnapshotPlan("sha256:base", req)
	if err != nil {
		t.Fatal(err)
	}

	r.client = snapshotDaemon(t, plan.reference(), "sha256:base")
	if got, key, _, _ := r.deliveredImage(context.Background(), "sha256:base", req); got != "img_snap" || key != plan.Key() {
		t.Fatalf("started from %q (snapshot %q), want the plan's snapshot", got, key)
	}
	// A create with no build policy, from a server before it, gets none.
	unpoliced := snapshotCreate("sbx_1", "a")
	unpoliced.ProvisionEgress = workerclient.OptEgressPolicy{}
	if got, key, _, _ := r.deliveredImage(context.Background(), "sha256:base", unpoliced); got != "sha256:base" || key != "" {
		t.Fatalf("a create with no provisionEgress started from %q, want the base image", got)
	}
	if len(r.snapshots.active) != 0 {
		t.Fatal("a create with no provisionEgress asked for a build")
	}

	// A snapshot of an older base is no snapshot of this plan's.
	r.client = snapshotDaemon(t, plan.reference(), "sha256:old")
	if got, key, _, _ := r.deliveredImage(context.Background(), "sha256:base", req); got != "sha256:base" || key != "" {
		t.Fatalf("started from %q, want the base image", got)
	}
	waitForSnapshotBuilds(t, r)
	if !r.snapshotFailedRecently(plan.Key(), time.Now()) {
		t.Fatal("no build of the plan's snapshot was made, or it did not fail against a daemon that cannot build")
	}
	// Failed within snapshotRetryAfter: the next create starts from the base
	// and asks for no build.
	if got, key, _, _ := r.deliveredImage(context.Background(), "sha256:base", req); got != "sha256:base" || key != "" {
		t.Fatalf("started from %q, want the base image", got)
	}
	r.snapshots.mu.Lock()
	active := len(r.snapshots.active)
	r.snapshots.mu.Unlock()
	if active != 0 {
		t.Fatal("asked again for a build that failed moments ago")
	}
}

func waitForSnapshotBuilds(t *testing.T, r interface{ buildingSnapshots() map[string]bool }) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		if len(r.buildingSnapshots()) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the snapshot build did not finish")
}

// A container started from a snapshot runs the base the snapshot was built
// from: its pins moving restarts it, and only a base moved past that
// rebuilds it.
func TestDeliveredMovedReadsTheBaseOfASnapshot(t *testing.T) {
	for name, tc := range map[string]struct {
		snapshotBase string
		want         deliveredMove
	}{
		"built on the current base": {"sha256:base-v2", movedPins},
		"built on an older base":    {"sha256:base-v1", movedBase},
	} {
		r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), client: snapshotDaemon(t, "", tc.snapshotBase), projectID: "proj_1", poolID: "pool_1", poolEndpoints: proxyagent.PoolEndpoints(""), sandboxBaseImage: "discobox-sandbox-base:test"})
		existing := &Sandbox{ID: "ctr_snap", SandboxID: "sbx_1", Status: StatusRunning}
		got, err := r.deliveredMoved(context.Background(), existing, snapshotCreate("sbx_1", "a"))
		if err != nil || got != tc.want {
			t.Errorf("%s: %v, %v; want %v", name, got, err, tc.want)
		}
	}
}

// buildDaemon plays a daemon a build runs against: the exec it is asked for
// in the container it created "provisions", reading the plan on its stdin
// and exiting with code after writing stderr; what it is asked to place, run,
// stop and commit is recorded.
type buildDaemon struct {
	t       *testing.T
	code    int
	stderr  string
	mu      sync.Mutex
	created container.CreateRequest
	placed  bool
	started bool
	execCmd []string
	plan    []byte
	// bound is what the build's bound directory held when it ran.
	bound   []os.DirEntry
	stopped bool
	// lateExit fails the stop as dockerd does when the killed container's exit
	// event is late, the container exiting moments later; neverExits fails it
	// the same way, the container never exiting.
	lateExit   bool
	neverExits bool
	commitURL  url.Values
	committed  container.Config
}

func (d *buildDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Api-Version", "1.45")
	if strings.HasSuffix(r.URL.Path, "/containers/ctr_build/wait") {
		// Answered without the lock: a container that never exits holds its
		// wait until the caller gives up.
		d.mu.Lock()
		never := d.neverExits
		d.mu.Unlock()
		if never {
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"StatusCode":137}`))
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
		http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
	case strings.HasSuffix(r.URL.Path, "/containers/create"):
		_ = json.NewDecoder(r.Body).Decode(&d.created)
		_, _ = w.Write([]byte(`{"Id":"ctr_build"}`))
	case strings.HasSuffix(r.URL.Path, "/containers/ctr_build/archive"):
		_, _ = io.Copy(io.Discard, r.Body)
		d.placed = true
		w.WriteHeader(http.StatusOK)
	case strings.HasSuffix(r.URL.Path, "/containers/ctr_build/start"):
		d.started = true
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(r.URL.Path, "/containers/ctr_build/exec"):
		var req struct{ Cmd []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		d.execCmd = req.Cmd
		_, _ = w.Write([]byte(`{"Id":"exec_1"}`))
	case strings.HasSuffix(r.URL.Path, "/exec/exec_1/start"):
		// The provisioning reads its plan on stdin, and says how it went on
		// stderr, as the snapshot command does. The request is read whole
		// before the hijack: a connection closed with a request unread is
		// reset, losing what was written on it.
		_, _ = io.Copy(io.Discard, r.Body)
		d.bound, _ = os.ReadDir(d.created.HostConfig.Mounts[0].Source)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			d.t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		_ = buf.Flush()
		d.plan, _ = io.ReadAll(buf.Reader)
		if d.stderr != "" {
			header := []byte{2, 0, 0, 0, 0, 0, 0, byte(len(d.stderr))}
			_, _ = buf.Write(append(header, d.stderr...))
		}
		_ = buf.Flush()
	case strings.HasSuffix(r.URL.Path, "/exec/exec_1/json"):
		_, _ = fmt.Fprintf(w, `{"ID":"exec_1","Running":false,"ExitCode":%d}`, d.code)
	case strings.HasSuffix(r.URL.Path, "/containers/ctr_build/stop"):
		d.stopped = true
		if d.lateExit || d.neverExits {
			http.Error(w, `{"message":"cannot stop container: ctr_build: tried to kill container, but did not receive an exit event"}`, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(r.URL.Path, "/commit"):
		d.commitURL = r.URL.Query()
		_ = json.NewDecoder(r.Body).Decode(&d.committed)
		_, _ = w.Write([]byte(`{"Id":"img_new"}`))
	default:
		http.NotFound(w, r)
	}
}

func buildFixture(t *testing.T, code int, stderr string) (*DockerSandboxRuntime, *buildDaemon, snapshotPlan) {
	t.Helper()
	daemon := &buildDaemon{t: t, code: code, stderr: stderr}
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("c", 64)
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), client: cli, projectID: "proj_1", poolID: "pool_1", poolEndpoints: proxyagent.PoolEndpoints(""),
		agentLayers: &fakeAgentLayers{digest: digest, layer: gzippedAgentLayer(t, "agent")}})
	req := snapshotCreate("sbx_1", "a")
	req.Config.Features = workerclient.NewOptSandboxConfigFeatures(workerclient.SandboxConfigFeatures{"brew": {Enabled: false}})
	plan, err := r.newSnapshotPlan("sha256:base", req)
	if err != nil {
		t.Fatal(err)
	}
	return r, daemon, plan
}

// A build starts the base with the agent placed and an anonymous plan bound
// at /etc/discobox, runs the snapshot command in it as an exec, stops it, and
// commits it tagged by its key with the base, its agent layer and the reclaim
// label; then nothing of it is left (ADR 26-11-03-986 §1).
func TestASnapshotBuildCommitsTheBoxItProvisioned(t *testing.T) {
	r, daemon, plan := buildFixture(t, 0, "")
	if err := r.buildSnapshot(context.Background(), plan, newSnapshotBuild(plan.name(), func() {})); err != nil {
		t.Fatal(err)
	}
	bound := daemon.plan
	if !daemon.started || !slices.Equal(daemon.execCmd, []string{agentlayer.AgentPath, "snapshot"}) || !daemon.stopped {
		t.Errorf("started %v, ran %v, stopped %v; want the snapshot command run in the started box, then the box stopped", daemon.started, daemon.execCmd, daemon.stopped)
	}
	created := daemon.created
	if created.Image != "sha256:base" || created.Entrypoint[0] != "/sbin/init" || !created.HostConfig.Privileged {
		t.Errorf("build container = image %q, entrypoint %v, privileged %v", created.Image, created.Entrypoint, created.HostConfig.Privileged)
	}
	if len(created.Labels) != 2 || created.Labels[agentcontainers.LabelProject] != "proj_1" || created.Labels[agentcontainers.LabelPool] != "pool_1" {
		t.Errorf("build container labels = %v, want its project's and pool's alone", created.Labels)
	}
	// The plan's directory, and the runtime-state volumes every box has.
	if mounts := created.HostConfig.Mounts; mounts[0].Target != agentlayer.SnapshotDir || !reflect.DeepEqual(mounts, boxvolumes.WithRuntimeState(mounts[:1])) {
		t.Errorf("build container mounts = %+v, want the plan's directory and no other bind", mounts)
	}
	if len(daemon.bound) != 0 {
		t.Errorf("the build's bound directory held %v as it ran; the plan goes on stdin, never on a disk", daemon.bound)
	}
	if !daemon.placed {
		t.Error("the agent was not placed in the build container")
	}
	var doc agentlayer.SnapshotPlan
	if err := json.Unmarshal(bound, &doc); err != nil {
		t.Fatalf("the bound plan: %v (%s)", err, bound)
	}
	if doc.ID != plan.buildID() || doc.Pool.Credentials != "" || doc.Features["brew"].Enabled || doc.RuntimeConfig.Proxy == nil {
		t.Errorf("bound plan = %+v", doc)
	}
	// The client sends the familiar name normalized; the daemon stores it as
	// the familiar name, which is what a create inspects.
	if got := daemon.commitURL.Get("repo") + ":" + daemon.commitURL.Get("tag"); got != "docker.io/library/"+plan.reference() {
		t.Errorf("committed as %q, want %q", got, plan.reference())
	}
	labels := daemon.committed.Labels
	if labels[snapshotBaseLabel] != "sha256:base" || labels[snapshotAgentLabel] != "sha256:"+strings.Repeat("c", 64) || labels[harness.ReclaimLabel] != harness.ReclaimLabelValue {
		t.Errorf("snapshot labels = %v", labels)
	}
	// It names its plan, which the pool reports it by (ADR 26-11-17-316 §3).
	var named SnapshotPlanName
	if err := json.Unmarshal([]byte(labels[snapshotPlanLabel]), &named); err != nil || named.Base != "sha256:base" || len(named.Bundles) != 2 || named.Agent != labels[snapshotAgentLabel] {
		t.Errorf("snapshot plan label = %q (%v)", labels[snapshotPlanLabel], err)
	}
	if _, err := os.Stat(filepath.Join(r.snapshotsDir(), plan.buildID())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the build's tree is left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(proxyagent.PoolSandboxMaterialRoot(r.root, "proj_1", "pool_1"), plan.buildID())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the build's proxy material is left: %v", err)
	}
	// Nothing of it was ever among the sandboxes' trees, which the control
	// plane is told of.
	if ids, err := r.StoredSandboxIDs(context.Background()); err != nil || len(ids) != 0 {
		t.Errorf("stored sandboxes = %v, %v; want none", ids, err)
	}
}

// A build whose provisioning failed commits nothing, and says why.
func TestAFailedSnapshotBuildCommitsNothing(t *testing.T) {
	r, daemon, plan := buildFixture(t, 1, `the docker feature failed to provision: exit status 1`)
	err := r.buildSnapshot(context.Background(), plan, newSnapshotBuild(plan.name(), func() {}))
	if err == nil || !strings.Contains(err.Error(), "docker feature failed") || !strings.Contains(err.Error(), "status 1") {
		t.Fatalf("buildSnapshot() = %v, want the provisioning's failure", err)
	}
	if daemon.commitURL != nil {
		t.Fatal("committed a build whose provisioning failed")
	}
}

// What a build left when its pool agent stopped — its container, which may
// still run, its tree, its proxy material — is removed by the sweep, the
// build under way is left alone, and a build whose container could not be
// removed keeps its policy, material and tree for the next pass, since an
// identity with no egress entry is unrestricted.
func TestTheSweepRemovesWhatABuildLeft(t *testing.T) {
	key := strings.Repeat("e", 64)
	left, live, stuck := "snapshot_left", snapshotBuildID(key), snapshotBuildID(strings.Repeat("a", 64))
	var mu sync.Mutex
	var listed url.Values
	removed := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		mu.Lock()
		defer mu.Unlock()
		target := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			listed = r.URL.Query()
			_, _ = w.Write([]byte(`[{"Id":"ctr_treeless","Names":["/discobox-snapshot-pool_1-` + strings.Repeat("f", 24) + `"]},{"Id":"ctr_live","Names":["/discobox-snapshot-pool_1-` + key[:24] + `"]}]`))
		case r.Method == http.MethodDelete && target == "discobox-snapshot-pool_1-"+strings.Repeat("a", 24):
			http.Error(w, `{"message":"removal in progress"}`, http.StatusInternalServerError)
		case r.Method == http.MethodDelete && r.URL.Query().Get("v") != "1":
			t.Errorf("%s removed without its anonymous volumes", target)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && target == "discobox-snapshot-pool_1-left":
			removed = append(removed, target)
			http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
		case r.Method == http.MethodDelete:
			removed = append(removed, target)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), client: cli, projectID: "proj_1", poolID: "pool_1", poolEndpoints: proxyagent.PoolEndpoints("")})
	for _, id := range []string{left, live, stuck} {
		if err := os.MkdirAll(filepath.Join(r.snapshotsDir(), id, "etc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := proxyagent.EnsureSandboxMaterial(r.root, "proj_1", "pool_1", id); err != nil {
			t.Fatal(err)
		}
	}
	r.snapshots.active = map[string]*snapshotBuild{key: {cancel: func() {}}}

	if err := r.sweepSnapshotBuilds(context.Background()); err == nil {
		t.Fatal("a removal that failed was not reported")
	}
	slices.Sort(removed)
	if want := []string{"ctr_treeless", "discobox-snapshot-pool_1-left"}; !slices.Equal(removed, want) {
		t.Errorf("removed %v, want %v", removed, want)
	}
	if filters := listed.Get("filters"); !strings.Contains(filters, agentcontainers.SnapshotBuildPrefix) || !strings.Contains(filters, "pool_1") {
		t.Errorf("listed with filters %s, want this pool's builds", filters)
	}
	material := proxyagent.PoolSandboxMaterialRoot(r.root, "proj_1", "pool_1")
	for _, path := range []string{filepath.Join(r.snapshotsDir(), left), filepath.Join(material, left)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left: %v", path, err)
		}
	}
	for _, id := range []string{live, stuck} {
		for _, path := range []string{filepath.Join(r.snapshotsDir(), id), filepath.Join(material, id)} {
			if _, err := os.Stat(path); err != nil {
				t.Errorf("%s was removed: %v", path, err)
			}
		}
	}
}

// A cache clear removes this pool's snapshots no container runs and forgets
// the plans that failed to build, so a box that came up wrong from one starts
// from scratch next; one a container runs is kept.
func TestAClearRemovesThePoolsSnapshots(t *testing.T) {
	var listed url.Values
	removed := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/images/json"):
			listed = r.URL.Query()
			// The repository holds every pool's snapshots on a shared daemon;
			// another pool's is not this clear's to remove.
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "img_unused", "Labels": map[string]string{agentcontainers.LabelPool: "pool_1"}},
				{"Id": "img_running", "Labels": map[string]string{agentcontainers.LabelPool: "pool_1"}},
				{"Id": "img_other_pool", "Labels": map[string]string{agentcontainers.LabelPool: "pool_2"}},
			})
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/images/img_running"):
			http.Error(w, `{"message":"image is being used by running container"}`, http.StatusConflict)
		case r.Method == http.MethodDelete:
			removed = append(removed, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), client: cli, projectID: "proj_1", poolID: "pool_1"})
	if err := r.recordSnapshotFailure("k", time.Now(), "it failed", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.clearSnapshots(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"img_unused"}) {
		t.Errorf("removed %v, want the unused snapshot alone", removed)
	}
	if filters := listed.Get("filters"); !strings.Contains(filters, snapshotRepository) || strings.Contains(filters, "label") {
		t.Errorf("listed with filters %s, want the snapshot repository alone", filters)
	}
	if r.snapshotFailedRecently("k", time.Now()) {
		t.Error("a clear kept the plans that failed to build")
	}
}

// A failed build is recorded with why it failed, not only when, so the pool
// can report the reason alongside the retry (#339).
func TestAFailedSnapshotBuildRecordsItsReason(t *testing.T) {
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	plan, err := r.newSnapshotPlan("sha256:base", snapshotCreate("sbx_1", "a"))
	if err != nil {
		t.Fatal(err)
	}
	r.requestSnapshot(plan, func(context.Context, snapshotPlan, *snapshotBuild) error {
		return errors.New("feature go failed: exit status 2")
	})
	waitForSnapshotBuilds(t, r)
	record, err := os.ReadFile(r.snapshotFailurePath(plan.Key()))
	if err != nil {
		t.Fatalf("no failure recorded: %v", err)
	}
	if !strings.Contains(string(record), "feature go failed: exit status 2") {
		t.Fatalf("failure record = %q, want it to hold the build's error", record)
	}
}

// A build whose container Docker gave up stopping (the kill's exit event was
// late, as for a build running nested containers) waits out its exit and
// commits it, rather than failing on Docker's stop error.
func TestASnapshotBuildWaitsOutAContainerSlowToExitAfterItsKill(t *testing.T) {
	r, daemon, plan := buildFixture(t, 0, "")
	daemon.lateExit = true
	if err := r.buildSnapshot(context.Background(), plan, newSnapshotBuild(plan.name(), func() {})); err != nil {
		t.Fatalf("build = %v; want the container that exited after its kill committed", err)
	}
	if daemon.commitURL == nil {
		t.Error("the build's container exited after its kill, and was not committed")
	}
}

// A build whose container is still running after Docker gave up stopping it,
// and the wait for its exit ran out, fails saying so and commits nothing.
func TestASnapshotBuildWhoseContainerNeverExitsFailsAndCommitsNothing(t *testing.T) {
	wait := containerStopExitWait
	containerStopExitWait = 200 * time.Millisecond
	t.Cleanup(func() { containerStopExitWait = wait })
	r, daemon, plan := buildFixture(t, 0, "")
	daemon.neverExits = true
	err := r.buildSnapshot(context.Background(), plan, newSnapshotBuild(plan.name(), func() {}))
	if err == nil || !strings.Contains(err.Error(), "stop the build container: the container did not exit after it was stopped") {
		t.Fatalf("build = %v; want it failed saying the build container did not exit", err)
	}
	if daemon.commitURL != nil {
		t.Error("a build container that never exited was committed")
	}
}
