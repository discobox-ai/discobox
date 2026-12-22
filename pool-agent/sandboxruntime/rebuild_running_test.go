package sandboxruntime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// boxDaemon is a Docker daemon holding at most one sandbox container, which a
// create makes and a removal takes away.
type boxDaemon struct {
	mu sync.Mutex
	// status is the container's Docker status, empty for no container.
	status string
	made   int
	// refuseCreate fails the next container create.
	refuseCreate bool
}

func (d *boxDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Api-Version", "1.45")
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/_ping"):
	case r.Method == http.MethodDelete && strings.Contains(path, "/containers/"):
		d.status = ""
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(path, "/containers/create"):
		if d.refuseCreate {
			d.refuseCreate = false
			http.Error(w, `{"message":"no space"}`, http.StatusInternalServerError)
			return
		}
		d.status, d.made = "created", d.made+1
		_, _ = w.Write([]byte(`{"Id":"ctr_1"}`))
	case strings.HasSuffix(path, "/containers/json"):
		if d.status == "" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"Id":"ctr_1","Labels":{"` + sandboxLabelSandbox + `":"sbx_1"}}]`))
	case strings.HasSuffix(path, "/containers/ctr_1/json") && d.status != "":
		_, _ = w.Write([]byte(`{"Id":"ctr_1","Image":"sha256:base","State":{"Status":"` + d.status + `","Running":` + strconv.FormatBool(d.status == "running") + `},"Config":{"Labels":{"` + sandboxLabelSpec + `":"spec-1","` + sandboxLabelSandbox + `":"sbx_1"}}}`))
	case strings.HasSuffix(path, "/containers/ctr_1/start"):
		d.status = "running"
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(path, "/containers/ctr_1/stop"):
		d.status = "exited"
		w.WriteHeader(http.StatusNoContent)
	case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
		_, _ = w.Write([]byte(`{"Id":"sha256:base"}`))
	default:
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	}
}

func (d *boxDaemon) set(status string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status = status
}

func (d *boxDaemon) containersMade() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.made
}

func newBoxRuntime(t *testing.T) (*DockerSandboxRuntime, *boxDaemon) {
	t.Helper()
	state := withTestRoot(t)
	daemon := &boxDaemon{}
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox-sandbox-base:test"}), daemon
}

func boxCreate(start bool) *workerapimodel.PoolSandboxCreateRequest {
	return &workerapimodel.PoolSandboxCreateRequest{
		SandboxId:             "sbx_1",
		Config:                workerapimodel.SandboxConfig{SpecFingerprint: workerclient.NewOptString("spec-1"), Start: workerclient.NewOptBool(start)},
		Agent:                 workerclient.NewOptBundlePin(testAgentPin),
		Bundles:               workerclient.NewOptNilBundlePinArray(replacePlatformPins()),
		ResolvedHarnessConfig: workerclient.NewOptResolvedHarnessConfig(workerclient.ResolvedHarnessConfig{}),
	}
}

// The Docker half of TestACreateSentBeforeAStopDoesNotStartTheSandbox, through
// CreateSandbox: a create whose epoch a stop has moved makes no container, and
// one sent on the current epoch does.
func TestADockerCreateSentBeforeAStopIsRefused(t *testing.T) {
	r, daemon := newBoxRuntime(t)
	r.authorizeStart = func(_ context.Context, _ string, epoch int64) error {
		if epoch != 2 {
			return errors.New("superseded")
		}
		return nil
	}
	overtaken := boxCreate(true)
	overtaken.StartEpoch.SetTo(1)
	if _, err := r.CreateSandbox(t.Context(), overtaken); !errors.Is(err, ErrStartNotAuthorized) {
		t.Fatalf("create sent before the stop = %v, want it refused", err)
	}
	if made := daemon.containersMade(); made != 0 {
		t.Fatalf("a refused create made %d containers", made)
	}
	current := boxCreate(true)
	current.StartEpoch.SetTo(2)
	_, err := r.CreateSandbox(t.Context(), current)
	if errors.Is(err, ErrStartNotAuthorized) {
		t.Fatalf("create on the current epoch = %v, want it allowed", err)
	}
	if os.Getuid() != 0 {
		t.Skip("making the container's volumes requires root")
	}
	if made := daemon.containersMade(); made != 1 {
		t.Fatalf("create on the current epoch made %d containers (%v), want one", made, err)
	}
}

// A running container removed because its delivered source declares project
// configuration is replaced by one that is started, though the create that
// makes it asks for no start. One put down while it had no container stays
// down, and the record is used once.
func TestAContainerRemovedForItsProjectLayerComesBackAsItWas(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// between runs after the removal and before the create.
		between   func(*testing.T, *DockerSandboxRuntime, *boxDaemon)
		wantStart bool
	}{
		{"nothing between", func(*testing.T, *DockerSandboxRuntime, *boxDaemon) {}, true},
		{"a create that failed", func(t *testing.T, r *DockerSandboxRuntime, d *boxDaemon) {
			d.refuseCreate = true
			// Its own epoch, so the create that follows does not read this
			// one's outcome.
			failed := boxCreate(false)
			failed.StartEpoch.SetTo(1)
			if _, err := r.CreateSandbox(ctx, failed); err == nil {
				t.Fatal("the refused create succeeded")
			}
		}, true},
		{"a create that made it and did not start it", func(_ *testing.T, _ *DockerSandboxRuntime, d *boxDaemon) {
			d.set("created")
		}, true},
		{"a stop", func(t *testing.T, r *DockerSandboxRuntime, _ *boxDaemon) {
			if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
				t.Fatalf("stop = %v, want it to succeed: the sandbox will not come back up", err)
			}
			if err := r.StopSandbox(ctx, "sbx_1", nil); !errors.Is(err, ErrNoContainer) {
				t.Fatalf("second stop = %v, want ErrNoContainer", err)
			}
		}, false},
		{"an archive", func(t *testing.T, r *DockerSandboxRuntime, _ *boxDaemon) {
			if err := r.ArchiveSandbox(ctx, "sbx_1"); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a removal that stopped it and failed", func(_ *testing.T, _ *DockerSandboxRuntime, d *boxDaemon) {
			d.set("exited")
		}, true},
		{"a restart", func(t *testing.T, r *DockerSandboxRuntime, _ *boxDaemon) {
			if err := r.RestartSandbox(ctx, "sbx_1", nil); !errors.Is(err, ErrNoContainer) {
				t.Fatalf("restart = %v, want ErrNoContainer", err)
			}
		}, true},
		{"a stop once its container is back", func(t *testing.T, r *DockerSandboxRuntime, d *boxDaemon) {
			d.set("created")
			if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
				t.Fatal(err)
			}
			d.set("")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, daemon := newBoxRuntime(t)
			if err := os.MkdirAll(r.sandboxRoot("sbx_1"), 0o755); err != nil {
				t.Fatal(err)
			}
			daemon.set("running")
			sb, err := r.GetSandbox(ctx, "sbx_1")
			if err != nil {
				t.Fatal(err)
			}
			if err := r.rebuildForProjectLayer(ctx, sb); err != nil {
				t.Fatal(err)
			}
			if _, err := r.GetSandbox(ctx, "sbx_1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the container is still there: %v", err)
			}
			tc.between(t, r, daemon)

			recorded, err := r.rebuildsRunning("sbx_1")
			if err != nil || recorded != tc.wantStart {
				t.Fatalf("recorded as running = %v, %v; want %v", recorded, err, tc.wantStart)
			}
			if os.Getuid() != 0 {
				t.Skip("making the container's volumes requires root")
			}

			// `starting` is published on the way into a start. The start itself
			// then fails here, since the runtime has no agent to place.
			var mu sync.Mutex
			starting := false
			r.statePublisher.Store(func(_ context.Context, batch SandboxStateBatch) error {
				mu.Lock()
				defer mu.Unlock()
				for _, state := range batch.States {
					starting = starting || state.State == StateStarting
				}
				return nil
			})
			made := daemon.containersMade()
			_, err = r.CreateSandbox(ctx, boxCreate(false))
			mu.Lock()
			defer mu.Unlock()
			if daemon.containersMade() != made+1 || starting != tc.wantStart || (err != nil) != tc.wantStart {
				t.Fatalf("made %d, starting %v, err %v; want one container, started %v", daemon.containersMade()-made, starting, err, tc.wantStart)
			}
		})
	}
}

// Once a container has started, the record is spent: a sandbox that goes down
// after that stays down.
func TestAStartSpendsTheRecordOfARebuild(t *testing.T) {
	r, daemon := newBoxRuntime(t)
	r.agentReadyTimeout = time.Millisecond
	if err := os.MkdirAll(r.sandboxRoot("sbx_1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.recordRebuildRunning("sbx_1"); err != nil {
		t.Fatal(err)
	}
	daemon.set("created")
	// The start fails once its container runs, since no agent answers in it.
	_ = r.StartSandbox(t.Context(), "sbx_1", nil)
	if sb, err := r.GetSandbox(t.Context(), "sbx_1"); err != nil || sb.Status != StatusRunning {
		t.Fatalf("sandbox = %+v, %v; want its container started", sb, err)
	}
	if recorded, err := r.rebuildsRunning("sbx_1"); err != nil || recorded {
		t.Fatalf("recorded as running = %v, %v; want the record spent", recorded, err)
	}
}
