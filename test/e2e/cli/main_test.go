// Package cli runs the real discobox CLI against a real server and real boxes.
// test/e2e/README.md says how to run it and how to write a test.
package cli

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode"
)

const (
	// binEnv is the discobox binary under test and serverEnv the server it
	// talks to. Without serverEnv the tests are skipped: `go test ./...` has no
	// server.
	binEnv    = "DISCOBOX_E2E_BIN"
	serverEnv = "DISCOBOX_E2E_SERVER"
	// summaryEnv is the file the run's totals are written to, as Markdown.
	summaryEnv = "DISCOBOX_E2E_SUMMARY"
	// mustPauseEnv, when set, says the server's pool can pause a box, so a test
	// that finds it cannot fails. Unset, the test is skipped: some pools can't.
	mustPauseEnv = "DISCOBOX_E2E_MUST_PAUSE"

	// cleanupTag is on every box the tests make, valued with the test that made
	// it: `discobox ls --archived --tag e2e` lists them all.
	cleanupTag = "e2e"

	// testLimit bounds one test, and cleanupReserve is what is kept back from
	// go test's own timeout: that one ends the process with no cleanup.
	testLimit      = 5 * time.Minute
	cleanupReserve = 3 * time.Minute
)

// suite is what the tests of one run share.
var suite struct {
	bin, server string
	// id tells this run's boxes from another's on the same server.
	id          string
	interrupted atomic.Bool
	tests       atomic.Int64
	// people has the *person of each running test, by its *testing.T.
	people sync.Map
	totals results
}

func TestMain(m *testing.M) {
	suite.server = os.Getenv(serverEnv)
	if suite.server == "" {
		os.Exit(m.Run())
	}
	os.Exit(runLive(m))
}

// runLive runs the tests against the server, then reports the totals and
// checks that no box and no secret is left.
func runLive(m *testing.M) int {
	bin, err := filepath.Abs(os.Getenv(binEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if info, err := os.Stat(bin); err != nil || info.IsDir() {
		fmt.Fprintf(os.Stderr, "%s=%q must name the discobox binary to test\n", binEnv, os.Getenv(binEnv))
		return 2
	}
	suite.bin, suite.id = bin, randomHex()

	// An interrupt sets a flag, which the next command or poll of each running
	// test fails on. The test then ends through its own cleanup.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		for range signals {
			suite.interrupted.Store(true)
			fmt.Fprintln(os.Stderr, "interrupted: deleting the boxes and secrets this run made")
		}
	}()

	code := m.Run()
	if err := suite.totals.report(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = max(code, 1)
	}
	if err := checkNothingLeft(); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL: cleanup:", err)
		code = max(code, 1)
	}
	return code
}

// person is one test's user of the CLI. Each has a home directory of its own,
// and so its own SSH key and state, as somebody new to the server.
type person struct {
	client
	// tag is on every box the test makes, and name starts the name of each box
	// and secret, so tests never see each other's.
	tag, name string
	// end is when the test is out of time.
	end time.Time
}

// personName starts the name of everything the test with this ID makes. A run's
// ID starts the ID of each of its tests.
func personName(id string) string { return "e2e-" + id }

// me is the person t's commands run as. The first call makes them, and
// registers the cleanup of all they make. It skips the test when there is no
// server.
func me(t *testing.T) *person {
	t.Helper()
	if p, ok := suite.people.Load(t); ok {
		return p.(*person) //nolint:errcheck,forcetypeassert // Only this function stores one.
	}
	if err := checkName(t.Name()); err != nil {
		t.Fatal(err)
	}
	if suite.server == "" {
		t.Skipf("%s is not set: `go tool task ci:e2e:cli` boots a server and runs this", serverEnv)
	}
	now := time.Now()
	end := now.Add(testLimit)
	if last, ok := t.Deadline(); ok && last.Add(-cleanupReserve).Before(end) {
		end = last.Add(-cleanupReserve)
	}
	if suite.interrupted.Load() || now.After(end) {
		suite.totals.add(t.Name(), notRun)
		// Not a skip: a run that did not get to every test has not passed.
		t.Fatal("not run: the run was interrupted or ran out of time")
	}
	id := fmt.Sprintf("%s-%d", suite.id, suite.tests.Add(1))
	// The home's own cleanup is registered here, so it runs after this one.
	p := &person{client: newClient(t.TempDir()), tag: cleanupTag + "=" + id, name: personName(id), end: end}
	suite.people.Store(t, p)
	t.Cleanup(func() {
		p.cleanUp(t)
		suite.people.Delete(t)
		// After the cleanup, whose failure is the test's.
		switch {
		case t.Failed():
			suite.totals.add(t.Name(), failed)
		case t.Skipped():
			suite.totals.add(t.Name(), skipped)
		default:
			suite.totals.add(t.Name(), passed)
		}
	})
	return p
}

// checkName holds a test to its place, TestCommand/Sentence. Every `go test`
// checks it, since a test asks who it is before it is skipped.
func checkName(name string) error {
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

func TestATestIsNamedWithASentence(t *testing.T) {
	if err := checkName("TestStop/Stopping_a_box_ends_it"); err != nil {
		t.Errorf("a sentence is refused: %v", err)
	}
	for _, name := range []string{"TestStop", "TestStop/stopped", "TestStop/stopping_a_box_ends_it", "TestStop/Stopping_a_box/and_starting_it"} {
		if err := checkName(name); err == nil {
			t.Errorf("checkName(%q) = nil, want an error", name)
		}
	}
}
