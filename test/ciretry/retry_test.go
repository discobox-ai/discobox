// Package ciretry_test checks which failures CI retries: those
// .github/actions/task runs a target again for, running the step's own script
// with go stubbed, and those scripts/ci-rerun.sh re-runs jobs for, with gh
// stubbed.
package ciretry_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestTaskActionRetriesDroppedModuleDownloads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "task", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Runs struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	script := action.Runs.Steps[len(action.Runs.Steps)-1].Run

	const mod = "github.com/discobox-ai/envelope@v0.0.0-20261102232903-985c222e7477"
	const url = "https://proxy.golang.org/github.com/discobox-ai/envelope/@v/v0.0.0-20261102232903-985c222e7477.mod"
	for _, tc := range []struct {
		name  string
		line  string
		retry bool
	}{
		{"http2 stream error", `github.com/go-task/task/v3/cmd/task: ` + mod + `: read "` + url + `": stream error: stream ID 295; INTERNAL_ERROR; received from peer`, true},
		{"dial timeout", mod + `: Get "` + url + `": dial tcp 192.0.2.1:443: i/o timeout`, true},
		{"refused stream", mod + `: read "` + url + `": stream error: stream ID 7; REFUSED_STREAM; received from peer`, true},
		{"connection reset", mod + `: Get "` + url + `": read tcp 10.0.0.2:51234->192.0.2.1:443: read: connection reset by peer`, true},
		{"proxy 502", mod + `: reading ` + url + `: 502 Bad Gateway`, true},
		{"proxy 504", mod + `: reading ` + url + `: 504 Gateway Timeout`, true},
		{"missing version", mod + `: reading ` + url + `: 404 Not Found`, false},
		{"proxy 500", mod + `: reading ` + url + `: 500 Internal Server Error`, false},
		{"other stream error code", mod + `: read "` + url + `": stream error: stream ID 3; PROTOCOL_ERROR; received from peer`, false},
		{"stream error outside a module fetch", `server_test.go:12: stream error: stream ID 1; INTERNAL_ERROR; received from peer`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// go fails its first run with the line and passes the next.
			stub := "#!/bin/sh\n[ -e " + dir + "/ran ] && exit 0\n: >" + dir + "/ran\ncat " + dir + "/line\nexit 1\n"
			if err := os.WriteFile(filepath.Join(dir, "go"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "line"), []byte(tc.line+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"RUNNER_OS=macOS",
				"DISCOBOX_CI_TASK_TARGET=release:images",
				"TMPDIR="+dir,
			)
			out, err := cmd.CombinedOutput()
			if retried := strings.Contains(string(out), "::warning title=Retrying"); retried != tc.retry || (err == nil) != tc.retry {
				t.Errorf("retried = %v, err = %v; want retried = %v\n%s", retried, err, tc.retry, out)
			}
		})
	}
}
