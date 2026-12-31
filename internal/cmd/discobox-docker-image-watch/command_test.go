package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDockerCommandsHaveDeadlines(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on PATH")
	}
	oldProbe, oldBuild := *dockerCommandTimeout, *buildCommandTimeout
	*dockerCommandTimeout, *buildCommandTimeout = 50*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { *dockerCommandTimeout, *buildCommandTimeout = oldProbe, oldBuild })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexec sleep 60\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, args := range [][]string{{"image", "ls"}, {"info"}, {"context", "show"}, {"tag", "a", "b"}, {"build", "."}, {"buildx", "build", "."}, {"buildx", "prune"}} {
		t.Run(strings.Join(args, "-"), func(t *testing.T) {
			for _, output := range []bool{false, true} {
				start := time.Now()
				var err error
				if output {
					_, err = commandOutput(t.Context(), dir, "docker", args...)
				} else {
					err = runCommand(t.Context(), dir, "docker", args...)
				}
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "docker "+strings.Join(args, " ")) || !strings.Contains(err.Error(), "deadline") {
					t.Fatalf("command failure = %v", err)
				}
				if time.Since(start) > 3*time.Second {
					t.Fatalf("command did not stop promptly: %v", time.Since(start))
				}
			}
		})
	}
}

// Docker runs buildx as a child rather than execing it. Killing only the CLI
// would let that exporter overwrite the next attempt's partial layout.
func TestDeadlineStopsDescendantExporter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on PATH")
	}
	old := *buildCommandTimeout
	*buildCommandTimeout = 100 * time.Millisecond
	t.Cleanup(func() { *buildCommandTimeout = old })
	for _, output := range []bool{false, true} {
		dir := t.TempDir()
		script := "#!/bin/sh\n(sleep 0.4; echo stale > escaped) &\nwait\n"
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		var err error
		if output {
			_, err = commandOutput(t.Context(), dir, "docker", "build", ".")
		} else {
			err = runCommand(t.Context(), dir, "docker", "build", ".")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("command error = %v", err)
		}
		// Let a surviving exporter reach its write, without keeping a test child
		// alive indefinitely when this regression is reproduced.
		timer := time.NewTimer(500 * time.Millisecond)
		<-timer.C
		if _, err := os.Stat(filepath.Join(dir, "escaped")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("descendant exporter survived deadline: %v", err)
		}
	}
}

// A slow mirror makes the base image's apt stage outlast the build budget
// while it is still fetching. A build that keeps reporting progress must be
// let finish; only one that goes quiet is stalled.
func TestProgressingBuildOutlastsBuildDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on PATH")
	}
	// The idle deadline is forty times the gap between progress lines, so only
	// a scheduler stall of nearly two seconds on a loaded machine could cut the
	// build off; the build still runs past the deadline measured from its start.
	old := *buildCommandTimeout
	*buildCommandTimeout = 2 * time.Second
	t.Cleanup(func() { *buildCommandTimeout = old })
	dir := t.TempDir()
	// At least 2.5s of build, one progress line every 50ms.
	script := "#!/bin/sh\ni=0\nwhile [ $i -lt 50 ]; do echo \"#7 fetched $i\"; i=$((i+1)); sleep 0.05; done\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	if err := runCommand(t.Context(), dir, "docker", "buildx", "build", "."); err != nil {
		t.Fatalf("progressing build was cut off: %v", err)
	}
	if elapsed := time.Since(start); elapsed <= *buildCommandTimeout {
		t.Fatalf("build took %v, not past its %v deadline", elapsed, *buildCommandTimeout)
	}
}

// Only builds earn more time by printing: a probe that keeps writing is still
// stopped at its total deadline.
func TestChattyProbeKeepsTotalDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on PATH")
	}
	old := *dockerCommandTimeout
	*dockerCommandTimeout = 300 * time.Millisecond
	t.Cleanup(func() { *dockerCommandTimeout = old })
	dir := t.TempDir()
	script := "#!/bin/sh\nwhile :; do echo line; sleep 0.05; done\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	if _, err := commandOutput(t.Context(), dir, "docker", "image", "ls"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command error = %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("probe did not stop promptly: %v", time.Since(start))
	}
}

// Choosing the bundle builder only reads Docker's state, so a wedged daemon
// fails the watcher's start at the probe deadline, though go runs the choice.
func TestLocalBundleBuilderChoiceIsAProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on PATH")
	}
	oldProbe, oldBuild := *dockerCommandTimeout, *buildCommandTimeout
	*dockerCommandTimeout, *buildCommandTimeout = 100*time.Millisecond, time.Minute
	t.Cleanup(func() { *dockerCommandTimeout, *buildCommandTimeout = oldProbe, oldBuild })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\nexec sleep 60\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	_, err := localBundleBuilder(t.Context(), dir)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "past its") {
		t.Fatalf("choice failure = %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("choice did not stop at the probe deadline: %v", time.Since(start))
	}
}

// The builder the Taskfile chose is the one prepared and the one returned.
func TestLocalBundleBuilderPreparesTheChosenBuilder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on PATH")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"$*\" >> calls\ncase \"$*\" in *buildx:local-builder) echo chosen ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	builder, err := localBundleBuilder(t.Context(), dir)
	if err != nil || builder != "chosen" {
		t.Fatalf("localBundleBuilder = %q, %v", builder, err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	want := "tool task --silent buildx:local-builder\ntool task buildx:builder BUILDX_BUILDER=chosen\n"
	if string(calls) != want {
		t.Fatalf("go calls = %q, want %q", calls, want)
	}
}
