package execs

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/x/shorttmp"
)

// recordDuringObservation has end written by write while an agent's
// observation of a running exec is between its read and its write, and returns
// the record as both leave it.
func recordDuringObservation(t *testing.T, write func(path string, end Exec)) Exec {
	t.Helper()
	m := &Manager{runtimeDir: t.TempDir(), records: map[string]*recordLock{}}
	running := Exec{ID: "exec_1", Unit: "discobox-exec-exec_1", Status: StatusRunning}
	path := m.runtimePath(running.ID)
	if err := writeRuntime(path, running); err != nil {
		t.Fatal(err)
	}

	record := m.lockRecord(running.ID)
	observed, ok := m.readRuntime(running.ID)
	if !ok || observed.Status != StatusRunning {
		t.Fatalf("observed %+v, %v", observed, ok)
	}
	code := int64(3)
	ended := observed
	ended.Status, ended.ExitCode = StatusExited, &code
	done := make(chan struct{})
	go func() {
		defer close(done)
		write(path, ended)
	}()
	// Long enough for a write that does not wait to have landed.
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
	}
	err := writeRuntime(path, observed)
	record.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run's end was never written")
	}
	got, err := readRuntime(path)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The shim writes a run's record from a process of its own: an agent's
// observation in flight must not write the run back over its exit.
func TestTheShimsExitOutlastsAnObservationInFlight(t *testing.T) {
	got := recordDuringObservation(t, func(path string, end Exec) {
		r := &shimRuntime{cfg: ShimConfig{RuntimePath: path}}
		if err := r.writeStatusValue(end); err != nil {
			t.Error(err)
		}
	})
	if got.Status != StatusExited || got.ExitCode == nil || *got.ExitCode != 3 {
		t.Fatalf("record = %s, code %v", got.Status, got.ExitCode)
	}
}

// A shim answers a start with the run as it was when it was asked, and writes
// the record itself: an exit, or a stop, recorded by the time the answer
// arrives is not written over.
func TestAStartsAnswerDoesNotUndoTheRunsEnd(t *testing.T) {
	dir := shorttmp.Dir(t)
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Units:       &fakeUnitManager{},
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"true"}, Workdir: dir})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", created.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	shim := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		started := time.Now().UTC()
		running := created
		running.Status, running.StartedAt = StatusRunning, &started
		code := int64(3)
		exited := running
		exited.Status, exited.ExitCode, exited.ExitedAt = StatusExited, &code, &started
		unlock := lockRuntime(exited.RuntimePath)
		err := writeRuntime(exited.RuntimePath, exited)
		unlock()
		if err != nil {
			t.Error(err)
		}
		answer, err := json.Marshal(running)
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write(answer)
	})}
	go func() { _ = shim.Serve(listener) }()
	t.Cleanup(func() { _ = shim.Close() })

	started, err := manager.Start(context.WithoutCancel(t.Context()), testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	record, ok := manager.readRuntime(created.ID)
	for _, got := range []Exec{started, record} {
		if !ok || got.Status != StatusExited || got.ExitCode == nil || *got.ExitCode != 3 {
			t.Fatalf("after the start: %s, code %v", got.Status, got.ExitCode)
		}
	}
}

// A listing observes every ended run and writes none of their records, so it
// leaves no lock file beside them.
func TestObservingAnEndedRunLeavesNoLockFile(t *testing.T) {
	m := &Manager{runtimeDir: t.TempDir(), records: map[string]*recordLock{}}
	ended := Exec{ID: "exec_1", Unit: "discobox-exec-exec_1", Status: StatusExited}
	m.refreshExec(t.Context(), ended, false)
	if _, err := os.Stat(m.runtimePath(ended.ID) + runtimeLockSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat the lock file after observing an ended run = %v", err)
	}
}
