//go:build unix

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCopyTreeReportsSkippedFIFOInBothDirections(t *testing.T) {
	app, client, roots, _ := copyRemote(t)
	local := t.TempDir()
	for _, root := range []string{local, roots["two"]} {
		if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var warnings []string
	options := copyOptions{recursive: true, warn: func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}}
	for _, pair := range [][]cpOperand{
		{{path: local}, {remote: true, reference: "one", path: "tree"}},
		{{remote: true, reference: "two", path: "/"}, {path: filepath.Join(t.TempDir(), "download")}},
	} {
		if err := app.copyOperands(t.Context(), client, "project", pair, options, nil); err != nil {
			t.Fatal(err)
		}
	}
	const warning = "skipped fifo: special file or unsupported symbolic link"
	if !slices.Equal(warnings, []string{warning, warning}) {
		t.Fatalf("warning output: %q", warnings)
	}
}

func TestCopyTreeSourceFailureIsNotAConnectionFailure(t *testing.T) {
	app, client, _, _ := copyRemote(t)
	source := t.TempDir()
	// On Unix a link target can contain invalid UTF-8; the archive rejects it.
	if err := os.Symlink("bad\xff", filepath.Join(source, "bad-target")); err != nil {
		t.Skip(err)
	}
	err := app.copyOperands(t.Context(), client, "project", []cpOperand{{path: source}, {remote: true, reference: "one", path: "tree"}}, copyOptions{recursive: true}, nil)
	if err == nil || !strings.Contains(err.Error(), "bad-target") || unreachableServer(err) || strings.Contains(err.Error(), "files/archive") {
		t.Fatalf("source failure reported incorrectly: %v", err)
	}
}
