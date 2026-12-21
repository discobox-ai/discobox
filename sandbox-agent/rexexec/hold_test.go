//go:build linux

package rexexec

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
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

// A box that did not ask for rex never holds a terminal and never places a
// run on rex: the feature is off by default, and a box with it off behaves as
// it did before restore existed.
func TestABoxWithRexOffHoldsNothing(t *testing.T) {
	r := New(Config{
		Unit:    &deadUnit{},
		Feature: func() (provisionspec.State, bool) { return provisionspec.StateOff, true },
	})
	if r.holding() {
		t.Fatal("a box with rex off holds its terminals")
	}
	if r.Accepts(context.Background(), 1000, 1000, nil) {
		t.Fatal("a box with rex off places a run on rex")
	}
	done := make(chan struct{})
	go func() { r.Run(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return for a box with rex off")
	}
	if err := r.AwaitRelease(context.Background()); err != nil {
		t.Fatalf("a terminal waits on a box with rex off: %v", err)
	}
}
