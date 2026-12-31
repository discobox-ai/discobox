// Package upgrade upgrades a discobox server from one published release to
// another and checks that its pools and boxes still work. test/e2e/README.md
// says how to run it and how to add a check.
package upgrade

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

const (
	// toEnv is the version to upgrade to: a release tag, `main` for the newest
	// main build, or `edge` for the newest release, prereleases included.
	// Without it the tests are skipped: `go test ./...` has no releases to run.
	toEnv = "DISCOBOX_E2E_UPGRADE_TO"
	// fromEnv is the release to upgrade from. Unset, it is the newest stable
	// release older than the one to upgrade to.
	fromEnv = "DISCOBOX_E2E_UPGRADE_FROM"
	// dirEnv is the directory that gets one folder per run, with its logs.
	dirEnv = "DISCOBOX_E2E_UPGRADE_DIR"

	// cleanupReserve is what is kept back from go test's own timeout, which
	// ends the process with no cleanup.
	cleanupReserve = 12 * time.Minute
)

// suite is what the phases of one run share. Without toEnv it is not live: the
// phases then only check the names of their tests.
var suite struct {
	live bool
	// dir holds the run's logs and, until the run ends, the server's state.
	dir string
	// from and to are the two releases. Until they are found, their versions
	// are what the caller asked for.
	from, to release
	server   *server
	// cli is the CLI of the release whose server is running. It never starts a
	// server, so a server that has crashed fails the next check instead of
	// coming back unseen.
	cli testcli.Client
	// notes are lines for the summary that are not failures.
	notes []string
	// boxes are the two boxes made before the upgrade, each in a pool of its
	// own.
	boxes [2]*box
	mu    sync.Mutex
	// made is every box the run has made.
	made []*box

	interrupted atomic.Bool
	// end is when the tests are out of time.
	end time.Time
}

func TestMain(m *testing.M) {
	for i := range suite.boxes {
		suite.boxes[i] = &box{n: i + 1, name: fmt.Sprintf("old-%d", i+1), pool: &pool{n: i + 1}, files: map[string]string{}}
	}
	suite.to.version, suite.from.version = os.Getenv(toEnv), os.Getenv(fromEnv)
	if suite.to.version == "" {
		os.Exit(m.Run())
	}
	os.Exit(runLive(m))
}

// runLive upgrades the server, then deletes everything the run made and writes
// the summary.
func runLive(m *testing.M) int {
	if os.Getuid() == 0 {
		fmt.Fprintln(os.Stderr, "run this as a user who is not root: as root, the install script replaces the machine's own discobox")
		return 2
	}
	if err := makeRunDir(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	fmt.Println("the run's logs are in", suite.dir)
	suite.live = true

	// An interrupt sets a flag, which the next command or poll fails on. The
	// run then ends through its cleanup.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		for range signals {
			suite.interrupted.Store(true)
			fmt.Fprintln(os.Stderr, "interrupted: deleting what this run made")
		}
	}()

	code := m.Run()
	cleanupErr := cleanUp()
	if cleanupErr != nil {
		fmt.Fprintln(os.Stderr, "FAIL: cleanup:", cleanupErr)
		code = max(code, 1)
	}
	if err := publishSummary(cleanupErr); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL: summary:", err)
		code = max(code, 1)
	}
	return code
}

func makeRunDir() error {
	root, err := filepath.Abs(os.Getenv(dirEnv))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return err
	}
	// A server is found by the path of its binary, which has no links in it.
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return err
	}
	suite.dir, err = os.MkdirTemp(root, time.Now().UTC().Format("20060102-150405-"))
	if err != nil {
		return err
	}
	suite.server, err = newServer()
	return err
}

// checkTime is an error once the run is interrupted or out of time.
func checkTime() error {
	if suite.interrupted.Load() {
		return errors.New("the run was interrupted")
	}
	if !suite.end.IsZero() && time.Now().After(suite.end) {
		return errors.New("the run is out of time")
	}
	return nil
}

// within is limit, or the time the run has left if that is less.
func within(limit time.Duration) time.Duration {
	if suite.end.IsZero() {
		return limit
	}
	return min(limit, time.Until(suite.end))
}

// poll waits until look returns want. what names the thing it looks at.
func poll(limit time.Duration, what, want string, look func() (string, error)) error {
	got, err := testcli.Poll(limit, want, checkTime, look)
	if err != nil {
		return fmt.Errorf("waiting for %s to be %q: %w", what, want, err)
	}
	if got != want {
		return fmt.Errorf("%s after %s = %q, want %q", what, limit, got, want)
	}
	return nil
}
