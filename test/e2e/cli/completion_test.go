package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompletion(t *testing.T) {
	t.Parallel()
	t.Run("Generating a completion script prints one for the shell that is named", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct{ shell, start string }{
			{"bash", "# bash completion V2 for discobox "},
			{"zsh", "#compdef discobox\n"},
			{"fish", "# fish completion for discobox "},
			{"powershell", "# powershell completion for discobox "},
		} {
			res := try(t, "completion", tc.shell)
			if res.code != 0 {
				t.Fatalf("%s: exit code = %d, want 0", tc.shell, res.code)
			}
			if !strings.HasPrefix(res.stdout, tc.start) {
				line, _, _ := strings.Cut(res.stdout, "\n")
				t.Fatalf("%s: the script's first line = %q, want it to start %q", tc.shell, line, tc.start)
			}
			if res.stderr != "" {
				t.Fatalf("%s: stderr = %q, want nothing", tc.shell, res.stderr)
			}
		}
	})

	t.Run("Generating a script for bash or zsh gives one that the shell can parse", func(t *testing.T) {
		t.Parallel()
		for _, shell := range []string{"bash", "zsh"} {
			script := filepath.Join(t.TempDir(), "completion")
			if err := os.WriteFile(script, []byte(run(t, "completion", shell)), 0o600); err != nil {
				t.Fatal(err)
			}
			path, err := exec.LookPath(shell)
			if err != nil {
				t.Logf("%s is not installed here, so its script is not parsed", shell)
				continue
			}
			if out, err := exec.CommandContext(t.Context(), path, "-n", script).CombinedOutput(); err != nil {
				t.Fatalf("%s -n on the script: %v, output = %q, want it accepted", shell, err, out)
			}
		}
	})

	t.Run("Generating a script for no shell, an unknown one, or two of them is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "completion"), "accepts 1 arg(s), received 0\n")
		checkRefused(t, try(t, "completion", "tcsh"), "invalid argument \"tcsh\" for \"discobox completion\"\n")
		checkRefused(t, try(t, "completion", "bash", "zsh"), "accepts 1 arg(s), received 2\n")
	})
}
