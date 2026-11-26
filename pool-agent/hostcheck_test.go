package poolagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
)

// A host that writes reports a ready host condition, and leaves nothing
// behind in the directories it checked.
func TestHostCheckReportsAHostThatWrites(t *testing.T) {
	dir := t.TempDir()
	check := newHostCheck("pool-1", dir, dir, filepath.Join(dir, "not-made-yet"))
	condition, failed := check.condition(time.Now())
	if failed || condition["status"] != "ready" {
		t.Fatalf("condition = %#v, failed %t; want a ready host", condition, failed)
	}
	if _, err := os.Stat(filepath.Join(dir, hostCheckFile("pool-1"))); !os.IsNotExist(err) {
		t.Fatalf("the check's file is left behind: %v", err)
	}
}

// A write the host refuses is a failed host, reported with its reason and
// the time it was first seen, which later failures keep; a host that writes
// again is ready again.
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
	condition, failed := check.condition(first)
	if !failed || condition["status"] != "failed" {
		t.Fatalf("condition = %#v, failed %t; want a failed host", condition, failed)
	}
	if reason, _ := condition["reason"].(string); !strings.Contains(reason, blocked) {
		t.Fatalf("reason = %q, want it to name %s", reason, blocked)
	}
	condition, _ = check.condition(first.Add(time.Minute))
	if condition["since"] != first.Format(time.RFC3339) {
		t.Fatalf("since = %v, want the first failure, %s", condition["since"], first.Format(time.RFC3339))
	}

	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if condition, failed := check.condition(first.Add(2 * time.Minute)); failed || condition["status"] != "ready" {
		t.Fatalf("condition = %#v, failed %t; want the host ready once it writes again", condition, failed)
	}
}

// A report from a host that cannot write its disk takes no new sandbox, is
// degraded, and says why in its host condition; the agent itself still
// answers, so it is ready.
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
	if err := startStatusReporter(ctx, logger, root, bootstrap, identity, client, dockerPoolStatus(), filesystemUsage, time.Hour); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 1)

	client.mu.Lock()
	defer client.mu.Unlock()
	call := client.calls[0]
	if !call.Ready || call.Schedulable || !call.Degraded {
		t.Fatalf("report = ready %t schedulable %t degraded %t, want a ready pool, degraded and taking no sandbox", call.Ready, call.Schedulable, call.Degraded)
	}
	conditions, _ := call.Conditions.(map[string]any)
	host, _ := conditions["host"].(map[string]any)
	if host["status"] != "failed" || host["reason"] == "" || host["since"] == "" {
		t.Fatalf("host condition = %#v, want a failed host with its reason and since", conditions["host"])
	}
}

// A host that writes reports a ready host condition on every report.
func TestStatusReporterReportsAHostThatWrites(t *testing.T) {
	client := newRecordingStatusClient()
	bootstrap, identity, logger := testReporterArgs()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startStatusReporter(ctx, logger, layout.ContainerAt(t.TempDir()), bootstrap, identity, client, dockerPoolStatus(), filesystemUsage, time.Hour); err != nil {
		t.Fatalf("start status reporter: %v", err)
	}
	client.waitForCalls(t, 1)

	client.mu.Lock()
	defer client.mu.Unlock()
	conditions, _ := client.calls[0].Conditions.(map[string]any)
	if host, _ := conditions["host"].(map[string]any); host["status"] != "ready" {
		t.Fatalf("host condition = %#v, want a ready host", conditions["host"])
	}
}
