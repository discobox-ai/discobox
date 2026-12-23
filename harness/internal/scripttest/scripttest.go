// Package scripttest is for the tests of a harness/<id> package that hand a
// script to `sh` or `node`. Go's test cache sees only the files the test
// process itself opens, so what a child process loads has to be read by the
// test as well, or a cached pass outlives an edit to it.
package scripttest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// ReadSources reads every file of the harness package under test and of the
// capture scripts the harnesses share, harness/capture. It reads them all
// rather than a list of the ones a script loads, which a new require or
// import would leave behind. It also reads the repository's package.json,
// whose "type" is how node loads a .js file with no nearer one.
func ReadSources(t testing.TB) {
	t.Helper()
	for _, dir := range []string{".", filepath.Join("..", "capture")} {
		files := os.DirFS(dir)
		err := fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			_, err = fs.ReadFile(files, path)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A test that runs from a copy of the package has none above it.
	if _, err := os.ReadFile(filepath.Join("..", "..", "package.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}
