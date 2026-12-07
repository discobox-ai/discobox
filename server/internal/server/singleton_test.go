package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/internal/filelock"
)

func TestAcquireSingletonTakesFreeLock(t *testing.T) {
	dir := t.TempDir()
	hold, err := acquireSingleton(context.Background(), dir, nil, nil)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer hold.release()

	// Read while it is held, as a second server reads it.
	if holder, ok := filelock.ReadHolder(filepath.Join(dir, singletonLockName)); !ok || holder.PID != os.Getpid() {
		t.Fatalf("lock file records %+v, %v, want pid %d", holder, ok, os.Getpid())
	}
}

// TestAcquireSingletonBlocksSecondHolder is the regression this exists for: a
// second server on the same data directory must not start. Before the lock it
// bound the unix socket straight over the incumbent and both kept running.
func TestAcquireSingletonBlocksSecondHolder(t *testing.T) {
	dir := t.TempDir()
	hold, err := acquireSingleton(context.Background(), dir, nil, nil)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer hold.release()

	// The lock is per open file description, so a second acquire in this
	// process exercises the same kernel path a second process takes.
	if _, err := filelock.TryAcquire(filepath.Join(dir, singletonLockName)); !errors.Is(err, filelock.ErrBusy) {
		t.Fatalf("second acquire err = %v, want filelock.ErrBusy", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if _, err := acquireSingleton(ctx, dir, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting acquire err = %v, want DeadlineExceeded", err)
	}
}

// TestAcquireSingletonProceedsAfterRelease covers the handoff: the incumbent
// exiting must let the waiter in, which is what makes a dev rebuild recover
// instead of leaving two servers.
func TestAcquireSingletonProceedsAfterRelease(t *testing.T) {
	dir := t.TempDir()
	hold, err := acquireSingleton(context.Background(), dir, nil, nil)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		hold.release()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	second, err := acquireSingleton(ctx, dir, nil, nil)
	if err != nil {
		t.Fatalf("second acquire after release: %v", err)
	}
	second.release()
}

// TestAcquireSingletonSeparateDataDirsDoNotConflict pins the chosen boundary:
// the lock is scoped to the data directory, so unrelated servers on their own
// databases are independent.
func TestAcquireSingletonSeparateDataDirsDoNotConflict(t *testing.T) {
	first, err := acquireSingleton(context.Background(), t.TempDir(), nil, nil)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer first.release()
	second, err := acquireSingleton(context.Background(), t.TempDir(), nil, nil)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	defer second.release()
}

func TestAcquireSingletonRequiresDataDir(t *testing.T) {
	if _, err := acquireSingleton(context.Background(), "  ", nil, nil); err == nil {
		t.Fatal("acquire with empty data dir succeeded, want error")
	}
}

func TestDescribeSingletonHolderFallsBackWithoutPID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, singletonLockName)
	if got := describeSingletonHolder(path); !strings.Contains(got, "another discobox-server") {
		t.Fatalf("missing lock file described as %q", got)
	}
	if err := os.WriteFile(path, []byte("not-a-pid"), 0o600); err != nil {
		t.Fatalf("write lock file: %v", err)
	}
	if got := describeSingletonHolder(path); got != "another discobox-server" {
		t.Fatalf("unparsable pid described as %q", got)
	}
	// A holder's record, past the locked byte, naming a running process.
	record := fmt.Sprintf("\x00{\"pid\":%d}", os.Getpid())
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatalf("write lock file: %v", err)
	}
	if got := describeSingletonHolder(path); !strings.Contains(got, strconv.Itoa(os.Getpid())) {
		t.Fatalf("described holder %q, want it to name pid %d", got, os.Getpid())
	}
}

func TestSingletonRecordLifetimeAndUnreachableDiagnostic(t *testing.T) {
	dir := t.TempDir()
	raw := "http://127.0.0.1:1"
	hold, err := acquireSingleton(context.Background(), dir, []string{raw}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.release()
	record := filepath.Join(dir, "server-holder.json")
	info, err := os.Stat(record)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("record mode = %v", info.Mode())
	}
	start := time.Now()
	_, err = acquireSingleton(context.Background(), dir, []string{"http://127.0.0.1:2"}, nil)
	if err == nil {
		t.Fatal("unreachable holder accepted")
	}
	for _, want := range []string{"unreachable", strconv.Itoa(os.Getpid()), raw, "--server", "server.lock", "127.0.0.1:2"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q missing from %v", want, err)
		}
	}
	if time.Since(start) > 8*time.Second {
		t.Fatal("discovery exceeded initial answer budget")
	}
	hold.release()
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("record survived release: %v", err)
	}
}

func TestSingletonPreservesStartupAndHandoffs(t *testing.T) {
	for _, mode := range []string{"starting", "accepted shutdown", "older upgrade"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			// A legacy holder supplies no metadata; the upgrade evidence comes from
			// the CLI that observed and stopped it before the listener disappeared.
			held, err := filelock.TryAcquire(filepath.Join(dir, singletonLockName))
			if err != nil {
				t.Fatal(err)
			}
			defer held.Release()
			raw := "http://127.0.0.1:1"
			if mode == "older upgrade" {
				t.Setenv("DISCOBOX_SERVER_HANDOFF", raw)
			} else {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if mode == "accepted shutdown" && r.URL.Path == "/shutdown" {
						w.WriteHeader(200)
						return
					}
					w.WriteHeader(503)
					_, _ = w.Write([]byte(`{"status":"starting","phase":"initializing providers"}`))
				}))
				defer server.Close()
				raw = server.URL
			}
			done := make(chan struct{})
			go func() { defer close(done); time.Sleep(4 * time.Second); _ = held.Release() }()
			defer func() { <-done }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			hold, err := acquireSingleton(ctx, dir, []string{raw}, nil)
			if err != nil {
				t.Fatalf("%s handoff: %v", mode, err)
			}
			hold.release()
		})
	}
}

func TestSingletonStaleRecordDoesNotStrandFreeLock(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "server-holder.json"), []byte(`{"pid":123,"endpoints":["http://old"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hold, err := acquireSingleton(context.Background(), dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	hold.release()
}

func TestSingletonStartingHealthSurvivesStalledShutdown(t *testing.T) {
	dir := t.TempDir()
	held, err := filelock.TryAcquire(filepath.Join(dir, singletonLockName))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/shutdown" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"status":"starting","phase":"initializing"}`))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err = acquireSingleton(ctx, dir, []string{server.URL}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("starting server misclassified: %v", err)
	}
}

// TestAcquireSingletonWaitsForHolderThatIsShuttingDown is a server stopping
// after `admin server shutdown`: it has closed its listener but still holds
// the lock while its providers stop (a libkrun pool VM powers off for
// seconds). A new server started in that window must wait for the lock, not
// refuse the holder as unreachable.
func TestAcquireSingletonWaitsForHolderThatIsShuttingDown(t *testing.T) {
	dir := t.TempDir()
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	raw := holder.URL
	hold, err := acquireSingleton(context.Background(), dir, []string{raw}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The shutdown: the listener goes first, as Run does it, and the lock
	// some seconds later — past the discovery grace an unreachable holder
	// gets.
	hold.markStopping()
	holder.Close()
	done := make(chan struct{})
	go func() { defer close(done); time.Sleep(4 * time.Second); hold.release() }()
	defer func() { <-done }()

	var phases []string
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	second, err := acquireSingleton(ctx, dir, []string{raw}, func(phase string) { phases = append(phases, phase) })
	if err != nil {
		t.Fatalf("a holder shutting down was refused instead of waited out: %v", err)
	}
	second.release()
	// The wait is handed to the launcher, naming the holder and what it is
	// doing, for the CLI's progress line.
	if len(phases) == 0 || !strings.Contains(phases[0], "pid "+strconv.Itoa(os.Getpid())) || !strings.Contains(phases[0], "finish stopping") {
		t.Fatalf("waiting reported %q, want the stopping holder named", phases)
	}
}

// TestSingletonStoppingRecordOfAnotherProcessIsNotEvidence: a stopping record
// left by a process that no longer holds the lock (one killed mid-shutdown,
// whose lock the kernel released) must not make the live holder look like it
// is leaving. The holder stays an unreachable one, refused within the grace.
func TestSingletonStoppingRecordOfAnotherProcessIsNotEvidence(t *testing.T) {
	dir := t.TempDir()
	hold, err := acquireSingleton(context.Background(), dir, []string{"http://127.0.0.1:1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.release()
	if err := publishSingleton(filepath.Join(dir, singletonRecordName), singletonRecord{PID: os.Getpid() + 1, Stopping: true}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = acquireSingleton(context.Background(), dir, []string{"http://127.0.0.1:2"}, nil)
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("holder with another process's stopping record: %v", err)
	}
	if time.Since(start) > 8*time.Second {
		t.Fatal("a stale stopping record extended the discovery grace")
	}
}

// TestSingletonStoppingHolderIsBounded: a holder that said it is stopping and
// never lets go is stuck, and is reported as such once the shutdown allowance
// is spent, rather than waited on for the five-minute handoff allowance.
func TestSingletonStoppingHolderIsBounded(t *testing.T) {
	allowance := singletonStoppingAllowance
	singletonStoppingAllowance = 3 * time.Second
	t.Cleanup(func() { singletonStoppingAllowance = allowance })
	dir := t.TempDir()
	hold, err := acquireSingleton(context.Background(), dir, []string{"http://127.0.0.1:1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.release()
	hold.markStopping()
	start := time.Now()
	_, err = acquireSingleton(context.Background(), dir, []string{"http://127.0.0.1:1"}, nil)
	if err == nil || !strings.Contains(err.Error(), "has been stopping for over") || !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Fatalf("stuck stopping holder: %v", err)
	}
	if elapsed := time.Since(start); elapsed < singletonStoppingAllowance || elapsed > singletonStoppingAllowance+5*time.Second {
		t.Fatalf("stuck stopping holder reported after %s, want about %s", elapsed, singletonStoppingAllowance)
	}
}

// TestSingletonMarkStoppingAfterReleaseLeavesNoRecord: Run marks the stop from
// more than one goroutine, and a late mark must not write a record for a lock
// that is no longer held.
func TestSingletonMarkStoppingAfterReleaseLeavesNoRecord(t *testing.T) {
	dir := t.TempDir()
	hold, err := acquireSingleton(context.Background(), dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	hold.markStopping()
	record, err := readSingletonRecord(filepath.Join(dir, singletonRecordName))
	if err != nil || !record.Stopping || record.PID != os.Getpid() {
		t.Fatalf("stopping record = %+v, %v", record, err)
	}
	hold.release()
	hold.markStopping()
	if _, err := os.Stat(filepath.Join(dir, singletonRecordName)); !os.IsNotExist(err) {
		t.Fatalf("record written after release: %v", err)
	}
}

// TestSingletonStoppingDoesNotShortenAHandoff: a holder marks itself stopping on
// every accepted shutdown, so a waiter that had its shutdown accepted sees
// both. The handoff keeps its own allowance; the stopping bound, meant for a
// holder this waiter knows nothing else about, must not cut it short.
func TestSingletonStoppingDoesNotShortenAHandoff(t *testing.T) {
	allowance := singletonStoppingAllowance
	singletonStoppingAllowance = time.Second
	t.Cleanup(func() { singletonStoppingAllowance = allowance })
	dir := t.TempDir()
	var hold *singletonHold
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/shutdown" {
			w.WriteHeader(http.StatusAccepted)
			hold.markStopping()
			return
		}
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	defer holder.Close()
	hold, err := acquireSingleton(context.Background(), dir, []string{holder.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); time.Sleep(4 * time.Second); hold.release() }()
	defer func() { <-done }()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	second, err := acquireSingleton(ctx, dir, []string{holder.URL}, nil)
	if err != nil {
		t.Fatalf("a handoff was cut short by the stopping bound: %v", err)
	}
	second.release()
}

// TestSingletonStoppingIsReadEveryPass: the record can stop saying the holder
// is stopping — the lock changed hands, or a leftover record was replaced by
// the new holder's own. The waiter then treats the holder as it would any
// other, with a fresh discovery grace (a new holder may not have bound yet),
// and an unreachable one is refused rather than waited on as stopping.
func TestSingletonStoppingIsReadEveryPass(t *testing.T) {
	dir := t.TempDir()
	hold, err := acquireSingleton(context.Background(), dir, []string{"http://127.0.0.1:1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.release()
	hold.markStopping()
	go func() {
		time.Sleep(4 * time.Second)
		_ = publishSingleton(filepath.Join(dir, singletonRecordName), singletonRecord{PID: os.Getpid(), Endpoints: []string{"http://127.0.0.1:1"}})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	_, err = acquireSingleton(ctx, dir, []string{"http://127.0.0.1:2"}, nil)
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("holder no longer stopping: %v", err)
	}
	// Refused only once the grace begun when the marker cleared ran out.
	if elapsed := time.Since(start); elapsed < 7*time.Second || elapsed > 15*time.Second {
		t.Fatalf("refused %s after the start, want a fresh three-second grace after the marker cleared at four", elapsed)
	}
}
