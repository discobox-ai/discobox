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

// A host that writes reports an ok host condition, and leaves nothing behind
// in the directories it checked.
func TestHostCheckReportsAHostThatWrites(t *testing.T) {
	dir := t.TempDir()
	check := newHostCheck("pool-1", dir, dir, filepath.Join(dir, "not-made-yet"))
	if condition := check.condition(time.Now()); condition.Type != poolhealth.TypeHost || condition.Status != poolhealth.StatusOK {
		t.Fatalf("condition = %#v, want an ok host", condition)
	}
	if _, err := os.Stat(filepath.Join(dir, hostCheckFile("pool-1"))); !os.IsNotExist(err) {
		t.Fatalf("the check's file is left behind: %v", err)
	}
}

// A write the host refuses is a failed host, reported with a message naming
// why and the time it was first seen, which later failures keep; a host that
// writes again is ok again.
func TestHostCheckReportsAWriteTheHostRefuses(t *testing.T) {
	dir := t.TempDir()
	// A regular file where a directory is checked: every write under it
	// fails, as one on a filesystem gone read-only does, whoever runs it.
	blocked := filepath.Join(dir, "state")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check := newHostCheck("pool-1", blocked)
	first := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	condition := check.condition(first)
	if condition.Status != poolhealth.StatusFailed || condition.Healthy() {
		t.Fatalf("condition = %#v, want a failed host", condition)
	}
	if !strings.HasPrefix(condition.Message, "the pool's host cannot write its disk: ") || !strings.Contains(condition.Message, blocked) {
		t.Fatalf("message = %q, want it to say the host cannot write and name %s", condition.Message, blocked)
	}
	condition = check.condition(first.Add(time.Minute))
	if condition.Since == nil || !condition.Since.Equal(first) {
		t.Fatalf("since = %v, want the first failure, %s", condition.Since, first)
	}

	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if condition := check.condition(first.Add(2 * time.Minute)); condition.Status != poolhealth.StatusOK {
		t.Fatalf("condition = %#v, want the host ok once it writes again", condition)
	}
}

// A report from a host that cannot write its disk takes no new sandbox, is
// degraded, and says why in its own `host` health condition, apart from the
// disk's; the agent itself still answers, so it is ready.
func TestStatusReporterReportsAHostThatCannotWrite(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()
	root := layout.ContainerAt(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(root.Dir()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root.Dir(), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, root, bootstrap, identity, client, dockerPoolStatus(), gitcache.New(t.TempDir()), filesystemUsage, time.Hour); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 1)

	client.mu.Lock()
	defer client.mu.Unlock()
	call := client.calls[0]
	if !call.Ready || call.Schedulable || !call.Degraded {
		t.Fatalf("report = ready %t schedulable %t degraded %t, want a ready pool, degraded and taking no sandbox", call.Ready, call.Schedulable, call.Degraded)
	}
	host, ok := poolhealth.Find(call.HealthConditions, poolhealth.TypeHost)
	if !ok || host.Status != poolhealth.StatusFailed || host.Message == "" || host.Since == nil {
		t.Fatalf("host condition = %#v, want a failed host with its message and since", host)
	}
	if disk, ok := poolhealth.Find(call.HealthConditions, poolhealth.TypeDisk); !ok || !disk.Healthy() {
		t.Fatalf("disk condition = %#v, want its own condition, apart from the host's", disk)
	}
}

// A host that writes reports an ok host condition on every report.
func TestStatusReporterReportsAHostThatWrites(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), gitcache.New(t.TempDir()), filesystemUsage, time.Hour); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 1)

	client.mu.Lock()
	defer client.mu.Unlock()
	if host, ok := poolhealth.Find(client.calls[0].HealthConditions, poolhealth.TypeHost); !ok || host.Status != poolhealth.StatusOK {
		t.Fatalf("host condition = %#v, want an ok host", host)
	}
}
