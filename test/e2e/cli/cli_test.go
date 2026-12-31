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
	"sync"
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
	cmd := c.command(ctx, how.dir, args...)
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

// command is the CLI with args, not started yet. It is killed when ctx ends.
func (c client) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, suite.bin, args...) //nolint:gosec // The binary under test, which the caller names.
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, c.env, 5*time.Second
	return cmd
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
	if !how.makesBox {
		refuseBox(t, args)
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

// tryIn is try from the directory dir, for a command that is given relative
// paths.
func tryIn(t *testing.T, dir string, args ...string) result {
	t.Helper()
	return invoke(t, call{dir: dir}, args...)
}

// checkRefused checks a command that failed with 1 and printed only stderr.
func checkRefused(t *testing.T, res result, stderr string) {
	t.Helper()
	if res.code != 1 {
		t.Fatalf("exit code = %d, want 1", res.code)
	}
	if res.stdout != "" {
		t.Fatalf("stdout = %q, want nothing", res.stdout)
	}
	if res.stderr != stderr {
		t.Fatalf("stderr = %q, want %q", res.stderr, stderr)
	}
}

// checkRefusedStart is checkRefused for a command whose stderr goes on after
// start.
func checkRefusedStart(t *testing.T, res result, start string) {
	t.Helper()
	if !strings.HasPrefix(res.stderr, start) {
		t.Fatalf("stderr = %q, want it to start %q", res.stderr, start)
	}
	checkRefused(t, res, res.stderr)
}

// refuseBox fails a test that makes a box without the cleanup's tag.
func refuseBox(t *testing.T, args []string) {
	t.Helper()
	if makesBox(args) {
		t.Fatal("make a box with newBox or createBox: the cleanup would not find this one")
	}
}

// makesBox says whether the CLI's arguments may be those of a command that makes
// a box: `discobox run`, one of its aliases, or `discobox admin box create`. The
// word counts anywhere before a `--`, since options can come before the command.
// `admin terminal create` makes a terminal in a box that is there, and `secret
// create` makes a secret.
func makesBox(args []string) bool {
	if end := slices.Index(args, "--"); end >= 0 {
		args = args[:end]
	}
	for i, arg := range args {
		if arg == "create" && i >= 2 && args[i-2] == "admin" && args[i-1] == "terminal" {
			continue
		}
		if arg == "create" && i >= 1 && args[i-1] == "secret" {
			continue
		}
		if slices.Contains([]string{"run", "new", "create", "r", "n"}, arg) {
			return true
		}
	}
	return false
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

// stream is a CLI command that runs until it is interrupted, such as `discobox
// events`.
type stream struct {
	args           []string
	cmd            *exec.Cmd
	stdout, stderr lockedBuffer
	// done is closed once the command has ended, with err.
	done chan struct{}
	err  error
}

// lockedBuffer is written by a running command while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// follow starts the CLI in the background. The test's end stops it, before the
// test's boxes are deleted, and logs what it printed.
func follow(t *testing.T, args ...string) *stream {
	t.Helper()
	p := me(t)
	refuseBox(t, args)
	checkTime(t, p)
	ctx, kill := context.WithCancel(context.Background())
	s := &stream{args: args, cmd: p.command(ctx, "", args...), done: make(chan struct{})}
	s.cmd.Stdout, s.cmd.Stderr = &s.stdout, &s.stderr
	if err := s.cmd.Start(); err != nil {
		kill()
		t.Fatalf("discobox %q: %v", args, err)
	}
	go func() {
		s.err = s.cmd.Wait()
		close(s.done)
	}()
	t.Cleanup(func() {
		kill()
		<-s.done
		t.Logf("discobox %q, in the background\nstdout:\n%s\nstderr:\n%s", args, indent(s.stdout.String()), indent(s.stderr.String()))
	})
	return s
}

// lines are the whole lines the command has printed so far.
func (s *stream) lines() []string {
	lines := strings.Split(s.stdout.String(), "\n")
	return lines[:len(lines)-1]
}

// running fails the test if the command has ended.
func (s *stream) running(t *testing.T) {
	t.Helper()
	select {
	case <-s.done:
		t.Fatalf("discobox %q ended by itself: %v, stderr = %q", s.args, s.err, s.stderr.String())
	default:
	}
}

// waitLine waits until a line the command printed after its first skip lines
// matches, and returns how many lines there are up to and with it. want says
// what the line is, for the failure.
func (s *stream) waitLine(t *testing.T, skip int, want string, matches func(line string) bool) int {
	t.Helper()
	for end := time.Now().Add(waitLimit); ; time.Sleep(200 * time.Millisecond) {
		checkTime(t, me(t))
		lines := s.lines()
		for i := skip; i < len(lines); i++ {
			if matches(lines[i]) {
				return i + 1
			}
		}
		s.running(t)
		if time.Now().After(end) {
			t.Fatalf("discobox %q printed after line %d in %s:\n%s\nwant %s", s.args, skip, waitLimit, indent(strings.Join(lines[min(skip, len(lines)):], "\n")), want)
		}
	}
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
		{"admin terminal create box", false},
		{"admin terminal create box run", true},
		{"secret create --name name", false},
		{"-o json secret create", false},
		{"secret create run", true},
		{"exec box -- run", false},
		{"ls -q", false},
	} {
		if got := makesBox(strings.Fields(tc.args)); got != tc.want {
			t.Errorf("makesBox(%s) = %v, want %v", tc.args, got, tc.want)
		}
	}
}
