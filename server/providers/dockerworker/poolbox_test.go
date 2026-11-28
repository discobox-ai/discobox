package dockerworker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	poolagent "github.com/discobox-ai/discobox/pool-agent"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

// fakeMaker is a PoolMaker whose Box answers what the test says, and which
// records whether it was asked to enroll.
type fakeMaker struct {
	box      sandbox.PoolBox
	boxErr   error
	enrolled bool
	// disableTLS is the pool's setting its agent is told in its bootstrap.
	disableTLS bool
}

func (m *fakeMaker) Bootstrap(context.Context) (poolagent.Bootstrap, error) {
	return poolagent.Bootstrap{ProjectID: "project-1", PoolID: "pool-1", DisableAgentEndpointTLS: m.disableTLS}, nil
}

func (m *fakeMaker) Box(context.Context, imagecache.Platform) (sandbox.PoolBox, error) {
	return m.box, m.boxErr
}

func (m *fakeMaker) RecordHost(context.Context, model.RawJSON, *model.PoolHostCredential, *model.PoolMachineSize) error {
	return nil
}

func (m *fakeMaker) Enroll(context.Context, string) error {
	m.enrolled = true
	return nil
}

// infoDaemon answers the one request resolving a pool's box makes of its
// daemon: what platform it runs.
func infoDaemon(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A newly listening port is probed by the sandbox agent (REVIEW.md).
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		if stripDockerAPIVersion(r.URL.Path) == "/info" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"OSType":"linux","Architecture":"x86_64"}`))
			return
		}
		t.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return server
}

// A running pool's box is never taken down over its bundles (ADR 26-10-24-953
// §5): a release that does not resolve leaves the box as it is, without
// closing placement or failing the reconcile that would repair it, and only
// newer intent, through begin, stops the pass.
func TestApplyMovedPoolBundlesKeepsARunningBox(t *testing.T) {
	daemon := infoDaemon(t)
	// Exercise the sandbox-agent's automatic port probe deterministically.
	probe, err := http.NewRequestWithContext(t.Context(), http.MethodHead, daemon.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	probe.Header.Set("User-Agent", "discobox-sandbox-agent (port probe)")
	resp, err := daemon.Client().Do(probe)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("port probe: status %d; want %d", resp.StatusCode, http.StatusOK)
	}

	cli, err := testDockerClient(daemon.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	engine := newTestEngine(t, Config{})
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1"}
	recorded := poolruntime.BoxRecord{Agent: "discobox-agent@sha256:a", Bundles: []string{"discobox-pool-agent-bundle@sha256:b"}}

	began := false
	begin := func(context.Context) error { began = true; return nil }
	unresolvable := &fakeMaker{boxErr: errors.New("registry unreachable")}
	// Kept, and said so: the reconcile settles cleanly, and only this tells
	// the server the pool still runs its previous agent.
	var kept error
	keptCtx := sandbox.WithBoxKeptReporter(context.Background(), func(reason error) { kept = reason })
	got, err := engine.applyMovedPoolBundles(keptCtx, cli, "container-1", pool, unresolvable, recorded, begin, poolruntime.NewHostSteps(pool.ID))
	if err != nil || began || got.Agent != recorded.Agent || len(got.Bundles) != 1 {
		t.Fatalf("an unresolvable release: record %+v, began %v, err %v; want the box kept as it is", got, began, err)
	}
	if kept == nil || !strings.Contains(kept.Error(), "registry unreachable") {
		t.Fatalf("an unresolvable release reported kept %v; want it reported with its cause", kept)
	}

	// Unresolved assets cannot certify a requested outbound revision as applied.
	pool.OutboundStatus = &model.PoolOutboundStatus{}
	pool.Outbound = pooloutbound.Resolved{HTTP: "http://new-proxy:3128"}
	pool.OutboundAppliedRevision = "last-applied"
	_, err = engine.applyMovedPoolBundles(context.Background(), cli, "container-1", pool, unresolvable, recorded, begin, poolruntime.NewHostSteps(pool.ID))
	if !errors.Is(err, sandbox.ErrPoolConfigApply) || pool.OutboundAppliedRevision != "last-applied" || began {
		t.Fatalf("unapplied outbound update: revision %q, began %v, error %v", pool.OutboundAppliedRevision, began, err)
	}
	pool.OutboundStatus = nil
	pool.Outbound = pooloutbound.Resolved{}
	pool.OutboundAppliedRevision = ""

	same := &fakeMaker{box: sandbox.PoolBox{Bundles: []sandbox.BundlePin{{Name: "discobox-pool-agent-bundle", Digest: "sha256:b"}}}}
	bootstrap, err := engine.poolBootstrap(context.Background(), pool, same)
	if err != nil {
		t.Fatal(err)
	}
	recorded.Placement, err = poolruntime.PlacementFingerprint(poolruntime.BoxPlacement{Bootstrap: bootstrap, Box: same.box, Env: engine.poolPolicyEnv()})
	if err != nil {
		t.Fatal(err)
	}
	kept = nil
	if _, err := engine.applyMovedPoolBundles(keptCtx, cli, "container-1", pool, same, recorded, begin, poolruntime.NewHostSteps(pool.ID)); err != nil || began || kept != nil {
		t.Fatalf("unmoved bundles and placement: began %v, kept %v, err %v; want nothing done", began, kept, err)
	}

	// The same bundles under a moved placement — a pool setting its agent is
	// told in its bootstrap — is provisioned again.
	superseded := errors.New("pool generation changed")
	flipped := &fakeMaker{box: same.box, disableTLS: true}
	_, err = engine.applyMovedPoolBundles(context.Background(), cli, "container-1", pool, flipped, recorded, func(context.Context) error { return superseded }, poolruntime.NewHostSteps(pool.ID))
	if !errors.Is(err, superseded) {
		t.Fatalf("a moved placement: err %v; want it provisioned again, which begin stopped", err)
	}

	// The agent's in-place start is recorded once placement is closed, and
	// only then: before the apply, since the restarted agent's first report
	// lands before the apply returns (ADR 26-11-15-602 §1).
	var starts []sandbox.AgentStartKind
	startCtx := sandbox.WithAgentStartReporter(keptCtx, func(_ time.Time, kind sandbox.AgentStartKind) { starts = append(starts, kind) })
	moved := &fakeMaker{box: sandbox.PoolBox{Bundles: []sandbox.BundlePin{{Name: "discobox-pool-agent-bundle", Digest: "sha256:c"}}}}
	_, err = engine.applyMovedPoolBundles(startCtx, cli, "container-1", pool, moved, recorded, func(context.Context) error { return superseded }, poolruntime.NewHostSteps(pool.ID))
	if !errors.Is(err, superseded) || moved.enrolled || len(starts) != 0 {
		t.Fatalf("moved bundles under newer intent: err %v, enrolled %v, starts %v; want begin's error and nothing applied or recorded", err, moved.enrolled, starts)
	}
	kept = nil
	pool.OutboundStatus = nil
	moved.box.OpenBlob = func(context.Context, string) (io.ReadCloser, int64, error) {
		return nil, 0, errors.New("blob store unreachable")
	}
	got, err = engine.applyMovedPoolBundles(startCtx, cli, "container-1", pool, moved, recorded, func(context.Context) error {
		if len(starts) != 0 {
			t.Errorf("an in-place start %v was recorded before placement closed", starts)
		}
		return nil
	}, poolruntime.NewHostSteps(pool.ID))
	if err != nil || kept == nil || got.Agent != recorded.Agent || len(starts) != 1 || starts[0] != sandbox.AgentStartInPlace {
		t.Fatalf("moved bundles whose apply fails: record %+v, kept %v, starts %v, err %v; want one in-place start before the apply, and the box kept", got, kept, starts, err)
	}
}

// A backend whose pools each run their own daemon tells the agent so in its
// bootstrap, which is what lets it count the daemon's images and layers
// against the pool's disk; one that does not says nothing, and the agent
// counts its daemon as shared (ADR 26-11-14-896 §4).
func TestPoolBootstrapSaysWhetherTheDaemonIsThePools(t *testing.T) {
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1"}
	for _, dedicated := range []bool{true, false} {
		engine := &Engine{cfg: Config{DedicatedDaemon: dedicated}}
		bootstrap, err := engine.poolBootstrap(context.Background(), pool, &fakeMaker{})
		if err != nil {
			t.Fatal(err)
		}
		if bootstrap.DedicatedDaemon != dedicated {
			t.Errorf("an engine with DedicatedDaemon %v wrote a bootstrap with %v", dedicated, bootstrap.DedicatedDaemon)
		}
	}
}
