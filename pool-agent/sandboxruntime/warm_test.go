package sandboxruntime

import (
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestWarmBuildServesOnlyDeliveredMembersAndFallsBackToPlan(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	ctx := t.Context()
	first := machineSnapshotCreate("sbx_1")
	if _, err := r.CreateSandbox(ctx, first); err != nil {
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

	makeBox := func(id string, member, deliver bool) *Sandbox {
		t.Helper()
		if deliver {
			refs := map[string]string{"refs/heads/main": tip, "refs/remotes/origin/main": tip, sourcecache.DefaultHeadRef: tip}
			if pin, err := r.gitCache.Pin(ctx, cache, id, "primary", refs, ""); err != nil || len(pin.Missing) != 0 {
				t.Fatalf("pin %s: %+v, %v", id, pin, err)
			}
		}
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
		createCtx := ctx
		if member {
			createCtx = WithWarmCreate(ctx)
		}
		if _, err := r.CreateSandbox(createCtx, req); err != nil {
			t.Fatal(err)
		}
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
