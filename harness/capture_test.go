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
