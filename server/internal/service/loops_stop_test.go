package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
)

// Stop ends the loops Start left running, the host memory watch among them,
// even while the context the service started with lives on, as it does when
// the server is stopped by POST /shutdown or a listener error: the caller closes the database next,
// and a loop still running writes to it.
func TestStopEndsTheLoopsStartLeftRunning(t *testing.T) {
	ctx := context.Background()
	st, db := newProviderInstanceTestStore(ctx, t)
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, st, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})

	// The label is inherited by every goroutine Start starts, which tells
	// this service's watch from one another test left behind.
	pprof.Do(ctx, pprof.Labels("test", t.Name()), func(ctx context.Context) {
		err = svc.Start(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, loop := range startedLoops {
		if !waitForLoop(t, loop) {
			t.Fatalf("%s never started", loop)
		}
	}
	if err := svc.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	for _, loop := range startedLoops {
		if loopRunning(t, loop) {
			t.Errorf("%s is still running after Stop returned", loop)
		}
	}
}

// A Start that fails once its loops are running ends them before it returns:
// its caller does not call Stop, and closes the database next.
func TestFailedStartEndsItsLoops(t *testing.T) {
	ctx := context.Background()
	st, db := newProviderInstanceTestStore(ctx, t)
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, st, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})

	// Fail the read of the provider instances that Start makes last, once
	// every loop is running.
	errRead := errors.New("provider instances cannot be read")
	failRead := func(tx *gorm.DB) {
		if !strings.Contains(string(debug.Stack()), ").EnsureExistingSandboxProviderInstances(") {
			return
		}
		for _, loop := range startedLoops {
			if !waitForLoop(t, loop) {
				t.Errorf("%s never started", loop)
			}
		}
		_ = tx.AddError(errRead)
	}
	if err := db.Read.Callback().Query().Before("gorm:query").Register("test:fail_provider_read", failRead); err != nil {
		t.Fatal(err)
	}
	pprof.Do(ctx, pprof.Labels("test", t.Name()), func(ctx context.Context) {
		err = svc.Start(ctx)
	})
	if !errors.Is(err, errRead) {
		t.Fatalf("Start = %v, want %v", err, errRead)
	}
	for _, loop := range startedLoops {
		if loopRunning(t, loop) {
			t.Errorf("%s is still running after Start failed", loop)
		}
	}
}

// Stop does not wait out a release resolution the pinning loop is inside. The
// resolution runs on past the loop's context, and the registry here never
// answers it, so only the asset service's stop ends it.
func TestStopEndsAResolutionThePinningLoopIsInside(t *testing.T) {
	asked := make(chan struct{})
	var once sync.Once
	registry := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(asked) })
		<-r.Context().Done()
	}))
	t.Cleanup(func() {
		// Close waits for the requests still open, which nothing else ends
		// when this test fails.
		registry.CloseClientConnections()
		registry.Close()
	})

	ctx := context.Background()
	st, db := newProviderInstanceTestStore(ctx, t)
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, st, engine, Options{
		Cluster: joinMember(t, db.Write), AssetDir: t.TempDir(),
		Harnesses: harnessdefs.References{PlatformBundle: strings.TrimPrefix(registry.URL, "http://") + "/platform:latest"},
	})
	// The service is not started, so no other read resolves the bundle first:
	// one that waits on another's resolution returns with its own context.
	svc.stopPinningUndelivered = runUntilStopped(ctx, func(ctx context.Context) {
		_, _ = svc.assets.CurrentRelease(ctx)
	})
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the registry was never asked")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- svc.Stop(ctx) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop is still waiting for the pinning loop's resolution")
	}
}

// startedLoops are the functions of the loops Start leaves running on every
// server until it stops. KeepMovingSavedHarnessData is not one: it returns by
// itself when no older server shares the database.
var startedLoops = []string{"WatchHostMemory", "KeepPinningUndelivered", "watchServerLevels"}

// waitForLoop waits for loop to be running, and reports false if it is not
// within ten seconds.
func waitForLoop(t *testing.T, loop string) bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !loopRunning(t, loop) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

// loopRunning reports whether a goroutine labeled with this test's name is in
// the function named loop.
func loopRunning(t *testing.T, loop string) bool {
	t.Helper()
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		t.Error(err)
		return false
	}
	for goroutine := range strings.SplitSeq(profile.String(), "\n\n") {
		if strings.Contains(goroutine, `"test":"`+t.Name()+`"`) && strings.Contains(goroutine, loop) {
			return true
		}
	}
	return false
}
