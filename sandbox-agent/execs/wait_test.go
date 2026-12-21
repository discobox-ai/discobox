package execs

import (
	"testing"
	"time"
)

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	waitUntilSaying(t, what, done, func() string { return "" })
}

func waitUntilSaying(t *testing.T, what string, done func() bool, state func() string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; %s", what, state())
		}
		time.Sleep(25 * time.Millisecond)
	}
}
