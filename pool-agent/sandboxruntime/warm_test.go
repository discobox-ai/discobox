package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
)

func TestWarmImageAge(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name         string
		built        time.Time
		tip          string
		use, rebuild bool
	}{
		{name: "missing", rebuild: true},
		{name: "unchanged", built: now.Add(-warmRefreshAfter), tip: "old", use: true},
		{name: "recent tip change", built: now.Add(-warmRefreshAfter + time.Second), tip: "new", use: true},
		{name: "stale tip change", built: now.Add(-warmRefreshAfter), tip: "new", use: true, rebuild: true},
		{name: "stale same tip", built: now.Add(-warmMaxAge), tip: "old", use: true, rebuild: true},
		{name: "expired", built: now.Add(-warmExpireAfter), tip: "old", rebuild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			use, rebuild := warmImageAge(now, tc.built, tc.tip, "old")
			if use != tc.use || rebuild != tc.rebuild {
				t.Fatalf("warmImageAge = (%t, %t), want (%t, %t)", use, rebuild, tc.use, tc.rebuild)
			}
		})
	}
}

// TestAnImportedBoxIsNeverAWarmStart: a member's create of a box imported
// from a container (its tree staged before the create, ADR 26-12-08-382)
// asks for no warm image, though the same create of a new box does.
func TestAnImportedBoxIsNeverAWarmStart(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	member := func(id string) *workerapimodel.PoolSandboxCreateRequest {
		req := machineSnapshotCreate(id)
		req.Config.Source = workerclient.NewOptGitSource(workerclient.GitSource{
			Kind: workerclient.GitSourceKindGit, Slug: workerclient.NewOptString("repo"),
			CacheKey: workerclient.NewOptString("remote/example.org/project"), Delivery: workerclient.NewOptGitSourceDelivery(workerclient.GitSourceDeliveryCache),
			Destination: workerclient.NewOptGitSourceDestination(workerclient.GitSourceDestination{Directory: workerclient.NewOptString("/workspace/project")}),
		})
		req.Config.User = workerclient.NewOptSandboxUser(workerclient.SandboxUser{
			Name: workerclient.NewOptString("builder"), UID: workerclient.NewOptInt64(1000), Gid: workerclient.NewOptInt64(1000), HomeDirectory: workerclient.NewOptString("/home/builder"),
		})
		return req
	}
	if r.warmIntent(member("sbx_new"), true) == nil {
		t.Fatal("a new member box asks for no warm image")
	}
	if err := r.ImportTree(t.Context(), "sbx_imported", importedBox(t)); err != nil {
		t.Fatal(err)
	}
	if intent := r.warmIntent(member("sbx_imported"), true); intent != nil {
		t.Fatalf("an imported box asks for a warm image: %+v", intent)
	}
}

func TestWarmBuildServesOnlyDeliveredMembersAndFallsBackToPlan(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	ctx := t.Context()
	first := machineSnapshotCreate("sbx_1")
	if _, err := r.CreateSandbox(ctx, first, false); err != nil {
		t.Fatal(err)
	}
	waitForSnapshotBuilds(t, r)

	const remote = "remote/example.org/project"
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	if err := os.Mkdir(filepath.Join(repo, ".discobox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".discobox", "warm"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".")
	git(t, repo, "update-index", "--chmod=+x", ".discobox/warm")
	git(t, repo, "-c", "user.name=Warm", "-c", "user.email=warm@example.org", "commit", "-m", "Warm")
	tip := gitOutput(t, repo, "rev-parse", "HEAD")
	cache, release, err := r.gitCache.Use(ctx, remote)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	git(t, repo, "push", cache, "HEAD:refs/cache/HEAD")

	// A box that is never delivered waits this long before its plan start.
	wait := warmDeliveryWait
	warmDeliveryWait = 300 * time.Millisecond
	t.Cleanup(func() { warmDeliveryWait = wait })
	deliver := func(id string) {
		t.Helper()
		refs := map[string]string{"refs/heads/main": tip, "refs/remotes/origin/main": tip, sourcecache.DefaultHeadRef: tip}
		if pin, err := r.gitCache.Pin(ctx, cache, id, "primary", refs, ""); err != nil || len(pin.Missing) != 0 {
			t.Fatalf("pin %s: %+v, %v", id, pin, err)
		}
	}
	create := func(id string, member bool) {
		t.Helper()
		req := machineSnapshotCreate(id)
		req.Config.Start = workerclient.NewOptBool(false)
		req.Config.Source = workerclient.NewOptGitSource(workerclient.GitSource{
			Kind: workerclient.GitSourceKindGit, Slug: workerclient.NewOptString("primary"),
			CacheKey: workerclient.NewOptString(remote), Delivery: workerclient.NewOptGitSourceDelivery(workerclient.GitSourceDeliveryCache),
			Checkout:    workerclient.NewOptGitSourceCheckout(workerclient.GitSourceCheckout{Commit: workerclient.NewOptString(tip)}),
			Destination: workerclient.NewOptGitSourceDestination(workerclient.GitSourceDestination{Directory: workerclient.NewOptString("/workspace/project")}),
		})
		req.Config.User = workerclient.NewOptSandboxUser(workerclient.SandboxUser{
			Name: workerclient.NewOptString("builder"), UID: workerclient.NewOptInt64(1000), Gid: workerclient.NewOptInt64(1000), HomeDirectory: workerclient.NewOptString("/home/builder"),
		})
		if _, err := r.CreateSandbox(ctx, req, member); err != nil {
			t.Fatal(err)
		}
	}
	makeBox := func(id string, member, delivered bool) *Sandbox {
		t.Helper()
		if delivered {
			deliver(id)
		}
		create(id, member)
		if err := r.StartSandbox(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
		sb, err := r.GetSandbox(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}

	box := makeBox("sbx_2", true, true)
	if box.StartedFrom.Warm != "" || box.StartedFrom.Snapshot == "" {
		t.Fatalf("first box: %+v", box.StartedFrom)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		report, err := r.Snapshots(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Warm.Held) == 1 {
			break
		}
		if len(report.Warm.Failed) != 0 || time.Now().After(deadline) {
			t.Fatalf("warm build: %+v", report.Warm)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, tc := range []struct {
		id                          string
		member, delivered, wantWarm bool
	}{
		{"sbx_3", true, true, true}, {"sbx_4", false, true, false}, {"sbx_5", true, false, false},
	} {
		box := makeBox(tc.id, tc.member, tc.delivered)
		if (box.StartedFrom.Warm != "") != tc.wantWarm {
			t.Fatalf("%s: %+v", tc.id, box.StartedFrom)
		}
	}
	// A client delivers alongside the create, so a member's first start can
	// come before its delivery: it waits for it, and starts warm.
	warmDeliveryWait = 10 * time.Second
	create("sbx_7", true)
	started := make(chan error, 1)
	go func() { started <- r.StartSandbox(ctx, "sbx_7", nil) }()
	time.Sleep(500 * time.Millisecond)
	deliver("sbx_7")
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if late, err := r.GetSandbox(ctx, "sbx_7"); err != nil || late.StartedFrom.Warm == "" {
		t.Fatalf("a box delivered after its start began: %+v, %v", late, err)
	}
	warmDeliveryWait = 300 * time.Millisecond
	r.agentReadyTimeout = 2 * time.Second
	f.agents.warmedBroken = true
	box = makeBox("sbx_6", true, true)
	if box.StartedFrom.Warm != "" || box.StartedFrom.Snapshot == "" {
		t.Fatalf("fallback box: %+v", box.StartedFrom)
	}
	report, err := r.Snapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Held) != 1 || len(report.Warm.Held) != 0 || len(report.Warm.Failed) != 1 {
		t.Fatalf("fallback report: plan %+v, warm %+v", report.Held, report.Warm)
	}
}

// warmEdgeDriver is the pool's own machine, pool-host, whose service mints
// service's credential.
type warmEdgeDriver struct {
	machine.Driver
	service    machine.Service
	revoked    []string
	failRevoke bool
	minted     int
	// events, when set, has each revocation logged in order beside the
	// machines made (createLogDriver), and onRevoke is called at each.
	events   *[]string
	onRevoke func()
}

func (d *warmEdgeDriver) Instance(_ context.Context, name string) (machine.Instance, error) {
	if name != "pool-host" {
		return machine.Instance{}, machine.ErrNotFound
	}
	return machine.Instance{Name: name, ID: "host-id"}, nil
}

func (d *warmEdgeDriver) Service(_ context.Context, inst machine.Instance) (machine.Service, error) {
	if inst.Name != "pool-host" {
		return machine.Service{}, fmt.Errorf("minted for %s, not the pool's own machine", inst.Name)
	}
	d.minted++
	return d.service, nil
}

func (d *warmEdgeDriver) RevokeCredential(_ context.Context, id string) error {
	if d.failRevoke {
		return errors.New("edge unavailable")
	}
	d.revoked = append(d.revoked, id)
	if d.events != nil {
		*d.events = append(*d.events, "revoke "+id)
	}
	if d.onRevoke != nil {
		d.onRevoke()
	}
	return nil
}

func TestWarmEdgeRetiresOnlyTheBuildCredential(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	r.poolEndpoints.Proxy = "wss://pool.example.org/tunnel/proxy"
	r.poolEdge = func() *sandboxconfig.RuntimeEdge { t.Fatal("warm imaging read the shared edge credential"); return nil }
	driver := &warmEdgeDriver{Driver: r.engine.Driver, service: machine.Service{PoolURL: "https://pool.example.org", Credential: &machine.Credential{
		ID: "edge:build-id", Header: "X-Edge-Token", Token: "build-token", Expires: time.Now().Add(time.Hour),
	}}}
	engine, err := engine.Open(driver, r.engine.Pool)
	if err != nil {
		t.Fatal(err)
	}
	r.warmEdge = &WarmEdge{Engine: engine, Host: "pool-host", Address: func() string { return "192.0.2.1" }}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const id = "snapshot_warm-test"
	edge, err := r.issueWarmEdge(ctx, id)
	if err != nil || edge.Token != "build-token" || edge.Address != "192.0.2.1" {
		t.Fatalf("warm edge: %v", err)
	}
	data, err := os.ReadFile(r.warmEdgePath(id))
	if err != nil || string(data) != `"edge:build-id"` {
		t.Fatalf("only the revocation handle should be saved: %v", err)
	}
	driver.failRevoke = true
	if err := r.revokeWarmEdge(ctx, id); err == nil {
		t.Fatal("failed revocation accepted")
	}
	driver.failRevoke = false
	if err := r.sweepWarmEdges(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(driver.revoked, []string{"edge:build-id"}) {
		t.Fatalf("revocations = %v", driver.revoked)
	}
	if _, err := os.Stat(r.warmEdgePath(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked handle still retained: %v", err)
	}
}

// A warm build behind an edge whose host has not resolved is refused before
// anything is minted, as a plan build is (ADR 26-11-16-619 §3): its bridges
// would have to resolve the edge's name inside the fence.
func TestAWarmBuildIsRefusedBeforeThePoolsHostResolves(t *testing.T) {
	r := newMachineFixture(t, nil).runtime
	r.poolEndpoints.Proxy = "wss://pool.example.org/tunnel/proxy"
	r.poolEdge = func() *sandboxconfig.RuntimeEdge { return &sandboxconfig.RuntimeEdge{} }
	driver := &warmEdgeDriver{Driver: r.engine.Driver, service: machine.Service{PoolURL: "https://pool.example.org", Credential: &machine.Credential{
		ID: "edge:build-id", Header: "X-Edge-Token", Token: "build-token", Expires: time.Now().Add(time.Hour),
	}}}
	engine, err := engine.Open(driver, r.engine.Pool)
	if err != nil {
		t.Fatal(err)
	}
	r.warmEdge = &WarmEdge{Engine: engine, Host: "pool-host", Address: func() string { return "" }}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const id = "snapshot_warm-test"
	if edge, err := r.issueWarmEdge(ctx, id); err == nil || !strings.Contains(err.Error(), "not resolved") {
		t.Fatalf("warm edge before the host resolved = %+v, %v; want it refused", edge, err)
	}
	if driver.minted != 0 {
		t.Errorf("minted %d credentials for a build that was refused", driver.minted)
	}
	if _, err := os.Stat(r.warmEdgePath(id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused build left a handle: %v", err)
	}
}

// createLogDriver logs each machine it makes beside the warm edge's
// revocations.
type createLogDriver struct {
	machine.Driver
	events *[]string
}

func (d *createLogDriver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	*d.events = append(*d.events, "create "+spec.Name)
	return d.Driver.Create(ctx, spec)
}

// A warm build's listener credential is revoked as soon as its script ends,
// before the stop, which can take minutes, and a build whose credential is
// refused makes no VM (pool-agent/REVIEW.md, "A snapshot build's proxy
// record goes only with its box").
func TestAWarmBuildRevokesItsCredentialBeforeItsStopAndMakesNoVMWhenRefused(t *testing.T) {
	for _, resolved := range []bool{true, false} {
		f := newMachineFixture(t, nil)
		r := f.runtime
		var events []string
		e, err := engine.Open(&createLogDriver{Driver: r.engine.Driver, events: &events}, r.engine.Pool)
		if err != nil {
			t.Fatal(err)
		}
		r.engine = e
		r.poolEndpoints = proxyagent.PoolEndpoints("wss://pool.example.org")
		r.poolEdge = func() *sandboxconfig.RuntimeEdge { t.Fatal("warm imaging read the shared edge credential"); return nil }
		driver := &warmEdgeDriver{Driver: r.engine.Driver, events: &events, service: machine.Service{PoolURL: "https://pool.example.org", Credential: &machine.Credential{
			ID: "edge:build-id", Header: "X-Edge-Token", Token: "build-token", Expires: time.Now().Add(24 * time.Hour),
		}}}
		hostEngine, err := engine.Open(driver, r.engine.Pool)
		if err != nil {
			t.Fatal(err)
		}
		address := ""
		if resolved {
			address = "192.0.2.1"
		}
		r.warmEdge = &WarmEdge{Engine: hostEngine, Host: "pool-host", Address: func() string { return address }}
		const name = "warm-test"
		var revokedWhile engine.State
		driver.onRevoke = func() {
			if inst, err := r.engine.Driver.Instance(t.Context(), name); err == nil {
				revokedWhile = r.engine.State(t.Context(), inst)
			}
		}
		plan, err := r.newSnapshotPlan(r.snapshotBase(), machineSnapshotCreate("sbx_1"))
		if err != nil {
			t.Fatal(err)
		}
		uid, gid := int64(1000), int64(1000)
		warm := &agentlayer.WarmSnapshotPlan{Account: sandboxuser.User{Name: "builder", UID: &uid, GID: &gid, HomeDirectory: "/home/builder"}, Target: "/workspace/project", Commit: strings.Repeat("a", 40), OriginToken: "origin"}
		id := layout.SnapshotIDPrefix + name
		ctx, cancel := context.WithTimeout(t.Context(), snapshotBuildTimeout)
		build := newSnapshotBuild(plan.name())
		err = r.buildMachineImage(ctx, build, plan, "warmkey", name, id, "", warm, nil, func(machine.Instance) error { return nil })
		cancel()
		if !resolved {
			if err == nil {
				t.Fatal("a warm build before the pool's host resolved was built")
			}
			if len(events) != 0 {
				t.Errorf("a refused warm build: %v, want no VM made and nothing minted", events)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"create " + name, "revoke edge:build-id"}; !slices.Equal(events, want) {
			t.Errorf("events = %v, want %v", events, want)
		}
		if revokedWhile != engine.Running {
			t.Errorf("the credential was revoked with the build's machine %s, want it still running, before its stop", revokedWhile)
		}
	}
}

// A failure past its retry time holds nothing back and is no longer
// reported, so the sweep removes it; one still waiting stays.
func TestWarmFailuresPastTheirRetryAreSwept(t *testing.T) {
	r := newMachineFixture(t, nil).runtime
	now := time.Now().UTC()
	expired, waiting := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for key, retry := range map[string]time.Time{expired: now.Add(-time.Minute), waiting: now.Add(time.Hour)} {
		if err := writeWarmJSON(r.warmPath(warmFailures, key), warmFailure{Commit: "c", FailedAt: now, RetryAfter: retry, Error: "e"}); err != nil {
			t.Fatal(err)
		}
	}
	r.snapshots.records.Lock()
	err := r.sweepWarmFailures(now)
	r.snapshots.records.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.warmPath(warmFailures, expired)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expired failure still recorded: %v", err)
	}
	if _, err := os.Stat(r.warmPath(warmFailures, waiting)); err != nil {
		t.Errorf("waiting failure removed: %v", err)
	}
}

// A create whose checkout a warm build would refuse, such as one outside
// /workspace, never asks for one: it goes the plan snapshot's way.
func TestAWarmBuildIsNotAskedForATargetItWouldRefuse(t *testing.T) {
	r := newMachineFixture(t, nil).runtime
	create := func(directory string) *warmIntent {
		req := machineSnapshotCreate("sbx_1")
		req.Config.Source = workerclient.NewOptGitSource(workerclient.GitSource{
			Kind: workerclient.GitSourceKindGit, Slug: workerclient.NewOptString("primary"),
			CacheKey: workerclient.NewOptString("remote/example.org/project"), Delivery: workerclient.NewOptGitSourceDelivery(workerclient.GitSourceDeliveryCache),
			Destination: workerclient.NewOptGitSourceDestination(workerclient.GitSourceDestination{Directory: workerclient.NewOptString(directory)}),
		})
		req.Config.User = workerclient.NewOptSandboxUser(workerclient.SandboxUser{
			Name: workerclient.NewOptString("builder"), UID: workerclient.NewOptInt64(1000), Gid: workerclient.NewOptInt64(1000), HomeDirectory: workerclient.NewOptString("/home/builder"),
		})
		return r.warmIntent(req, true)
	}
	if create("/workspace/project") == nil {
		t.Fatal("a checkout in /workspace has no warm intent")
	}
	for _, directory := range []string{"~/src/project", "/srv/project"} {
		if intent := create(directory); intent != nil {
			t.Errorf("checkout %s has a warm intent for %s", directory, intent.Plan.Target)
		}
	}
}

type lookupCountingDriver struct {
	machine.Driver
	lookups int
}

func (d *lookupCountingDriver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	d.lookups++
	return d.Driver.Instance(ctx, name)
}

// A repository that has not opted in and has no warm record names no VM, so
// dropping its image asks the driver nothing.
func TestDroppingNoWarmImageAsksTheDriverNothing(t *testing.T) {
	r := newMachineFixture(t, nil).runtime
	driver := &lookupCountingDriver{Driver: r.engine.Driver}
	r.engine.Driver = driver
	if err := r.dropWarmVM(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if driver.lookups != 0 {
		t.Fatalf("driver asked %d times for a nameless machine", driver.lookups)
	}
}

// A warm build's VM name fits every driver, Archil's the tightest: its
// sandbox is dvm-<pool>--<name>, at most 63 characters, under a sandbox
// machine's pool-<16> scope. The sweep knows it as a warm VM, and nothing of
// another shape.
func TestAWarmBuildsNameFitsArchilAndIsKnownByTheSweep(t *testing.T) {
	name, err := newWarmMachineName(strings.Repeat("k", 64), strings.Repeat("c", 40), time.Date(2026, 12, 9, 6, 42, 3, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if sandbox := "dvm-pool-aq7zy0ry5xh7e710--" + name; len(sandbox) > 63 {
		t.Fatalf("%s makes Archil's sandbox %s, %d characters", name, sandbox, len(sandbox))
	}
	if !strings.HasPrefix(name, "warm-20261209t064203z-") || !warmMachineName(name) {
		t.Fatalf("%s is not known as a warm VM", name)
	}
	for _, other := range []string{"warm-20261209t064203z-" + strings.Repeat("a", 24), "warm-foo", "snap-" + strings.Repeat("a", 24)} {
		if warmMachineName(other) {
			t.Errorf("%s is taken for a warm VM", other)
		}
	}
}
