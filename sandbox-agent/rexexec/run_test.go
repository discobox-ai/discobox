package rexexec

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
	"github.com/discobox-ai/x/shorttmp"
)

// Output that never pauses is still compared, once its burst has run for
// compareSpacing, rather than put off for as long as it keeps coming: the
// shim compares at least that often, and a screen-change time frozen under a
// build's output reads the terminal as idle.
//
// The output pauses once, early, as a late sleep on a loaded runner does
// (Windows CI): the comparison that pause starts must not leave the rest of
// the burst uncompared. So the test holds the property itself, that no
// output goes uncompared for much longer than compareSpacing, and not the
// time a particular comparison falls at.
func TestABurstThatDoesNotPauseIsCompared(t *testing.T) {
	run := &Run{
		rt:       New(Config{}),
		activity: make(chan struct{}),
		exited:   make(chan struct{}),
		closed:   make(chan struct{}),
	}
	defer run.close()
	// What a comparison due at compareSpacing may still take to run: the
	// screenBurstGap it waits, a timer fired late, and this loop's own sleep.
	const slack = 500 * time.Millisecond
	start := time.Now()
	paused := false
	for time.Since(start) < 2*compareSpacing+slack {
		now := time.Now()
		run.noteOutput(now)
		// The runtime has no session, so a comparison reads nothing; that it
		// ran is the burst having started again since, or no burst at all
		// when it ran after this output.
		run.mu.Lock()
		burstAt := run.burstAt
		run.mu.Unlock()
		if burstAt.IsZero() {
			burstAt = now
		}
		if age := now.Sub(burstAt); age > compareSpacing+slack {
			t.Fatalf("output every %v for %v went uncompared for %v (burst began %v in)", screenBurstGap/2, now.Sub(start), age, burstAt.Sub(start))
		}
		if !paused && now.Sub(start) > compareSpacing*3/4 {
			paused = true
			time.Sleep(2 * screenBurstGap)
		}
		time.Sleep(screenBurstGap / 2)
	}
}

// A retired run's ended screen reports what the agent held of it, its
// input time above all, which a wait counting from the last input counts
// from; a run the agent holds nothing of is refused rather than read without
// it.
func TestARetiredRunKeepsWhatItsEndedScreenReports(t *testing.T) {
	r := New(Config{})
	ref := RunRef{Unit: "exec-1", Block: "b1", Socket: filepath.Join(shorttmp.Dir(t), "none.sock"), PID: 1}
	run, err := r.run(ref)
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Now().UTC()
	run.mu.Lock()
	run.title, run.sentAt = "harness", sent
	run.mu.Unlock()
	r.CloseBlock(ref.Unit, "", 0)
	r.mu.Lock()
	kept := r.retired[ref.Unit]
	r.mu.Unlock()
	if !kept.known || kept.title != "harness" || !kept.sentAt.Equal(sent) {
		t.Fatalf("kept %+v", kept)
	}
	// Known, so the read goes on to rex, which is not up here.
	if _, err := r.EndedScreen(context.Background(), ref, 0); !errors.Is(err, ErrNotUp) {
		t.Fatalf("ended screen of a known run: %v", err)
	}
	r.CloseBlock("exec-2", "", 0)
	if _, err := r.EndedScreen(context.Background(), RunRef{Unit: "exec-2", Block: "b2"}, 0); !errors.Is(err, ErrEnded) {
		t.Fatalf("ended screen of a run the agent held nothing of: %v", err)
	}
}

// A wait in flight when its run is retired ends on the program's exit, as
// one on a shim does when the shim goes: the launcher's watch stream broke
// without its last line, and the observation of the ended record retired
// the run before the watch dialed again.
func TestAWaitOnARetiredRunEndsOnItsExit(t *testing.T) {
	socket := filepath.Join(shorttmp.Dir(t), "watch.sock")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	// The launcher's stream: it hangs up without saying the program exited.
	dialed := make(chan struct{}, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
			dialed <- struct{}{}
		}
	}()
	r := New(Config{})
	ref := RunRef{Unit: "exec-1", Block: "b1", Socket: socket, PID: 1}
	answered := make(chan shimruntime.AwaitResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, _, err := r.Await(ctx, ref, shimruntime.Await{Quiet: 20 * time.Second})
		if err != nil {
			t.Error(err)
		}
		answered <- result
	}()
	<-dialed
	r.CloseBlock(ref.Unit, "", 0)
	select {
	case result := <-answered:
		if result.Reason != shimruntime.WaitExit {
			t.Fatalf("the wait answered %q, want %q", result.Reason, shimruntime.WaitExit)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end when its run was retired")
	}
}
