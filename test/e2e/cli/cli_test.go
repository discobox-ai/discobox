package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	// commandLimit bounds one CLI call, so a hung one cannot block the run.
	commandLimit = 2 * time.Minute
	// waitLimit bounds one wait for a box to change.
	waitLimit = 2 * time.Minute
)

// client is a discobox CLI with a home directory of its own.
type client struct {
	home string
	env  []string
}

func newClient(home string) client {
	return client{home: home, env: []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"DISCOBOX_SERVER=" + suite.server,
		"DISCOBOX_PROJECT=default",
	}}
}

// result is what one CLI call printed and exited with.
type result struct {
	stdout, stderr string
	code           int
}

// call is how a CLI call is made, beside its arguments.
type call struct {
	// makesBox is set by createBox alone, which adds the cleanup tag.
	makesBox bool
	dir      string
	stdin    string
	limit    time.Duration
}

// exec runs the CLI. The error is for a call that did not run to its end.
func (c client) exec(how call, args ...string) (result, error) {
	// Not the test's context, which has ended by the time the cleanup runs.
	ctx, cancel := context.WithTimeout(context.Background(), how.limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, suite.bin, args...) //nolint:gosec // The binary under test, which the caller names.
	cmd.Dir, cmd.Env, cmd.WaitDelay = how.dir, c.env, 5*time.Second
	if how.stdin != "" {
		cmd.Stdin = strings.NewReader(how.stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	res := result{stdout: stdout.String(), stderr: stderr.String(), code: cmd.ProcessState.ExitCode()}
	if ctx.Err() != nil {
		return res, fmt.Errorf("discobox %s: not done after %s", strings.Join(args, " "), how.limit)
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return res, fmt.Errorf("discobox %s: %w", strings.Join(args, " "), err)
	}
	return res, nil
}

// output runs the CLI for the helpers' own polls and cleanup, which a test's
// log does not show. Any exit code but 0 is an error.
func (c client) output(args ...string) (string, error) {
	res, err := c.exec(call{limit: time.Minute}, args...)
	if err == nil && res.code != 0 {
		err = fmt.Errorf("discobox %s: exit code %d: %s", strings.Join(args, " "), res.code, strings.TrimSpace(res.stderr))
	}
	return res.stdout, err
}

// invoke runs one of the test's commands, logs it, and returns what it did,
// whatever its exit code.
func invoke(t *testing.T, how call, args ...string) result {
	t.Helper()
	p := me(t)
	if makesBox(args) && !how.makesBox {
		t.Fatal("make a box with newBox or createBox: the cleanup would not find this one")
	}
	how.limit = min(commandLimit, checkTime(t, p))
	res, err := p.exec(how, args...)
	t.Logf("discobox %q\nexit code: %d\nstdout:\n%s\nstderr:\n%s", args, res.code, indent(res.stdout), indent(res.stderr))
	if err != nil {
		t.Fatal(err)
	}
	const cannotPause = "cannot suspend sandbox: its pool's agent does not support it"
	if args[0] == "pause" && os.Getenv(mustPauseEnv) == "" && strings.Contains(res.stderr, cannotPause) {
		t.Skip("this server's pool cannot pause a box")
	}
	return res
}

// checkTime returns how long the test has left, and fails it when that is
// nothing or the run was interrupted.
func checkTime(t *testing.T, p *person) time.Duration {
	t.Helper()
	if suite.interrupted.Load() {
		t.Fatal("the run was interrupted")
	}
	left := time.Until(p.end)
	if left <= 0 {
		t.Fatalf("the test is out of time: it has %s, or what is left of the run's", testLimit)
	}
	return left
}

// try runs the CLI and returns what it did, whatever its exit code.
func try(t *testing.T, args ...string) result {
	t.Helper()
	return invoke(t, call{}, args...)
}

// makesBox says whether the CLI's arguments may be those of a command that makes
// a box: `discobox run`, one of its aliases, or `discobox admin box create`. The
// word counts anywhere before a `--`, since options can come before the command.
func makesBox(args []string) bool {
	if end := slices.Index(args, "--"); end >= 0 {
		args = args[:end]
	}
	return slices.ContainsFunc(args, func(arg string) bool {
		return slices.Contains([]string{"run", "new", "create", "r", "n"}, arg)
	})
}

// run runs the CLI, which must exit with 0, and returns its stdout.
func run(t *testing.T, args ...string) string {
	t.Helper()
	res := try(t, args...)
	if res.code != 0 {
		t.Fatalf("discobox %q: exit code = %d, want 0", args, res.code)
	}
	return res.stdout
}

// runWithInput is run with input on the command's stdin, which is otherwise
// empty and never a terminal.
func runWithInput(t *testing.T, input string, args ...string) string {
	t.Helper()
	res := invoke(t, call{stdin: input}, args...)
	if res.code != 0 {
		t.Fatalf("discobox %q: exit code = %d, want 0", args, res.code)
	}
	return res.stdout
}

// parseJSON decodes out, a command's whole stdout, into v. A field that v does
// not have is an error, so v is all there may be.
func parseJSON(t *testing.T, out string, v any) {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(out))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		t.Fatalf("stdout = %q, want JSON for %T: %v", out, v, err)
	}
	if decoder.More() {
		t.Fatalf("stdout = %q, want one JSON value", out)
	}
}

func indent(text string) string {
	if text == "" {
		return "    (nothing)"
	}
	return "    " + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n    ")
}

func TestABoxIsMadeOnlyWithTheCleanupTag(t *testing.T) {
	for _, tc := range []struct {
		args string
		want bool
	}{
		{"run -d", true},
		{"-o json run -d", true},
		{"--server http://127.0.0.1 run -d", true},
		{"new -d", true},
		{"admin box create", true},
		{"exec box -- run", false},
		{"ls -q", false},
	} {
		if got := makesBox(strings.Fields(tc.args)); got != tc.want {
			t.Errorf("makesBox(%s) = %v, want %v", tc.args, got, tc.want)
		}
	}
}
