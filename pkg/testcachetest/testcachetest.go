// Package testcachetest checks which files a test gives Go's test cache.
//
// Go runs a cached test again when a file that the test process opened or
// checked has changed. It does not see the files that a shell or another
// program opens for the test, and it ignores files outside the test's own
// module. A test that passes a script to another program must therefore read the
// script itself, or an edit to the script leaves a cached pass.
package testcachetest

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// RequireInput runs the calling package's test named test in a new process, and
// fails t unless that process opened or checked each of files. A file is the
// end of a slash-separated path. Each file must be in the calling package's
// module. The check does not detect a file outside it, which Go ignores.
func RequireInput(t *testing.T, test string, files ...string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The go command learns which files a test used from the log that
	// -test.testlogfile names.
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
			t.Errorf("%s never opened %s, so an edit to it leaves a cached pass; it used:\n%s", test, file, opened)
		}
	}
}
