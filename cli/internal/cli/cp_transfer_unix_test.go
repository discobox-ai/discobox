//go:build unix

package cli

import (
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"testing"
)

func TestCopyTreeReportsSkippedSocketInBothDirections(t *testing.T) {
	app, client, roots, _ := copyRemote(t)
	local := t.TempDir()
	for _, root := range []string{local, roots["two"]} {
		socket, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(root, "sock"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = socket.Close() })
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
	const warning = "skipped sock: special file or unsupported symbolic link"
	if !slices.Equal(warnings, []string{warning, warning}) {
		t.Fatalf("warning output: %q", warnings)
	}
}
