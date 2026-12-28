package terminal

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
)

// The declaration says what the agent runs on a restore, so only root may
// write it.
func TestRestartDeclarationIsRootsAlone(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getuid() == 0 {
		t.Skip("needs a Linux user that is not root")
	}
	dir := t.TempDir()
	declared, err := LoadRestart(filepath.Join(dir, "absent.json"))
	if err != nil || declared.Reports || declared.Prepare != nil {
		t.Fatalf("no declaration = %+v, %v, want the zero one", declared, err)
	}
	mine := filepath.Join(dir, "restart.json")
	if err := os.WriteFile(mine, []byte(`{"reports":true,"prepare":["/bin/true"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if declared, err := LoadRestart(mine); err == nil {
		t.Fatalf("a file of the run user's was read: %+v", declared)
	}
}

func TestRestoresOnlyWhatReviveWouldRelaunch(t *testing.T) {
	svc := newReviveService(t, config.Harness{ID: "custom", Command: []string{"custom-agent"}}).svc
	primary, err := svc.Create(t.Context(), primaryLaunch, CreateRequest{primary: true})
	if err != nil {
		t.Fatal(err)
	}
	if !svc.Restores(primary, false) || !svc.Restores(primary, true) {
		t.Error("a harness terminal is not restored")
	}
	stopped := primary
	stopped.Stopped = true
	if svc.Restores(stopped, false) {
		t.Error("a stopped terminal is restored")
	}

	// A box of no harness CLI has nothing a restored shell would resume.
	bare := newReviveService(t, config.Harness{ID: "registered-shell"}).svc
	shell, err := bare.Create(t.Context(), primaryLaunch, CreateRequest{primary: true})
	if err != nil {
		t.Fatal(err)
	}
	if bare.Restores(shell, false) {
		t.Error("a shell terminal is taken back")
	}
}
