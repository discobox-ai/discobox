package rexexec

import (
	"testing"
	"time"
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
