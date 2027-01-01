//go:build !windows

package execs

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/pkg/execcaller"
)

// createDuringSweepAudit creates an exec while a sweep is loading the store's
// records, and holds the create after it has saved its record and before it
// starts its unit.
type createDuringSweepAudit struct {
	*contractAudit
	create        func()
	saved, finish chan struct{}
}

func (a *createDuringSweepAudit) LoadExecRecords(ctx context.Context) ([]Exec, error) {
	if create := a.create; create != nil {
		a.create = nil
		go create()
		<-a.saved
	}
	return a.contractAudit.LoadExecRecords(ctx)
}

func (a *createDuringSweepAudit) RecordExecEvent(_ context.Context, _ string, _ execcaller.Caller, typ, _ string, _ map[string]any) error {
	if typ == "exec.created" {
		close(a.saved)
		<-a.finish
	}
	return nil
}

func TestSweepDoesNotLoseAnExecCreatedWhileItRuns(t *testing.T) {
	runtimeDir := contractRuntimeDir(t)
	audit := &createDuringSweepAudit{contractAudit: newContractAudit(), saved: make(chan struct{}), finish: make(chan struct{})}
	units := NewSupervisor(filepath.Join(runtimeDir, supervisorDirName))
	manager, err := NewManagerWithConfig(ManagerConfig{WorkingRoot: t.TempDir(), RuntimeDir: runtimeDir, Units: units, Audit: audit})
	if err != nil {
		t.Fatal(err)
	}
	var created Exec
	done := make(chan error, 1)
	audit.create = func() {
		var err error
		created, err = manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"sleep", "600"}})
		done <- err
	}

	manager.Sweep(context.Background())
	swept, _ := manager.readRuntime(manager.runtimeExecs()[0].ID)

	close(audit.finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = units.Stop(context.Background(), created.Unit) })
	if swept.Status != StatusStarting {
		t.Fatalf("exec created during a sweep reads %s (%q), want starting", swept.Status, swept.Error)
	}
}
