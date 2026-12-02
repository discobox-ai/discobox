package main

import (
	"os"
	"runtime/debug"
	"testing"
)

// The shim sets its own GC percent and soft memory limit, and a GOGC or
// GOMEMLIMIT the operator set wins over each.
func TestTuneShimGC(t *testing.T) {
	priorGC := debug.SetGCPercent(100)
	debug.SetGCPercent(priorGC)
	priorLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		debug.SetGCPercent(priorGC)
		debug.SetMemoryLimit(priorLimit)
	})
	unset := func(name string) {
		value, had := os.LookupEnv(name)
		_ = os.Unsetenv(name)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(name, value)
			}
		})
	}
	reset := func() {
		debug.SetGCPercent(100)
		debug.SetMemoryLimit(priorLimit)
	}
	read := func() (int, int64) {
		gc := debug.SetGCPercent(100)
		debug.SetGCPercent(gc)
		return gc, debug.SetMemoryLimit(-1)
	}

	unset("GOGC")
	unset("GOMEMLIMIT")
	reset()
	tuneShimGC()
	if gc, limit := read(); gc != shimGCPercent || limit != shimMemoryLimit {
		t.Fatalf("GOGC %d, limit %d; want %d, %d", gc, limit, shimGCPercent, shimMemoryLimit)
	}

	t.Setenv("GOGC", "200")
	t.Setenv("GOMEMLIMIT", "1GiB")
	reset()
	tuneShimGC()
	if gc, limit := read(); gc != 100 || limit != priorLimit {
		t.Fatalf("GOGC %d, limit %d with both set in the environment; want them left at 100, %d", gc, limit, priorLimit)
	}
}
