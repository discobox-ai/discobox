package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

// launchLimit bounds a `discobox ls` that starts a server. It downloads the
// server and its images first, then waits for the pools to upgrade.
const launchLimit = 15*time.Minute + health.PoolUpgradeWait

// server is the run's one server, whichever release it runs. The CLI starts it,
// as it does for a person who installs discobox, so it is not a child of the
// test.
type server struct {
	// address is the server's Unix socket, in sockets, whose path must be
	// short.
	address, sockets string
	// url and http reach the server through the socket.
	url  string
	http *http.Client
	// env keeps the CLI and the server apart from the machine's own.
	env []string

	// release is the release installed last.
	release *release
	// launched is set once a server may have been started.
	launched bool
}

// newServer sets up a server with a new database and data directory in
// suite.dir.
func newServer() (*server, error) {
	sockets, err := os.MkdirTemp("", "dbx-")
	if err != nil {
		return nil, err
	}
	empty := filepath.Join(suite.dir, "empty.env")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		return nil, err
	}
	s := &server{sockets: sockets, address: "unix://" + filepath.Join(sockets, "s.sock")}
	parsed, err := endpoint.Parse(s.address)
	if err != nil {
		return nil, err
	}
	if s.url, s.http, err = endpoint.HTTPClient(parsed, nil); err != nil {
		return nil, err
	}
	// On PATH, as for a person who runs `discobox ls`. The install script links
	// the CLI into the directory only then.
	if err := os.Setenv("PATH", filepath.Dir(s.bin())+":"+os.Getenv("PATH")); err != nil {
		return nil, err
	}
	for _, setting := range os.Environ() {
		// Never the settings of a developer's own server or of the discobox
		// this runs in, nor the token that lists the releases.
		name, _, _ := strings.Cut(setting, "=")
		if !strings.HasPrefix(name, "DISCOBOX_") && !strings.HasPrefix(name, "DATABASE_") &&
			!strings.HasPrefix(name, "DISPATCHER_") && !slices.Contains([]string{"GITHUB_TOKEN", "GH_TOKEN", "HOME", "PORT"}, name) {
			s.env = append(s.env, setting)
		}
	}
	// The CLI hands these to the server it starts, also when it does so through
	// systemd, which gives a server little else of the CLI's environment.
	for _, kind := range []string{"DATA", "CONFIG", "CACHE", "STATE"} {
		dir := filepath.Join(suite.dir, "server", strings.ToLower(kind))
		s.env = append(s.env, "DISCOBOX_"+kind+"_DIR="+dir, "XDG_"+kind+"_HOME="+dir+"-xdg")
	}
	s.env = append(s.env,
		"HOME="+s.home(),
		"DISCOBOX_ENV_FILE="+empty,
		"DISCOBOX_CONFIG_FILE=",
		"DISCOBOX_SERVER_ADDRESS="+s.address,
		"DATABASE_DSN="+databaseFile(),
	)
	return s, errors.Join(os.MkdirAll(filepath.Dir(s.bin()), 0o750), os.MkdirAll(filepath.Dir(databaseFile()), 0o750))
}

func databaseFile() string { return filepath.Join(suite.dir, "server", "db.sqlite") }

func (s *server) home() string { return filepath.Join(suite.dir, "home") }

// bin is where the install script puts the CLI for a user who is not root.
func (s *server) bin() string { return filepath.Join(s.home(), ".local", "bin", "discobox") }

// install runs the install script, as docs/public/getting-started.md tells
// people to: curl -sSfL https://discobox.ai | sh -s -- --version <version>.
func (s *server) install(r *release) error {
	script, err := installScript(s.env)
	if err != nil {
		return err
	}
	stdout, stderr, err := execute(within(10*time.Minute), s.env, script, "sh", "-s", "--", "--version", r.version)
	logCommand("sh -s -- --version "+r.version, stdout, stderr, err)
	if err != nil {
		return err
	}
	s.release = r
	if err := checkBinary(r.manifest.Clients, "discobox", s.bin()); err != nil {
		return err
	}
	// A copy, because the next install replaces this one while the server of
	// this release still runs.
	binary, err := os.ReadFile(s.bin())
	if err != nil {
		return err
	}
	dir := filepath.Join(suite.dir, "cli")
	file := filepath.Join(dir, "discobox-"+r.version)
	r.cli = testcli.New(file, s.home(), s.address, append(slices.Clone(s.env), "DISCOBOX_SERVER_AUTOLAUNCH=false")...)
	return errors.Join(os.MkdirAll(dir, 0o750), os.WriteFile(file, binary, 0o700)) //nolint:gosec // A program.
}

// matchCLI makes suite.cli the CLI of the release whose server runs. The CLI of
// one release does not know every address of another's API.
func (s *server) matchCLI() {
	status, err := s.health()
	for _, r := range []release{suite.from, suite.to} {
		if err == nil && status.Version == r.version {
			suite.cli = r.cli
		}
	}
}

// installScript downloads the install script. discobox.ai refuses some
// networks, and there it comes from GitHub, which the same page gives for that.
// The summary then says so.
func installScript(env []string) (string, error) {
	const site, fallback = "https://discobox.ai", "https://github.com/" + owner + "/discobox/releases/latest/download/install.sh"
	script, _, err := execute(time.Minute, env, "", "curl", "-sSfL", site)
	if err == nil {
		return script, nil
	}
	note := fmt.Sprintf("The install script came from %s, because %s did not serve it: %v", fallback, site, err)
	if !slices.Contains(suite.notes, note) {
		fmt.Println(note)
		suite.notes = append(suite.notes, note)
	}
	script, _, fallbackErr := execute(time.Minute, env, "", "curl", "-sSfL", fallback)
	if fallbackErr != nil {
		return "", errors.Join(err, fallbackErr)
	}
	return script, nil
}

// launch runs `discobox ls`, which starts the installed release's server. If an
// older server runs, it stops that one first.
func (s *server) launch() error {
	s.launched = true
	// Also after a failure, which can leave either release's server running.
	defer s.matchCLI()
	installed := testcli.New(s.bin(), s.home(), s.address, s.env...)
	if _, err := callWith(installed, testcli.Call{Limit: within(launchLimit)}, "ls"); err != nil {
		return err
	}
	now, running := s.find()
	if !running {
		return errors.New("no server runs after `discobox ls`, want one")
	}
	return checkBinary(s.release.manifest.Servers, "discobox-server", now.link())
}

// replace is launch with an older server running, whose process must end.
func (s *server) replace() error {
	old, running := s.find()
	if !running {
		return errors.New("the old server no longer runs before `discobox ls`, want it to")
	}
	if err := s.launch(); err != nil {
		return err
	}
	return old.waitEnd(30 * time.Second)
}

// process is a server's process.
type process struct {
	pid int
	// file is the binary it runs.
	file string
}

// find is the running server. The server writes its process ID beside the lock
// on its data directory.
func (s *server) find() (process, bool) {
	data, err := os.ReadFile(filepath.Join(suite.dir, "server", "data", "server-holder.json"))
	if err != nil {
		return process{}, false
	}
	var holder struct{ PID int }
	if err := json.Unmarshal(data, &holder); err != nil || holder.PID <= 0 {
		return process{}, false
	}
	p := process{pid: holder.PID}
	// Another program may have the ID of a server that was killed.
	p.file, err = os.Readlink(p.link())
	return p, err == nil && strings.HasPrefix(p.file, suite.dir)
}

func (p process) link() string { return fmt.Sprintf("/proc/%d/exe", p.pid) }

// waitEnd waits until the process has ended. One that has ended but that its
// parent has not waited for has no binary either.
func (p process) waitEnd(limit time.Duration) error {
	for end := time.Now().Add(limit); ; time.Sleep(200 * time.Millisecond) {
		if file, _ := os.Readlink(p.link()); file != p.file {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("the old server's process %d still runs after %s, want it to end", p.pid, limit)
		}
	}
}

// kill ends the server when the CLI could not.
func (p process) kill() error {
	server, err := os.FindProcess(p.pid)
	if err != nil {
		return err
	}
	if err := server.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	if p.waitEnd(15*time.Second) == nil {
		return nil
	}
	if err := server.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return p.waitEnd(15 * time.Second)
}

// shutDown has the CLI stop the server, whose process must end.
func (s *server) shutDown(p process) error {
	if err := run("admin", "server", "shutdown", "--wait"); err != nil {
		return err
	}
	return p.waitEnd(30 * time.Second)
}

// keepLogs moves the servers' log out of the state directory, which the cleanup
// deletes. The CLI has every server it starts append to the same file.
func (s *server) keepLogs() error {
	path := filepath.Join(suite.dir, "server", "state", "server.log")
	var problems []error
	for _, file := range []string{path, endpoint.PreviousServerLogPath(path)} {
		if err := os.Rename(file, filepath.Join(suite.dir, filepath.Base(file))); err != nil && !errors.Is(err, os.ErrNotExist) {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

// errNoAnswer says that the server does not answer yet.
var errNoAnswer = errors.New("not answering")

// health is what the server says of itself, in any state.
func (s *server) health() (health.Status, error) {
	var status health.Status
	if _, running := s.find(); !running {
		return status, errors.New("the server's process has ended, want it to run: its log is server.log in " + suite.dir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+health.Path, nil)
	if err != nil {
		return status, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return status, fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	defer resp.Body.Close() //nolint:errcheck // Decoded below.
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return status, fmt.Errorf("%w: %s: %w", errNoAnswer, resp.Status, err)
	}
	return status, nil
}

// answers waits until the server answers. It is false for one that has ended,
// also one that an interrupt found shutting down.
func (s *server) answers() bool {
	return poll(waitLimit, "the server", "answering", func() (string, error) {
		_, err := s.health()
		if errors.Is(err, errNoAnswer) {
			return err.Error(), nil
		}
		return "answering", err
	}) == nil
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
