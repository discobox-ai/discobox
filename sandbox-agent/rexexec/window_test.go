//go:build linux

package rexexec

import (
	"context"
	"testing"
	"time"
)

// Only the shell rex restored as a block's program is taken back, once, while
// the window is open (ADR 26-12-12-338 §3).
func TestOnlyAnExpectedShellClaimsItsTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	expected := []Expected{{ExecID: "ex_1", BlockID: "block-1", PID: 100}}

	r := New(Config{})
	r.release()
	if _, _, err := r.claimTakeover(ctx, "ex_1", 100); err == nil {
		t.Fatal("a shell was claimed while nothing is restored")
	}

	// A shell can call before the list is in.
	r.hold()
	claimed := make(chan error, 1)
	go func() {
		_, _, err := r.claimTakeover(ctx, "ex_1", 100)
		claimed <- err
	}()
	r.openWindow(&session{}, expected)
	if err := <-claimed; err != nil {
		t.Fatalf("the expected shell: %v", err)
	}
	for _, tc := range []struct {
		name, exec string
		pid        int
	}{
		{"a second call", "ex_1", 100},
		{"another process", "ex_1", 101},
		{"another exec", "ex_2", 100},
	} {
		if _, _, err := r.claimTakeover(ctx, tc.exec, tc.pid); err == nil {
			t.Errorf("%s was claimed", tc.name)
		}
	}

	window := r.openWindow(&session{}, expected)
	window.shut = true
	if _, _, err := r.claimTakeover(ctx, "ex_1", 100); err == nil {
		t.Error("a shell was claimed after the window shut")
	}
}
