package poolagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
)

// A Git cache that keeps its refs packed is ok; one that has failed to pack
// enough times in a row is impaired, naming the cache and git's first line,
// since the first failing cache began.
func TestGitCacheCondition(t *testing.T) {
	if c := gitCacheCondition(nil); c.Type != poolhealth.TypeGitCache || c.Status != poolhealth.StatusOK || c.Message != "" || c.Since != nil {
		t.Fatalf("no failures = %#v, want ok", c)
	}
	early := time.Date(2026, 12, 10, 0, 23, 0, 0, time.UTC)
	c := gitCacheCondition([]gitcache.PackFailure{
		{Key: "remote/github.com/acme/one", Failures: 3, Since: early.Add(time.Hour), Err: "git pack-refs: exit status 128: fatal: Unable to create 'packed-refs.lock': File exists.\n\nAnother git process seems to be running"},
		{Key: "remote/github.com/acme/two", Failures: 9, Since: early, Err: "other"},
	})
	if c.Status != poolhealth.StatusImpaired || !c.Healthy() || c.Since == nil || !c.Since.Equal(early) {
		t.Fatalf("condition = %#v, want impaired, healthy, since the earliest failure", c)
	}
	const want = "2 of the pool's Git caches fail to pack their refs; the pool's Git cache of remote/github.com/acme/one has failed to pack its refs 3 times in a row, so sources from it are slow to reach their boxes: git pack-refs: exit status 128: fatal: Unable to create 'packed-refs.lock': File exists."
	if c.Message != want {
		t.Fatalf("message = %q, want %q", c.Message, want)
	}
	long := gitCacheCondition([]gitcache.PackFailure{{Key: strings.Repeat("é", poolhealth.MaxMessage), Failures: 3, Since: early}})
	if len(long.Message) > poolhealth.MaxMessage || !strings.HasSuffix(long.Message, "…") {
		t.Fatalf("a long message is %d bytes, want at most %d, cut with an ellipsis", len(long.Message), poolhealth.MaxMessage)
	}
}

// A pool whose Git cache keeps failing to pack reports it impaired, and
// still takes sandboxes: the condition is reported, and holds nothing.
func TestStatusReporterReportsAnImpairedGitCacheAndStillSchedules(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()
	store := gitcache.New(t.TempDir())
	path, release, err := store.Use(t.Context(), "remote/github.com/acme/widget")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// A lock another git holds, not yet stale: every pack fails on it.
	if err := os.WriteFile(filepath.Join(path, "packed-refs.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range gitcache.PackFailureLimit {
		if err := store.Delivered(context.Background(), path, "sbx-one", "widget", false, ""); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), store, filesystemUsage, time.Hour); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 1)
	client.mu.Lock()
	call := client.calls[0]
	client.mu.Unlock()
	c := healthOf(t, call, poolhealth.TypeGitCache)
	if c.Status != poolhealth.StatusImpaired || !strings.Contains(c.Message, "remote/github.com/acme/widget") || c.Since == nil {
		t.Fatalf("gitCache condition = %#v, want impaired, naming the cache", c)
	}
	if !call.Ready || !call.Schedulable || call.Degraded {
		t.Fatalf("report = ready %t schedulable %t degraded %t, want a pool that still schedules", call.Ready, call.Schedulable, call.Degraded)
	}
}
