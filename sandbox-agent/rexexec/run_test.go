package rexexec

import (
	"testing"
	"time"
)

// Output that never pauses is still compared, once its burst has run for
// compareSpacing, rather than put off for as long as it keeps coming: the
// shim compares at least that often, and a screen-change time frozen under a
// build's output reads the terminal as idle.
func TestABurstThatDoesNotPauseIsCompared(t *testing.T) {
	run := &Run{
		rt:       New(Config{}),
		activity: make(chan struct{}),
		exited:   make(chan struct{}),
		closed:   make(chan struct{}),
	}
	defer run.close()
	start := time.Now()
	for time.Since(start) < compareSpacing+500*time.Millisecond {
		run.noteOutput(time.Now())
		time.Sleep(screenBurstGap / 2)
	}
	// The runtime has no session, so the comparison reads nothing; that it
	// ran is the burst having started again since.
	run.mu.Lock()
	burstAt := run.burstAt
	run.mu.Unlock()
	if burstAt.Before(start.Add(compareSpacing)) {
		t.Fatalf("no comparison in %v of output every %v: the burst began %v in", time.Since(start), screenBurstGap/2, burstAt.Sub(start))
	}
}
