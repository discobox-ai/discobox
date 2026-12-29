// Package clilifecycle runs the box lifecycle commands of the real discobox CLI
// against a real server and real boxes. README.md says how to run it and how
// to write a test.
package clilifecycle

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rogpeppe/go-internal/testscript"
)

const (
	// binEnv is the discobox binary under test and serverEnv the server it
	// talks to. Without serverEnv the suite is skipped: `go test ./...` has no
	// server.
	binEnv    = "DISCOBOX_CLI_LIFECYCLE_BIN"
	serverEnv = "DISCOBOX_CLI_LIFECYCLE_SERVER"
	// summaryEnv is the file the run's totals are written to, as Markdown.
	summaryEnv = "DISCOBOX_CLI_LIFECYCLE_SUMMARY"
	// mustPauseEnv, when set, says the server's pool can pause a box, so a test
	// that finds it cannot fails. Unset, the test is skipped: some pools can't.
	mustPauseEnv = "DISCOBOX_CLI_LIFECYCLE_MUST_PAUSE"

	// suiteTag is on every box the suite makes, valued with the test that made
	// it: `discobox ls --archived --tag cli-lifecycle` lists them all.
	suiteTag = "cli-lifecycle"

	// scriptLimit bounds one test, and cleanupReserve is what is kept back from
	// go test's own timeout: that one ends the process with no cleanup.
	scriptLimit    = 6 * time.Minute
	cleanupReserve = 3 * time.Minute
)

// TestLifecycle runs every script under testdata as a test of its own, named
// by the sentence on the script's first line.
func TestLifecycle(t *testing.T) {
	server := os.Getenv(serverEnv)
	if server == "" {
		t.Skipf("%s is not set: `go tool task ci:cli-lifecycle` boots a server and runs this", serverEnv)
	}
	bin, err := filepath.Abs(os.Getenv(binEnv))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(bin); err != nil || info.IsDir() || filepath.Base(bin) != "discobox" {
		t.Fatalf("%s=%q must name a binary called discobox", binEnv, os.Getenv(binEnv))
	}
	deadline := time.Now().Add(24 * time.Hour)
	if end, ok := t.Deadline(); ok {
		deadline = end.Add(-cleanupReserve)
	}
	interrupted := watchInterrupt(t)
	suite := randomHex(t)
	totals := &results{}

	// Runs once every test below, each with its own cleanup, has finished.
	t.Cleanup(func() {
		totals.report(t)
		checkNothingLeft(t, newClient(t, bin, server, t.TempDir()), suite)
	})
	for i, s := range loadScripts(t) {
		t.Run(s.command+"/"+strings.TrimSuffix(s.name, "."), func(t *testing.T) {
			t.Parallel()
			if interrupted.Load() || time.Now().After(deadline) {
				totals.add(s, notRun, "")
				// Not a skip: a run that did not get to every test has not passed.
				t.Fatal("not run: the run was interrupted or ran out of time")
			}
			run := fmt.Sprintf("%s-%d", suite, i)
			c := newClient(t, bin, server, t.TempDir())
			log := &capture{T: t}
			// Deferred, so it also runs when the script fails. The result is
			// taken after the cleanup, whose failure is the test's.
			defer func() {
				if t.Failed() {
					c.logBoxes(t, suiteTag+"="+run)
				}
				madeBox := c.deleteBoxes(t, suiteTag+"="+run)
				if err := c.revokeKeys(madeBox); err != nil {
					t.Errorf("cleanup: revoke the test's SSH key: %v", err)
				}
				switch {
				case t.Failed():
					totals.add(s, failed, log.text.String())
				case t.Skipped():
					totals.add(s, skipped, log.skip)
				default:
					totals.add(s, passed, "")
				}
			}()
			end := time.Now().Add(scriptLimit)
			if end.After(deadline) {
				end = deadline
			}
			testscript.RunT(log, testscript.Params{
				Files:    []string{s.path},
				Deadline: end,
				Setup: func(env *testscript.Env) error {
					env.Vars = append(env.Vars, c.env...)
					// NAME starts every box name and TAG is on every box, so
					// tests never see each other's.
					env.Setenv("NAME", "cl-"+run)
					env.Setenv("TAG", suiteTag+"="+run)
					env.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+env.Getenv("PATH"))
					return nil
				},
				Cmds: commands(c, log, interrupted),
			})
		})
	}
}

// capture is the testing.T a script reports to. It keeps what the script
// logged, for the summary, and runs the script in the test it is given rather
// than in a subtest named after the file.
type capture struct {
	*testing.T
	text strings.Builder
	// skip is why the script skipped its test, if it did.
	skip string
}

func (c *capture) Run(_ string, f func(testscript.T)) { f(c) }
func (c *capture) Parallel()                          {}

// Verbose is false so that a passing step logs its title alone, and a failure
// shows the commands of the step that failed.
func (c *capture) Verbose() bool { return false }

func (c *capture) Skip(args ...any) {
	c.Helper()
	c.skip = strings.TrimSpace(fmt.Sprintln(args...))
	c.T.Skip(args...)
}

func (c *capture) Log(args ...any) {
	c.Helper()
	fmt.Fprintln(&c.text, args...)
	c.T.Log(args...)
}

// watchInterrupt turns an interrupt into a flag: the script commands fail on
// it, so every running test ends through its own cleanup.
func watchInterrupt(t *testing.T) *atomic.Bool {
	t.Helper()
	interrupted := &atomic.Bool{}
	signals := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	t.Cleanup(func() {
		signal.Stop(signals)
		close(done)
	})
	go func() {
		for {
			select {
			case <-signals:
				interrupted.Store(true)
				fmt.Fprintln(os.Stderr, "interrupted: deleting the boxes this run made")
			case <-done:
				return
			}
		}
	}()
	return interrupted
}
