package poolruntime

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	poolagentserver "github.com/discobox-ai/discobox/pool-agent/server"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// newTreeRuntimeProvider serves a pool agent that holds one sandbox's tree, so
// a test can ask for it without a container anywhere.
func newTreeRuntimeProvider(t *testing.T, sandboxID string, scopes ...string) *testRuntimeProvider {
	t.Helper()
	runtime := sandboxruntime.NewMemorySandboxRuntime()
	if err := runtime.ImportTree(context.Background(), sandboxID, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	controlPlaneKey, poolToken := newPoolAgentTestAuth(t, "project-1", "pool-1", scopes...)
	router, _ := poolagentserver.NewRouter(poolagentserver.Config{
		Identity:              poolagentserver.Identity{ProjectID: "project-1", PoolID: "pool-1"},
		Runtime:               runtime,
		ControlPlanePublicKey: controlPlaneKey,
	})
	agent := httptest.NewServer(router)
	t.Cleanup(agent.Close)
	return &testRuntimeProvider{baseURL: agent.URL, client: agent.Client(), token: poolToken, runtime: runtime}
}

// A sandbox whose create failed before its agent reported has no runtime state
// naming a pool, and is exactly the sandbox somebody wants to export: broken
// where it is, with a tree on the pool its row still names. Reading the pool out
// of runtime state alone answered 404 for it.
func TestExportTreeFallsBackToTheNamedPoolWhenThereIsNoRuntimeState(t *testing.T) {
	runtimeProvider := newTreeRuntimeProvider(t, "sandbox-1", poolagentserver.ScopeSandboxRead)
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	stream, err := provider.ExportTree(context.Background(),
		sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}, sandbox.Delivery{}, nil)
	if err != nil {
		t.Fatalf("export with no runtime state: %v", err)
	}
	defer stream.Close()
	if _, err := io.ReadAll(stream); err != nil {
		t.Fatalf("read the exported tree: %v", err)
	}
}

// With no runtime state and no pool named either, there is nothing to address
// and the original answer stands.
func TestExportTreeWithoutAPoolStillReportsNotFound(t *testing.T) {
	runtimeProvider := newTreeRuntimeProvider(t, "sandbox-1", poolagentserver.ScopeSandboxRead)
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	if _, err := provider.ExportTree(context.Background(),
		sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, sandbox.Delivery{}, nil); err == nil {
		t.Fatal("an export with neither runtime state nor a pool was accepted")
	}
}

// A failed hop to the pool agent must not hand the caller the agent's address.
// http.Client wraps every transport failure in a *url.Error carrying the whole
// target — the agent's internal host and port, the project, the pool, and the
// sandbox id an import had just allocated — and returning it as it comes
// described a machine the caller cannot see while burying the one word that
// says what went wrong.
func TestPoolAgentTransportErrorDropsTheAgentsAddress(t *testing.T) {
	underlying := io.ErrUnexpectedEOF
	err := poolAgentTransportError("send the sandbox tree to", "pool-1", &url.Error{
		Op:  "Put",
		URL: "http://127.0.0.1:32791/api/project/proj_secret/pool/pool-1/sandboxes/sbx_secret/tree",
		Err: underlying,
	})
	for _, leaked := range []string{"127.0.0.1", "32791", "proj_secret", "sbx_secret", "http://"} {
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("the error carries %q: %v", leaked, err)
		}
	}
	// The cause is what the caller can act on, so it survives both as text and
	// for errors.Is.
	if !strings.Contains(err.Error(), "unexpected EOF") {
		t.Errorf("the cause was dropped: %v", err)
	}
	if !errors.Is(err, underlying) {
		t.Errorf("errors.Is no longer reaches the cause: %v", err)
	}
	// An error that is not a *url.Error passes through unchanged but still
	// names the pool.
	plain := poolAgentTransportError("read the sandbox tree from", "pool-2", errors.New("boom"))
	if !strings.Contains(plain.Error(), "pool-2") || !strings.Contains(plain.Error(), "boom") {
		t.Errorf("plain error = %v", plain)
	}
}

// pinRecordingRuntime notes what the pool agent was asked to read a tree
// with.
type pinRecordingRuntime struct {
	*sandboxruntime.MemorySandboxRuntime
	got *assetcache.Delivery
}

func (r pinRecordingRuntime) ExportTree(ctx context.Context, sandboxID string, delivered assetcache.Delivery) (io.ReadCloser, error) {
	*r.got = delivered
	return r.MemorySandboxRuntime.ExportTree(ctx, sandboxID, delivered)
}

// The pins cross the hop to the pool agent intact, in order: the agent they
// name reads the tree (ADR 0129 §1). The query names here are mirrored rather
// than imported, and this is what holds the two ends together.
func TestExportTreeSendsThePinsToThePool(t *testing.T) {
	memory := sandboxruntime.NewMemorySandboxRuntime()
	if err := memory.ImportTree(context.Background(), "sandbox-1", strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	var got assetcache.Delivery
	controlPlaneKey, poolToken := newPoolAgentTestAuth(t, "project-1", "pool-1", poolagentserver.ScopeSandboxRead)
	router, err := poolagentserver.NewRouter(poolagentserver.Config{
		Identity:              poolagentserver.Identity{ProjectID: "project-1", PoolID: "pool-1"},
		Runtime:               pinRecordingRuntime{MemorySandboxRuntime: memory, got: &got},
		ControlPlanePublicKey: controlPlaneKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	agent := httptest.NewServer(router)
	t.Cleanup(agent.Close)
	runtimeProvider := &testRuntimeProvider{baseURL: agent.URL, client: agent.Client(), token: poolToken, runtime: memory}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: activePool("pool-1"), schedulable: true}, nil, nil, nil)

	agentDigest, platformDigest, harnessDigest := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	delivered := sandbox.Delivery{
		Agent: sandbox.BundlePin{Name: "discobox-agent", Digest: agentDigest},
		Bundles: []sandbox.BundlePin{
			{Name: "discobox-platform", Digest: platformDigest},
			{Name: "discobox-harness-codex", Digest: harnessDigest},
		},
	}
	stream, err := provider.ExportTree(context.Background(),
		sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}, delivered, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	want := []assetcache.Pin{
		{Name: "discobox-platform", Digest: platformDigest},
		{Name: "discobox-harness-codex", Digest: harnessDigest},
	}
	if !slices.Equal(got.Bundles, want) || got.Agent != (assetcache.Pin{Name: "discobox-agent", Digest: agentDigest}) {
		t.Fatalf("pool agent read with %+v, want %+v and its agent", got, want)
	}
}

// A pool that runs VM images takes an imported tree as a container pool does
// (ADR 26-12-08-382 §1): its agent stages it, and its create places it. One
// that has not said what it runs is refused before anything is uploaded.
func TestImportTreeTakesAPoolOfEitherKind(t *testing.T) {
	for _, tc := range []struct {
		kind    platform.ImageKind
		refused bool
	}{
		{kind: platform.OCI},
		{kind: platform.VM("boxd")},
		{kind: platform.ImageKind{}, refused: true},
	} {
		pool := activePool("pool-1")
		pool.ImageKind = tc.kind
		manager := &fakePoolManager{pool: pool, schedulable: true}
		runtime := newTestRuntimeProvider(t, "project-1", "pool-1")
		provider := New(runtime, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
		landed, err := provider.ImportTree(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, "pool-1", platform.Pool(), strings.NewReader(""))
		switch {
		case tc.refused && (err == nil || !strings.Contains(err.Error(), "has not said what it runs")):
			t.Errorf("%q: err = %v, want a pool of no declared kind refused", tc.kind, err)
		case !tc.refused && (err != nil || landed != "pool-1"):
			t.Errorf("%q: landed on %q, %v; want pool-1", tc.kind, landed, err)
		}
	}
}

// A tree from before platforms names none, and is a Linux container's: a pool
// of another OS refuses it once it has reported what it runs, and a Linux
// pool takes it.
func TestImportTreeOfNoPlatformTakesOnlyALinuxPool(t *testing.T) {
	for _, tc := range []struct {
		os      string
		refused bool
	}{
		{os: platform.Linux},
		{os: platform.Darwin, refused: true},
	} {
		pool := activePool("pool-1")
		pool.ImageKind = platform.VM("boxd")
		pool.Platform = platform.Platform{OS: tc.os, Arch: "arm64"}
		manager := &fakePoolManager{pool: pool, schedulable: true}
		runtime := newTestRuntimeProvider(t, "project-1", "pool-1")
		provider := New(runtime, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
		landed, err := provider.ImportTree(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, "pool-1", platform.Platform{}, strings.NewReader(""))
		switch {
		case tc.refused && (err == nil || !strings.Contains(err.Error(), "runs darwin sandboxes")):
			t.Errorf("%s: err = %v, want the pool refused", tc.os, err)
		case !tc.refused && (err != nil || landed != "pool-1"):
			t.Errorf("%s: landed on %q, %v; want pool-1", tc.os, landed, err)
		}
	}
}
