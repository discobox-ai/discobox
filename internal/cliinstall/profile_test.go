//go:build linux || darwin

package cliinstall

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileRestoresOriginalBytes(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".bashrc")
	const original = "# existing profile without a final newline"
	_, code := profileCode("bash", "/tmp/discobox/bin")
	edit := profileEdit{Path: path, Block: profileStart + code + profileEnd, Separator: true}
	if err := os.WriteFile(path, []byte(original+edit.text()), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := edit.remove(); err != nil {
		t.Fatal(err)
	}
	got, mode, err := readProfile(path)
	if err != nil || got != original || mode != 0o640 {
		t.Fatalf("profile = %q (%o), %v", got, mode, err)
	}

	edited := original + strings.Replace(edit.text(), "export PATH", "export OTHER", 1)
	if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := edit.remove(); err == nil {
		t.Fatal("removal accepted an edited profile block")
	}
	got, _, err = readProfile(path)
	if err != nil || got != edited {
		t.Fatalf("edited profile = %q, %v", got, err)
	}
}

func TestProfilePATHIsIdempotent(t *testing.T) {
	for _, shell := range []string{"sh", "bash", "zsh", "fish"} {
		t.Run(shell, func(t *testing.T) {
			binary, err := exec.LookPath(shell)
			if err != nil {
				t.Skip(err)
			}
			dir := filepath.Join(t.TempDir(), "path with a 'quote'")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			_, code := profileCode(shell, dir)
			printPath := "printf '%s' \"$PATH\"\n"
			if shell == "fish" {
				printPath = "string join : $PATH\n"
			}
			cmd := exec.CommandContext(t.Context(), binary, "-c", code+code+printPath)
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Count(string(out), dir) != 1 || !strings.HasPrefix(string(out), dir+":") {
				t.Fatalf("PATH = %q, %v", out, err)
			}
		})
	}
}
