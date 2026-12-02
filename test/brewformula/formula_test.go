// Package brewformula_test checks what scripts/brew-formula.sh writes for each
// Homebrew channel: the class, the command it installs as, where its assets
// come from, and what its caveats tell the user (ADR 0105 §4, ADR 26-11-18-919).
package brewformula_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeGH stands in for `gh release download`: it writes each asset it is asked
// for as a file whose content is its name, and records the repository and tag
// it was asked for, so the formula's checksums and URLs can be checked without
// the network.
const fakeGH = `#!/bin/sh
set -eu
[ "$1 $2" = "release download" ] || { echo "fake gh: unexpected $*" >&2; exit 2; }
tag=$3; shift 3
while [ $# -gt 0 ]; do
  case $1 in
    --repo) repo=$2; shift 2 ;;
    --pattern) pattern=$2; shift 2 ;;
    --dir) dir=$2; shift 2 ;;
    *) echo "fake gh: unexpected $1" >&2; exit 2 ;;
  esac
done
printf %s "$pattern" > "$dir/$pattern"
echo "$repo $tag $pattern" >> "$GH_LOG"
`

// run runs the script with args, then "formula.rb" as its output, and returns
// the formula it wrote and the downloads it made, or what it printed when it
// failed.
func run(t *testing.T, args ...string) (formula, log, failure string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	script, err := filepath.Abs("../../scripts/brew-formula.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeGH), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "formula.rb")
	logPath := filepath.Join(dir, "gh.log")
	// Always named, so nothing is written into the checkout's build/.
	cmd := exec.CommandContext(t.Context(), script, append(args, out)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GH_LOG="+logPath)
	output, err := cmd.CombinedOutput()
	// No log is no download.
	l, logErr := os.ReadFile(logPath)
	if logErr != nil && !os.IsNotExist(logErr) {
		t.Fatal(logErr)
	}
	if err != nil {
		return "", string(l), err.Error() + ": " + string(output)
	}
	f, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(f), string(l), ""
}

// The fake asset discobox-linux-amd64's checksum: its content is its name.
var linuxAMD64SHA = func() string {
	sum := sha256.Sum256([]byte("discobox-linux-amd64"))
	return hex.EncodeToString(sum[:])
}()

func TestChannels(t *testing.T) {
	const (
		release = "v0.19.7"
		main    = "v0.19.8-main.4210.g0123abc"
	)
	for _, tc := range []struct {
		name    string
		args    []string
		tag     string
		repo    string
		class   string
		command string
		says    []string
		never   []string
	}{
		{
			name: "stable", args: []string{release, "discobox-ai/discobox"}, tag: release,
			repo: "discobox-ai/discobox", class: "Discobox", command: "discobox",
			never: []string{"This is the", "downgrade", "fourteen days"},
		},
		{
			name: "beta", args: []string{"--beta", release, "discobox-ai/discobox"}, tag: release,
			repo: "discobox-ai/discobox", class: "DiscoboxBeta", command: "discobox-beta",
			says:  []string{"This is the beta channel", `bin.install_symlink "discobox-beta" => "discobox-dev"`, "Every channel shares one state directory"},
			never: []string{"downgrade", "fourteen days"},
		},
		{
			name: "edge", args: []string{"--edge", "v0.19.8-rc.1", "discobox-ai/discobox"}, tag: "v0.19.8-rc.1",
			repo: "discobox-ai/discobox", class: "DiscoboxEdge", command: "discobox-edge",
			says:  []string{"This is the edge channel", "-rc builds", "Every channel shares one state directory", "Going back to an older channel is a downgrade"},
			never: []string{"install_symlink", "fourteen days"},
		},
		{
			// An empty repo is none: main reads its own repository.
			name: "main", args: []string{"--main", main, ""}, tag: main,
			repo: "discobox-ai/discobox-main", class: "DiscoboxMain", command: "discobox-main",
			says:  []string{"This is the main channel", "Every channel shares one state directory", "Going back to an older channel is a downgrade", `"brew upgrade discobox-main"`, "deleted after fourteen days"},
			never: []string{"install_symlink"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			formula, log, failure := run(t, tc.args...)
			if failure != "" {
				t.Fatal(failure)
			}
			tag := tc.tag
			for _, want := range []string{
				"class " + tc.class + " < Formula",
				`bin.install Dir["discobox-*"].first => "` + tc.command + `"`,
				`shell_output("#{bin}/` + tc.command + ` --version")`,
				`"` + tc.command + ` admin server stage"`,
				// Every formula's homepage is the project, never the repository
				// main builds are released into, which holds nothing else.
				`homepage "https://github.com/discobox-ai/discobox"`,
				`url "https://github.com/` + tc.repo + `/releases/download/` + tag + `/discobox-linux-amd64"`,
				`version "` + strings.TrimPrefix(tag, "v") + `"`,
				`sha256 "` + linuxAMD64SHA + `"`,
			} {
				if !strings.Contains(formula, want) {
					t.Errorf("formula lacks %s:\n%s", want, formula)
				}
			}
			for _, want := range tc.says {
				if !strings.Contains(strings.Join(strings.Fields(formula), " "), want) {
					t.Errorf("caveats do not say %q:\n%s", want, formula)
				}
			}
			for _, unwanted := range tc.never {
				if strings.Contains(formula, unwanted) {
					t.Errorf("formula says %q:\n%s", unwanted, formula)
				}
			}
			for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
				if !strings.HasPrefix(line, tc.repo+" "+tag+" ") {
					t.Errorf("downloaded %q, want from %s %s", line, tc.repo, tag)
				}
			}
		})
	}
}

// A main build reaches only the main formula, and the main formula takes
// nothing else, before anything is downloaded.
func TestChannelRefusesTheOtherKindOfTag(t *testing.T) {
	for _, args := range [][]string{
		{"--main", "v0.19.7", "discobox-ai/discobox-main"},
		{"--edge", "v0.19.8-main.4210.g0123abc", "discobox-ai/discobox"},
		{"v0.19.8-main.4210.g0123abc", "discobox-ai/discobox"},
	} {
		_, log, failure := run(t, args...)
		if failure == "" {
			t.Errorf("%v: wrote a formula", args)
			continue
		}
		if !strings.Contains(failure, "main build") || log != "" {
			t.Errorf("%v: downloaded %q, said %s", args, log, failure)
		}
	}
}
