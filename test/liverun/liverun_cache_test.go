package liverun_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

// Go reruns a cached test when a file the test process opened or checked has
// changed. It does not see the files that bash opens. The go command learns
// which files the process used from the log that -test.testlogfile names.
func TestLiveRunScriptIsAnInputOfTheTestCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script is bash")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "testlog")
	out, err := exec.CommandContext(t.Context(), self, "-test.run=^TestRequiredFlags$", "-test.testlogfile="+log).CombinedOutput() //nolint:gosec // G204: this test binary
	if err != nil {
		t.Fatalf("TestRequiredFlags: %v\n%s", err, out)
	}
	used, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^(open|stat) .*scripts/live-run\.sh$`).Match(used) {
		t.Errorf("the test process never opened scripts/live-run.sh, so an edit to it leaves a cached pass; it used:\n%s", used)
	}
}
