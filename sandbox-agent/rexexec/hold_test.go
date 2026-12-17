//go:build linux

package rexexec

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// claimRuns is Runs as the block close reads it.
type claimRuns struct {
	Runs
	claimed bool
}

func (c claimRuns) Claimed(string) bool { return c.claimed }

// A run's block lingers after it ends and is closed then, unless a later run
// of the exec holds it by that time, as one a restore took back does, or a
// restore is still deciding (ADR 26-12-12-338 §3).
func TestALingeringBlockIsClosedOnlyWhenNothingHoldsIt(t *testing.T) {
	const linger = 20 * time.Millisecond
	for _, tc := range []struct {
		name            string
		claimed, held   bool
		closedByTheTime bool
	}{
		{name: "unclaimed", closedByTheTime: true},
		{name: "held by a later run", claimed: true},
		{name: "a restore is deciding", held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu     sync.Mutex
				closed bool
			)
			r := New(Config{Runs: claimRuns{claimed: tc.claimed}})
			r.current = &session{ctl: fakeControl(t, 0, func(method string) {
				mu.Lock()
				defer mu.Unlock()
				closed = closed || strings.HasSuffix(method, "close")
			}), id: "session-1"}
			if tc.held {
				r.hold()
			} else {
				r.release()
			}
			r.CloseBlock("discobox-exec-ex_1.scope", "block-1", linger)
			time.Sleep(10 * linger)
			mu.Lock()
			defer mu.Unlock()
			if closed != tc.closedByTheTime {
				t.Fatalf("closed = %v, want %v", closed, tc.closedByTheTime)
			}
		})
	}
}
