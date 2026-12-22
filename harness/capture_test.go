package harness_test

import (
	"os/exec"
	"testing"
)

func TestCaptureRuntime(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for the bundled harness capture commands")
	}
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
	cmd := exec.CommandContext(t.Context(), node, "--test", "capture/signin.test.cjs")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sign-in writers: %v\n%s", err, output)
	}
}
