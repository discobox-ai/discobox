package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

// server is the run's one server, whichever release it runs.
type server struct {
	url string
	env []string
	// sockets holds the server's Unix socket, whose path must be short.
	sockets string

	// release is what was started last.
	release *release
	process *exec.Cmd
	// exited is closed once the process has ended, with err.
	exited chan struct{}
	err    error
}

// newServer sets up a server with a new database and data directory in
// suite.dir.
func newServer() (*server, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	sockets, err := os.MkdirTemp("", "dbx-")
	if err != nil {
		return nil, err
	}
	empty := filepath.Join(suite.dir, "empty.env")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		return nil, err
	}
	s := &server{url: fmt.Sprintf("http://127.0.0.1:%d", port), sockets: sockets}
	for _, setting := range os.Environ() {
		// Never the settings of a developer's own server or of the discobox
		// this runs in, nor the token that lists the releases.
		name, _, _ := strings.Cut(setting, "=")
		if !strings.HasPrefix(name, "DISCOBOX_") && !strings.HasPrefix(name, "DATABASE_") &&
			!strings.HasPrefix(name, "DISPATCHER_") && name != "GITHUB_TOKEN" && name != "GH_TOKEN" {
			s.env = append(s.env, setting)
		}
	}
	for _, kind := range []string{"DATA", "CONFIG", "CACHE", "STATE"} {
		dir := filepath.Join(suite.dir, "server", strings.ToLower(kind))
		s.env = append(s.env, "DISCOBOX_"+kind+"_DIR="+dir, "XDG_"+kind+"_HOME="+dir+"-xdg")
	}
	s.env = append(s.env,
		"DISCOBOX_ENV_FILE="+empty,
		"DISCOBOX_CONFIG_FILE=",
		fmt.Sprintf("PORT=%d", port),
		"DISCOBOX_SERVER_LISTEN=unix://"+filepath.Join(sockets, "s.sock")+","+s.url,
		"DATABASE_DSN="+databaseFile(),
	)
	return s, os.MkdirAll(filepath.Dir(databaseFile()), 0o750)
}

func databaseFile() string { return filepath.Join(suite.dir, "server", "db.sqlite") }

// start starts the release's server and waits until it answers. The CLI is the
// release's own from then on.
func (s *server) start(r release) error {
	log, err := os.OpenFile(filepath.Join(suite.dir, "server-"+r.version+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close() //nolint:errcheck // The process has its own.
	// setsid, which becomes the server and keeps its process ID, puts it in a
	// session of its own. Ctrl-C then ends the test and not the server, which
	// the cleanup needs.
	process := exec.CommandContext(context.Background(), "setsid", r.server) //nolint:gosec // The release's server, checked against its digest.
	process.Env = append(s.env[:len(s.env):len(s.env)], "DISCOBOX_RELEASE_MANIFEST="+r.manifestFile)
	process.Dir, process.Stdout, process.Stderr = suite.dir, log, log
	if err := process.Start(); err != nil {
		return err
	}
	s.release, s.process, s.exited = &r, process, make(chan struct{})
	go func() {
		s.err = process.Wait()
		close(s.exited)
	}()
	suite.cli = testcli.New(r.cli, filepath.Join(suite.dir, "home"), s.url)
	return poll(waitLimit, "the "+r.version+" server", "answering", func() (string, error) {
		_, err := s.health()
		if errors.Is(err, errNoAnswer) {
			return err.Error(), nil
		}
		return "answering", err
	})
}

func (s *server) running() bool {
	if s.process == nil {
		return false
	}
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

// errNoAnswer says that the server does not answer yet.
var errNoAnswer = errors.New("not answering")

// health is what the server says of itself, in any state.
func (s *server) health() (health.Status, error) {
	var status health.Status
	if !s.running() {
		return status, fmt.Errorf("the %s server exited: %w", s.release.version, errors.Join(s.err, errors.New("its log is in "+suite.dir)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+health.Path, nil)
	if err != nil {
		return status, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return status, fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	defer resp.Body.Close() //nolint:errcheck // Decoded below.
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return status, fmt.Errorf("%w: %s: %w", errNoAnswer, resp.Status, err)
	}
	return status, nil
}

// waitSettled waits until the server reports ready, and fails if it does so
// with a pool that is not upgraded: it stops waiting for one after
// health.PoolUpgradeWait. It keeps the last answer in the run's logs, as
// healthz-<name>.json.
func (s *server) waitSettled(name string) error {
	var last health.Status
	err := poll(health.PoolUpgradeWait+waitLimit, "the server's status", health.StatusReady, func() (string, error) {
		now, err := s.health()
		if errors.Is(err, errNoAnswer) {
			return err.Error(), nil
		}
		last = now
		return now.Status, err
	})
	answer, _ := json.MarshalIndent(last, "", "  ") //nolint:errchkjson // Numbers and strings.
	if writeErr := os.WriteFile(filepath.Join(suite.dir, "healthz-"+name+".json"), answer, 0o600); err == nil {
		err = writeErr
	}
	if err != nil {
		return fmt.Errorf("%w; its last answer was %s", err, answer)
	}
	if last.PoolsUpgrading != 0 || len(last.PoolErrors) != 0 {
		return fmt.Errorf("the server is ready with poolsUpgrading = %d and poolErrors = %+v, want neither", last.PoolsUpgrading, last.PoolErrors)
	}
	if last.Version != s.release.version {
		return fmt.Errorf("the server's version = %q, want %q", last.Version, s.release.version)
	}
	return nil
}

// shutDown has the CLI stop the server, whose process must exit with 0.
func (s *server) shutDown() error {
	if err := run("admin", "server", "shutdown", "--wait"); err != nil {
		return err
	}
	return s.waitExit(30 * time.Second)
}

func (s *server) waitExit(limit time.Duration) error {
	select {
	case <-s.exited:
		if s.err != nil {
			return fmt.Errorf("the server's process ended with %w, want exit code 0", s.err)
		}
		return nil
	case <-time.After(limit):
		return fmt.Errorf("the server's process is still running %s after the shutdown, want it to end", limit)
	}
}

// kill ends the server when the CLI could not.
func (s *server) kill() error {
	if err := s.process.Process.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	if s.waitExit(15*time.Second) == nil {
		return nil
	}
	if err := s.process.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-s.exited
	return nil
}
