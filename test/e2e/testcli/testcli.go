// Package testcli runs a discobox CLI for the end-to-end tests: test/e2e/cli
// and test/e2e/upgrade. test/e2e/README.md describes both.
package testcli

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
	"time"
	"unicode"
)

// PurgePending is in the error of a purge that the server could not finish at
// once. The server goes on with it in the background, so the box is deleted
// later.
const PurgePending = "it will be retried in the background"

// Client is a discobox CLI with a home directory of its own.
type Client struct {
	bin, home string
	env       []string
}

// New is a client that runs the discobox binary bin against server. It gets the
// variables in env too, but not in place of its own.
func New(bin, home, server string, env ...string) Client {
	return Client{bin: bin, home: home, env: append(slices.Clone(env),
		"PATH="+os.Getenv("PATH"),
		"HOME="+home,
		"XDG_STATE_HOME="+filepath.Join(home, "state"),
		"DISCOBOX_SERVER="+server,
		"DISCOBOX_PROJECT=default",
	)}
}

// Home is the client's home directory.
func (c Client) Home() string { return c.home }

// Call is how a CLI call is made, beside its arguments.
type Call struct {
	Dir   string
	Stdin string
	Limit time.Duration
}

// Exec runs the CLI. The error is for a call that did not run to its end, so an
// exit code other than 0 is not one.
func (c Client) Exec(how Call, args ...string) (stdout, stderr string, code int, err error) {
	// Not a test's context, which has ended by the time a cleanup runs.
	ctx, cancel := context.WithTimeout(context.Background(), how.Limit)
	defer cancel()
	cmd := c.Command(ctx, how.Dir, args...)
	if how.Stdin != "" {
		cmd.Stdin = strings.NewReader(how.Stdin)
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err = cmd.Run()
	stdout, stderr, code = out.String(), errs.String(), cmd.ProcessState.ExitCode()
	if ctx.Err() != nil {
		return stdout, stderr, code, fmt.Errorf("discobox %s: not done after %s", strings.Join(args, " "), how.Limit)
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return stdout, stderr, code, fmt.Errorf("discobox %s: %w", strings.Join(args, " "), err)
	}
	return stdout, stderr, code, nil
}

// Command is the CLI with args, not started yet. It is killed when ctx ends.
func (c Client) Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.bin, args...) //nolint:gosec // The binary under test, which the caller names.
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, c.env, 5*time.Second
	return cmd
}

// Output runs the CLI and returns its stdout. Any exit code but 0 is an error.
func (c Client) Output(args ...string) (string, error) {
	stdout, stderr, code, err := c.Exec(Call{Limit: time.Minute}, args...)
	if err == nil && code != 0 {
		err = fmt.Errorf("discobox %s: exit code %d: %s", strings.Join(args, " "), code, strings.TrimSpace(stderr))
	}
	return stdout, err
}

// Readiness is "ready", or how far the box has got, and when it started
// provisioning, which it does once each boot.
func (c Client) Readiness(id string) (state, boot string, err error) {
	out, err := c.Output("-o", "json", "admin", "box", "get", id)
	if err != nil {
		return "", "", err
	}
	var box struct {
		Runtime struct {
			DisplayState string
			AgentStatus  struct {
				Provision struct {
					Ready        bool
					State        string
					RunStartedAt string
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &box); err != nil {
		return "", "", err
	}
	provision := box.Runtime.AgentStatus.Provision
	state = box.Runtime.DisplayState
	if state == "running" && provision.Ready {
		return "ready", provision.RunStartedAt, nil
	}
	return fmt.Sprintf("%s, provisioning %q", state, provision.State), provision.RunStartedAt, nil
}

// Restarted looks at a box for Poll: it is Readiness's state once the box is no
// longer in the boot before, which Readiness returned. Until then the server
// still has what the box's agent said before the stop.
func (c Client) Restarted(id, before string) func() (string, error) {
	return func() (string, error) {
		state, boot, err := c.Readiness(id)
		if boot == before {
			state = "not restarted yet"
		}
		return state, err
	}
}

// Poll calls look until it returns want or limit has passed, and returns what
// it returned last. An error from look or from check, which is called before
// each look, ends the wait.
func Poll(limit time.Duration, want string, check func() error, look func() (string, error)) (string, error) {
	var got string
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if err := check(); err != nil {
			return got, err
		}
		var err error
		if got, err = look(); err != nil || got == want {
			return got, err
		}
	}
	return got, nil
}

// CheckName holds a test to its place, TestFunction/Sentence.
func CheckName(name string) error {
	_, sentence, ok := strings.Cut(name, "/")
	if !ok {
		return fmt.Errorf("%s: call this from a t.Run named with a sentence", name)
	}
	if strings.Contains(sentence, "/") {
		return fmt.Errorf("%q: go test reads a slash in a test's name as another subtest", sentence)
	}
	if len(strings.Split(sentence, "_")) < 4 || !unicode.IsUpper([]rune(sentence)[0]) {
		return fmt.Errorf("%q: name the test with a plain sentence that says what it checks", sentence)
	}
	return nil
}
