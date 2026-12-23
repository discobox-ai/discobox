package harness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// Go reruns a cached test when a file the test process opened or checked has
// changed. It does not see the files that node opens. The go command learns
// which files the process used from the log that -test.testlogfile names.
func TestNodeScriptsAreInputsOfTheTestCache(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node is required for the tests under check")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for test, files := range map[string][]string{
		"TestCaptureRuntime": {"capture/runtime.test.cjs", "capture/runtime.cjs"},
		"TestSignInWriters":  {"capture/signin.test.cjs", "capture/runtime.cjs", "omp/omp-credentials.cjs"},
	} {
		log := filepath.Join(t.TempDir(), "testlog")
		out, err := exec.CommandContext(t.Context(), self, "-test.run=^"+test+"$", "-test.testlogfile="+log).CombinedOutput() //nolint:gosec // G204: this test binary
		if err != nil {
			t.Fatalf("%s: %v\n%s", test, err, out)
		}
		used, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		// The log holds Windows paths with backslashes.
		opened := filepath.ToSlash(string(used))
		for _, file := range files {
			if !regexp.MustCompile(`(?m)^(open|stat) (.*/)?` + regexp.QuoteMeta(file) + `$`).MatchString(opened) {
				t.Errorf("%s never opened %s, so an edit to it can leave a cached pass", test, file)
			}
		}
	}
}
