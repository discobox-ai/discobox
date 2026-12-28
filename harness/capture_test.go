package harness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// readNodeInputs opens the files the node tests load. Go reuses a cached pass
// until a file the test process opened or checked changes, and it does not see
// the files that node opens.
func readNodeInputs(t *testing.T) {
	t.Helper()
	for _, pattern := range []string{"capture/*.cjs", "*/*.cjs", "*/image.json"} {
		paths, err := filepath.Glob(pattern)
		if err != nil || len(paths) == 0 {
			t.Fatalf("%s: %v, %d files", pattern, err, len(paths))
		}
		for _, path := range paths {
			if _, err := os.ReadFile(path); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCaptureRuntime(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for the bundled harness capture commands")
	}
	readNodeInputs(t)
	cmd := exec.CommandContext(t.Context(), node, "--test", "capture/runtime.test.cjs")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("capture behavior: %v\n%s", err, output)
	}
}

// The launchers' sign-in writers (ADR 26-12-15-359 §3).
func TestSignInWriters(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for the launchers' sign-in writers")
	}
	readNodeInputs(t)
	cmd := exec.CommandContext(t.Context(), node, "--test", "capture/signin.test.cjs")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sign-in writers: %v\n%s", err, output)
	}
}
