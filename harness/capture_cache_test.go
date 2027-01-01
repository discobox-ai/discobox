package harness_test

import (
	"os/exec"
	"testing"

	"github.com/discobox-ai/discobox/pkg/testcachetest"
)

func TestNodeScriptsAreInputsOfTheTestCache(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node is required for the tests under check")
	}
	testcachetest.RequireInput(t, "TestCaptureRuntime", "capture/runtime.test.cjs", "capture/runtime.cjs")
	testcachetest.RequireInput(t, "TestSignInWriters", "capture/signin.test.cjs", "capture/runtime.cjs", "omp/omp-credentials.cjs")
}
