package sandboxruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
)

// A spec change that cannot get the sandbox base image must leave the sandbox
// the container it had. Removing it first left a sandbox with a tree and no
// container, which a settled failure keeps for as long as its repair takes
// (ADR 26-10-01-876 §4).
func TestASpecChangeThatCannotGetItsImageKeepsTheContainer(t *testing.T) {
	state := withTestRoot(t)
	var mu sync.Mutex
	var removed []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"ctr_old","Labels":{}}]`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/ctr_old/json"):
			_, _ = w.Write([]byte(`{"Id":"ctr_old","Image":"sha256:old","State":{"Status":"exited"},"Config":{"Labels":{"` + sandboxLabelSpec + `":"spec-old"}}}`))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such image"}`))
		case strings.HasSuffix(path, "/images/create"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"docker.io/discobox/sandbox-base:gone: not found"}`))
		case r.Method == http.MethodDelete || strings.HasSuffix(path, "/stop"):
			mu.Lock()
			removed = append(removed, r.Method+" "+path)
			mu.Unlock()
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
	r := testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox/sandbox-base:gone"})

	_, err = r.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{
		SandboxId: "sbx_1",
		Config: workerapimodel.SandboxConfig{
			SpecFingerprint: workerclient.NewOptString("spec-new"),
		},
		Agent:                 workerclient.NewOptBundlePin(testAgentPin),
		Bundles:               workerclient.NewOptNilBundlePinArray(replacePlatformPins()),
		ResolvedHarnessConfig: workerclient.NewOptResolvedHarnessConfig(workerclient.ResolvedHarnessConfig{}),
	})
	if !errors.Is(err, ErrImageUnavailable) || errors.Is(err, ErrUndelivered) {
		t.Fatalf("CreateSandbox = %v, want ErrImageUnavailable for the base image", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) != 0 {
		t.Fatalf("the existing container was torn down before the new image was in hand: %v", removed)
	}
}

// A create sent again after the agent was replaced under the first finds the
// container that first attempt built and never started. Asked to start, it
// finishes the job — the container is rebuilt and started — instead of
// answering with the stopped one as if the create were done. Not asked to,
// the container it finds is the answer, as for any create that finds one; and
// a container that has run and was stopped is a stop, which a create does not
// undo, however often a parked sandbox's reconcile asks it to start.
func TestACreateAskedToStartFinishesOneThatNeverStartedItsContainer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       string
		start       workerclient.OptBool
		wantRebuild bool
	}{
		{"asked to start", "created", workerclient.NewOptBool(true), true},
		{"not asked to start", "created", workerclient.NewOptBool(false), false},
		{"start not said", "created", workerclient.OptBool{}, false},
		{"stopped after running", "exited", workerclient.NewOptBool(true), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := withTestRoot(t)
			var mu sync.Mutex
			var pulled bool
			var inspected int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Api-Version", "1.45")
				path := r.URL.Path
				switch {
				case strings.HasSuffix(path, "/_ping"):
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
					_, _ = w.Write([]byte(`[{"Id":"ctr_built","Labels":{}}]`))
				case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/ctr_built/json"):
					_, _ = w.Write([]byte(`{"Id":"ctr_built","Image":"sha256:same","State":{"Status":"` + tc.state + `"},"Config":{"Labels":{"` + sandboxLabelSpec + `":"spec-1"}}}`))
				case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
					// The first look, deliveredMoved's, finds the base the
					// container runs: only the pins moved, which a container
					// not running keeps for its next start. Every later one
					// finds none, so a rebuild has to pull.
					mu.Lock()
					inspected++
					first := inspected == 1
					mu.Unlock()
					if first {
						_, _ = w.Write([]byte(`{"Id":"sha256:same"}`))
						return
					}
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
				case strings.HasSuffix(path, "/images/create"):
					// The rebuild's first step; refusing it ends the create
					// there, which is all this needs to see.
					mu.Lock()
					pulled = true
					mu.Unlock()
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			r := testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox-sandbox-base:test"})

			sb, err := r.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{
				SandboxId: "sbx_1",
				Config: workerapimodel.SandboxConfig{
					SpecFingerprint: workerclient.NewOptString("spec-1"),
					Start:           tc.start,
				},
				Agent:                 workerclient.NewOptBundlePin(testAgentPin),
				Bundles:               workerclient.NewOptNilBundlePinArray(replacePlatformPins()),
				ResolvedHarnessConfig: workerclient.NewOptResolvedHarnessConfig(workerclient.ResolvedHarnessConfig{}),
			})
			mu.Lock()
			defer mu.Unlock()
			if pulled != tc.wantRebuild {
				t.Fatalf("rebuilt = %v, want %v (CreateSandbox = %v, %v)", pulled, tc.wantRebuild, sb, err)
			}
			if !tc.wantRebuild && (err != nil || sb == nil || sb.ID != "ctr_built") {
				t.Fatalf("CreateSandbox = %#v, %v; want the container it found", sb, err)
			}
		})
	}
}

// A container keeps the sandbox.json it was built with when its pins move in
// place, so pins that move to an agent that does not read that file's
// apiVersion rebuild the container, stopped or running, which writes one the
// agent reads (ADR 26-11-24-519 §3). Pins that move to an agent that reads it
// leave the container as it is, for its next start to boot on them. That
// covers a pin that moves backwards: an unlabeled agent for a file the
// pool wrote as discobox.ai/sandbox/v1, and an agent pin that moves while
// the bundles do not.
func TestPinsMovedToAnAgentThatDoesNotReadTheFileRebuildTheContainer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		written     string // "" is a container from before the record
		reads       []string
		wantRebuild bool
		// agentAlone is a container recorded as booted on the create's
		// bundles: only its agent pin can have moved.
		agentAlone bool
	}{
		{"a legacy file under an agent that reads both", "", []string{sandboxconfig.APIVersion, sandboxconfig.LegacyAPIVersion}, false, false},
		{"a legacy file under an unlabeled agent", "", nil, false, false},
		{"a legacy file under an agent that reads only the new one", "", []string{sandboxconfig.APIVersion}, true, false},
		{"a new file under an agent that reads both", sandboxconfig.APIVersion, []string{sandboxconfig.APIVersion, sandboxconfig.LegacyAPIVersion}, false, false},
		{"a new file under an unlabeled agent", sandboxconfig.APIVersion, nil, true, false},
		{"a new file under an unlabeled agent, the bundles unmoved", sandboxconfig.APIVersion, nil, true, true},
		{"a new file under an agent that reads it, the bundles unmoved", sandboxconfig.APIVersion, sandboxconfig.ReadAPIVersions, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := withTestRoot(t)
			var mu sync.Mutex
			var pulled bool
			var inspected int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Api-Version", "1.45")
				path := r.URL.Path
				switch {
				case strings.HasSuffix(path, "/_ping"):
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
					_, _ = w.Write([]byte(`[{"Id":"ctr_built","Labels":{}}]`))
				case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/ctr_built/json"):
					_, _ = w.Write([]byte(`{"Id":"ctr_built","Image":"sha256:same","State":{"Status":"exited"},"Config":{"Labels":{"` + sandboxLabelSpec + `":"spec-1","` + sandboxLabelSandbox + `":"sbx_1"}}}`))
				case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
					// deliveredMoved finds the base the container runs, so
					// only the pins moved; a rebuild then has to pull.
					mu.Lock()
					inspected++
					first := inspected == 1 && !tc.agentAlone
					mu.Unlock()
					if first {
						_, _ = w.Write([]byte(`{"Id":"sha256:same"}`))
						return
					}
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
				case strings.HasSuffix(path, "/images/create"):
					mu.Lock()
					pulled = true
					mu.Unlock()
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			layers := &fakeAgentLayers{digest: "sha256:" + strings.Repeat("d", 64), reads: tc.reads}
			r := testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox-sandbox-base:test", agentLayers: layers})
			if tc.written != "" {
				if err := r.recordSandboxConfig("sbx_1", sandboxConfigRecord{APIVersion: tc.written, Layer: "sha256:" + strings.Repeat("e", 64), Writes: tc.written}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.agentAlone {
				pins, _, err := applied(assetcache.Delivery{Agent: testRecordAgent, Bundles: []assetcache.Pin{{Name: "discobox-platform", Digest: replacePlatformPins()[0].Digest}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := r.writePlaced("sbx_1", placedRecord{Container: "ctr_built", Layer: "sha256:layer", Pins: pins}); err != nil {
					t.Fatal(err)
				}
			}

			sb, err := r.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{
				SandboxId:             "sbx_1",
				Config:                workerapimodel.SandboxConfig{SpecFingerprint: workerclient.NewOptString("spec-1")},
				Agent:                 workerclient.NewOptBundlePin(testAgentPin),
				Bundles:               workerclient.NewOptNilBundlePinArray(replacePlatformPins()),
				ResolvedHarnessConfig: workerclient.NewOptResolvedHarnessConfig(workerclient.ResolvedHarnessConfig{}),
			})
			mu.Lock()
			defer mu.Unlock()
			if pulled != tc.wantRebuild {
				t.Fatalf("rebuilt = %v, want %v (CreateSandbox = %v, %v)", pulled, tc.wantRebuild, sb, err)
			}
			if !tc.wantRebuild && (err != nil || sb == nil || sb.ID != "ctr_built") {
				t.Fatalf("CreateSandbox = %#v, %v; want the container it found", sb, err)
			}
		})
	}
}

// An agent that reads no sandbox.json version this pool writes is refused,
// and the sandbox keeps the container it had: the refusal comes before the
// container is removed, as a base image a create cannot get does (ADR
// 26-11-24-519 §2, ADR 26-10-01-876 §4).
func TestAnAgentThatReadsNothingThePoolWritesKeepsTheContainer(t *testing.T) {
	state := withTestRoot(t)
	var mu sync.Mutex
	var removed []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"ctr_built","Labels":{}}]`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/ctr_built/json"):
			_, _ = w.Write([]byte(`{"Id":"ctr_built","Image":"sha256:same","State":{"Status":"exited"},"Config":{"Labels":{"` + sandboxLabelSpec + `":"spec-1","` + sandboxLabelSandbox + `":"sbx_1"}}}`))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			// The base is on the host, so the create gets as far as the
			// container it replaces.
			_, _ = w.Write([]byte(`{"Id":"sha256:same","RepoTags":["discobox-sandbox-base:test"]}`))
		case r.Method == http.MethodDelete || strings.HasSuffix(path, "/stop"):
			mu.Lock()
			removed = append(removed, r.Method+" "+path)
			mu.Unlock()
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
	layers := &fakeAgentLayers{digest: "sha256:" + strings.Repeat("d", 64), reads: []string{"discobox.ai/sandbox/v2"}}
	r := testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox-sandbox-base:test", agentLayers: layers})

	_, err = r.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{
		SandboxId:             "sbx_1",
		Config:                workerapimodel.SandboxConfig{SpecFingerprint: workerclient.NewOptString("spec-1")},
		Agent:                 workerclient.NewOptBundlePin(testAgentPin),
		Bundles:               workerclient.NewOptNilBundlePinArray(replacePlatformPins()),
		ResolvedHarnessConfig: workerclient.NewOptResolvedHarnessConfig(workerclient.ResolvedHarnessConfig{}),
	})
	if err == nil || !strings.Contains(err.Error(), "discobox.ai/sandbox/v2") {
		t.Fatalf("CreateSandbox = %v, want the agent refused for what it reads", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) != 0 {
		t.Fatalf("the container was torn down before the agent was refused: %v", removed)
	}
}

// replacePlatformPins delivers a sandbox its platform, without which no
// container is built for it at all (ErrUndelivered).
func replacePlatformPins() []workerapimodel.BundlePin {
	return []workerapimodel.BundlePin{{Name: "discobox-platform", Digest: "sha256:" + strings.Repeat("a", 64)}}
}

// A container's recorded fingerprint is the whole answer to whether its spec
// moved, and a container with none predates fingerprinting — and the runnable
// image it was built from with it — so it has drifted from any spec. A request
// pinning no spec runs what it has.
func TestContainerSpecDriftedComparesTheRecordedFingerprint(t *testing.T) {
	for name, tc := range map[string]struct {
		label, fingerprint string
		want               bool
	}{
		"the same fingerprint":    {label: "fp-1", fingerprint: "fp-1"},
		"a moved fingerprint":     {label: "fp-1", fingerprint: "fp-2", want: true},
		"no recorded fingerprint": {fingerprint: "fp-1", want: true},
		"no requested spec":       {label: "fp-1"},
	} {
		t.Run(name, func(t *testing.T) {
			labels := map[string]string{}
			if tc.label != "" {
				labels[sandboxLabelSpec] = tc.label
			}
			encoded, err := json.Marshal(labels)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Api-Version", "1.45")
				switch {
				case strings.HasSuffix(r.URL.Path, "/_ping"):
					w.WriteHeader(http.StatusOK)
				case strings.HasSuffix(r.URL.Path, "/containers/ctr_1/json"):
					_, _ = w.Write([]byte(`{"Id":"ctr_1","Image":"sha256:old","State":{"Status":"running"},"Config":{"Labels":` + string(encoded) + `}}`))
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
			req := &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sbx_1"}
			if tc.fingerprint != "" {
				req.Config.SpecFingerprint = workerclient.NewOptString(tc.fingerprint)
			}
			got, err := r.containerSpecDrifted(context.Background(), &Sandbox{ID: "ctr_1", SandboxID: "sbx_1"}, req)
			if err != nil || got != tc.want {
				t.Fatalf("containerSpecDrifted = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// A sandbox from before bundles whose spec moved needs a new container, which
// nothing can be built for it until it is pinned to its bundles: the create
// fails saying so, and the container it has is left to it rather than torn
// down for a build that cannot happen (ADR 26-10-16-423 §10).
func TestAnUndeliveredSpecChangeKeepsTheContainer(t *testing.T) {
	state := withTestRoot(t)
	var mu sync.Mutex
	var touched []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"ctr_old","Labels":{}}]`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/ctr_old/json"):
			// From before fingerprinting: drifted from any spec.
			_, _ = w.Write([]byte(`{"Id":"ctr_old","Image":"sha256:harness","State":{"Status":"running"},"Config":{"Labels":{}}}`))
		case r.Method == http.MethodDelete || strings.HasSuffix(path, "/stop") ||
			strings.Contains(path, "/images/") || strings.HasSuffix(path, "/containers/create"):
			mu.Lock()
			touched = append(touched, r.Method+" "+path)
			mu.Unlock()
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	r := testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox-sandbox-base:test"})

	_, err = r.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{
		SandboxId:             "sbx_1",
		Config:                workerapimodel.SandboxConfig{SpecFingerprint: workerclient.NewOptString("spec-new")},
		ResolvedHarnessConfig: workerclient.NewOptResolvedHarnessConfig(workerclient.ResolvedHarnessConfig{}),
	})
	if !errors.Is(err, ErrUndelivered) {
		t.Fatalf("CreateSandbox = %v, want ErrUndelivered", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(touched) != 0 {
		t.Fatalf("an undelivered create went on to %v", touched)
	}
}

// A sandbox.json an older pool wrote declares a harness's credential files
// only in saveBack, which this release's agent does not read: it would
// install the harness's credential documents as literal files. So pins that
// move in place, the agent's alone included, rebuild such a container, which
// writes the declaration under harness (ADR 26-12-18-506 §6). A file this
// pool wrote, and one for a harness that declares no credential files, keep
// the container.
func TestPinsMovedOverAFileThatDeclaresCredentialsInSaveBackRebuildTheContainer(t *testing.T) {
	declared := workerclient.ResolvedHarnessConfig{CredentialFiles: workerclient.NewOptNilStringArray([]string{".tool/auth.json"})}
	for _, tc := range []struct {
		name        string
		record      *sandboxConfigRecord // nil is a container from before the record
		harness     workerclient.ResolvedHarnessConfig
		wantRebuild bool
		// agentAlone is a container the pool recorded placing on the
		// create's bundles. The placed record holds the bundles' pins and
		// not the agent's (applied), so deliveredMoved finds nothing moved
		// and inspects no base: that is how a move of the agent's pin alone
		// reaches the create.
		agentAlone bool
	}{
		{"an older pool's file, credential files declared", &sandboxConfigRecord{APIVersion: sandboxconfig.APIVersion, Writes: sandboxconfig.APIVersion}, declared, true, false},
		{"an older pool's file, the agent's pin alone moved", &sandboxConfigRecord{APIVersion: sandboxconfig.APIVersion, Writes: sandboxconfig.APIVersion}, declared, true, true},
		{"a file from before the record, credential files declared", nil, declared, true, false},
		{"this pool's file, credential files declared", &sandboxConfigRecord{APIVersion: sandboxconfig.APIVersion, Writes: sandboxconfig.APIVersion, NoSaveBack: true}, declared, false, false},
		{"an older pool's file, no credential files", &sandboxConfigRecord{APIVersion: sandboxconfig.APIVersion, Writes: sandboxconfig.APIVersion}, workerclient.ResolvedHarnessConfig{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := withTestRoot(t)
			var mu sync.Mutex
			var pulled bool
			var inspected int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Api-Version", "1.45")
				path := r.URL.Path
				switch {
				case strings.HasSuffix(path, "/_ping"):
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
					_, _ = w.Write([]byte(`[{"Id":"ctr_built","Labels":{}}]`))
				case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/ctr_built/json"):
					_, _ = w.Write([]byte(`{"Id":"ctr_built","Image":"sha256:same","State":{"Status":"exited"},"Config":{"Labels":{"` + sandboxLabelSpec + `":"spec-1","` + sandboxLabelSandbox + `":"sbx_1"}}}`))
				case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
					// deliveredMoved finds the base the container runs, so
					// only the pins moved; a rebuild then has to pull. The
					// agent's move alone inspects no base there.
					mu.Lock()
					inspected++
					first := inspected == 1 && !tc.agentAlone
					mu.Unlock()
					if first {
						_, _ = w.Write([]byte(`{"Id":"sha256:same"}`))
						return
					}
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
				case strings.HasSuffix(path, "/images/create"):
					mu.Lock()
					pulled = true
					mu.Unlock()
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			// The agent reads every version, so only the credential
			// declaration can call for a rebuild.
			layers := &fakeAgentLayers{digest: "sha256:" + strings.Repeat("d", 64), reads: sandboxconfig.ReadAPIVersions}
			r := testDockerRuntime(&DockerSandboxRuntime{root: state, client: cli, projectID: "proj_1", poolID: "pool_1", sandboxBaseImage: "discobox-sandbox-base:test", agentLayers: layers})
			if tc.record != nil {
				record := *tc.record
				record.Layer = "sha256:" + strings.Repeat("e", 64)
				if err := r.recordSandboxConfig("sbx_1", record); err != nil {
					t.Fatal(err)
				}
			}
			if tc.agentAlone {
				// Placed on another agent: the record cannot say so.
				pins, _, err := applied(assetcache.Delivery{Agent: assetcache.Pin{Name: testAgentPin.Name, Digest: "sha256:" + strings.Repeat("b", 64)}, Bundles: []assetcache.Pin{{Name: "discobox-platform", Digest: replacePlatformPins()[0].Digest}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := r.writePlaced("sbx_1", placedRecord{Container: "ctr_built", Layer: "sha256:layer", Pins: pins}); err != nil {
					t.Fatal(err)
				}
			}

			sb, err := r.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{
				SandboxId:             "sbx_1",
				Config:                workerapimodel.SandboxConfig{SpecFingerprint: workerclient.NewOptString("spec-1")},
				Agent:                 workerclient.NewOptBundlePin(testAgentPin),
				Bundles:               workerclient.NewOptNilBundlePinArray(replacePlatformPins()),
				ResolvedHarnessConfig: workerclient.NewOptResolvedHarnessConfig(tc.harness),
			})
			mu.Lock()
			defer mu.Unlock()
			if pulled != tc.wantRebuild {
				t.Fatalf("rebuilt = %v, want %v (CreateSandbox = %v, %v)", pulled, tc.wantRebuild, sb, err)
			}
			if !tc.wantRebuild && (err != nil || sb == nil || sb.ID != "ctr_built") {
				t.Fatalf("CreateSandbox = %#v, %v; want the container it found", sb, err)
			}
		})
	}
}
