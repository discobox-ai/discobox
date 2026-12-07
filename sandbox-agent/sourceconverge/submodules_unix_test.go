//go:build unix

package sourceconverge

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDeliveredSubmodulesUnderSymlinkedTempDir(t *testing.T) {
	alias := filepath.Join(t.TempDir(), "tmp")
	realDir := filepath.Join(t.TempDir(), "physical", "tmp")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, alias); err != nil {
		t.Fatal(err)
	}
	// macOS exposes its temporary directory through /var, a symlink.
	t.Setenv("TMPDIR", alias)
	t.Run("nested submodules", TestDeliveredSubmodulesAreCheckedOutAndTheRestNamed)
}

// A FIFO or a link the box plants where the report goes is not read: opening
// a FIFO would block the status poll until something wrote it, and a link
// would have the agent read wherever it points.
func TestASubmoduleReportThatIsAFIFOIsNotRead(t *testing.T) {
	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(target, ".git", submoduleReportFile), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan []UninitializedSubmodule, 1)
	go func() { done <- UninitializedSubmodules(target) }()
	select {
	case got := <-done:
		if got != nil {
			t.Fatalf("uninitialized = %+v, want none", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading the report blocked on a FIFO")
	}
}

func TestASubmoduleReportThatIsALinkIsNotRead(t *testing.T) {
	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(elsewhere, []byte(`[{"path":"lib","reason":"failed"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(target, ".git", submoduleReportFile)); err != nil {
		t.Fatal(err)
	}
	if got := UninitializedSubmodules(target); got != nil {
		t.Fatalf("uninitialized = %+v, want none: the link was followed", got)
	}
}
