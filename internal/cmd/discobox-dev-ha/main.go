// discobox-dev-ha is `task dev:ha`'s HA manager: it runs two or three
// discobox-servers on one PostgreSQL database behind one socket, and restarts
// them one at a time when the build replaces the server binary, so the
// development environment answers throughout (ADR 26-12-08-417 §6).
//
//   - PostgreSQL runs in a Docker container of its own, kept between runs
//     with its data, so a restarted loop keeps its boxes and pools.
//   - Each server has a data directory, state directory and asset store of
//     its own under -dir, and serves its API on a socket there. It also
//     serves pprof on a loopback port of its own, behind the token in its
//     state directory (-pprof-port). The first also listens on iroh (-iroh,
//     on unless DISCOBOX_DEV_IROH=0, as `task dev` does): the servers share
//     one iroh identity, the key in the database, so only one of them may
//     bind it (#2232). Its peers are the database's enrollments; each data
//     directory's authorized_ids is left to the operator.
//   - The manager listens on the local socket the CLI dials (the one `task
//     dev` serves), and hands each connection to a server whose /healthz says
//     ready. A Docker pool reaches the control plane over the channel the
//     holder of its lease dials, whichever server is up.
//   - A server that is being restarted is taken out of rotation first;
//     connections it already holds end with it, as they do with any server
//     restart. The next one restarts only once it answers ready again.
//
// watchnbuild only builds (.wnb.ha.yaml has no run step): the manager watches
// the binary it writes, because a rolling restart is not something a
// supervisor of one process can do.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/health"
)

const (
	// readyWait bounds how long a restarted server has to answer ready
	// before the rolling restart stops and leaves the rest on the old build.
	readyWait = 10 * time.Minute
	// stopGrace is how long a server is given to drain after SIGTERM, as
	// .wnb.yaml gives `task dev`'s. A second Ctrl-C kills every server at
	// once.
	stopGrace = 10 * time.Minute
	// pickWait is how long a connection to the front socket waits for a
	// ready server: across a restart of the only one ready, or at startup.
	pickWait = 2 * time.Minute
	// binaryPoll is how often the server binary is checked for a new build,
	// and binarySettle how long it must stay unchanged before it is used.
	binaryPoll   = time.Second
	binarySettle = 2 * time.Second
	// crashBackoff is the first wait before a server that exited on its own
	// is started again, doubling to crashBackoffMax.
	crashBackoff    = 5 * time.Second
	crashBackoffMax = time.Minute
)

type options struct {
	servers      int
	dir          string
	binary       string
	wrapper      string
	front        string
	postgresPort int
	container    string
	image        string
	pprofPort    int
	iroh         bool
}

func main() {
	var opts options
	flag.IntVar(&opts.servers, "servers", 2, "how many servers to run, 2 or 3")
	flag.StringVar(&opts.dir, "dir", ".tmp/dev-ha", "where each server's directories are kept")
	flag.StringVar(&opts.binary, "binary", "build/discobox-server", "the server binary the build writes")
	flag.StringVar(&opts.wrapper, "wrapper", "build/discobox-dev-server", "the run step that keeps each server's output in its log")
	flag.StringVar(&opts.front, "front", endpoint.DefaultEndpoint(), "the endpoint clients reach the servers at")
	flag.IntVar(&opts.postgresPort, "postgres-port", 15432, "the loopback port PostgreSQL is published on")
	flag.StringVar(&opts.container, "postgres-container", "discobox-dev-ha-postgres", "the PostgreSQL container's name")
	flag.StringVar(&opts.image, "postgres-image", "postgres:17-alpine", "the PostgreSQL image")
	flag.IntVar(&opts.pprofPort, "pprof-port", 18060, "the loopback port server-1 serves pprof on; each later server takes the next port, and each writes its token to pprof.token in its state directory; 0 turns pprof off")
	flag.BoolVar(&opts.iroh, "iroh", true, "have the first server listen on iroh too, with the identity in the database")
	flag.Parse()
	// The servers share a Docker default pool. A Mac's default is a vz VM, and
	// Windows's a WSL one, whose machines belong to the one server that made
	// them: outside what several servers support (#2237).
	if runtime.GOOS != "linux" {
		log.Fatal("discobox-dev-ha: dev:ha runs on Linux, where the servers can share a Docker default pool; use `go tool task dev`")
	}
	if opts.servers < 2 || opts.servers > 3 {
		log.Fatalf("discobox-dev-ha: -servers is %d; run 2 or 3", opts.servers)
	}
	if last := opts.pprofPort + opts.servers - 1; opts.pprofPort < 0 || last > 65535 {
		log.Fatalf("discobox-dev-ha: -pprof-port is %d; the servers need ports %d to %d, and a port is 1 to 65535 (0 turns pprof off)", opts.pprofPort, opts.pprofPort, last)
	}
	log.SetFlags(log.Ltime)
	log.SetPrefix("[dev:ha] ")
	if _, err := os.Stat("/dev/kvm"); err == nil {
		log.Print("this host has /dev/kvm, so the first server may install a libkrun default pool: its VMs belong to that server and stop with it on each restart (#2237). Make a Docker pool the default to keep boxes up through a rolling restart.")
	}
	if err := run(opts); err != nil {
		log.Fatal(err)
	}
}

func run(opts options) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	front, err := endpoint.Parse(opts.front)
	if err != nil {
		return fmt.Errorf("-front: %w", err)
	}
	if front.Scheme != "unix" {
		return fmt.Errorf("-front %s: the HA manager serves a unix socket", opts.front)
	}
	dir, err := filepath.Abs(opts.dir)
	if err != nil {
		return err
	}
	dsn, err := ensurePostgres(ctx, opts, dir)
	if err != nil {
		return err
	}
	if err := waitForFile(ctx, opts.binary); err != nil {
		return err
	}

	m := &manager{opts: opts, dsn: dsn}
	for i := range opts.servers {
		m.servers = append(m.servers, newServer(i+1, filepath.Join(dir, fmt.Sprintf("server-%d", i+1))))
	}
	listener, err := listenFront(ctx, front.Value)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(front.Value)
	}()
	go m.serveFront(ctx, listener)
	log.Printf("serving %s in front of %d servers on PostgreSQL at 127.0.0.1:%d", opts.front, opts.servers, opts.postgresPort)
	if opts.iroh {
		log.Print("server-1 also listens on iroh, with the server identity in the database (DISCOBOX_DEV_IROH=0 turns it off)")
	}

	// One at a time, the first alone: it is the control plane coming up, and
	// the others join it.
	built := binaryStamp(opts.binary)
	for _, s := range m.servers {
		s.startMu.Lock()
		err := m.start(ctx, s)
		s.startMu.Unlock()
		if err != nil {
			return m.shutdown(err)
		}
		if err := m.waitReady(ctx, s); err != nil {
			return m.shutdown(err)
		}
	}
	log.Printf("all %d servers ready", len(m.servers))

	ticker := time.NewTicker(binaryPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return m.shutdown(nil)
		case <-ticker.C:
		}
		stamp := binaryStamp(opts.binary)
		if stamp == "" || stamp == built {
			continue
		}
		// Wait for the build to finish replacing it.
		select {
		case <-ctx.Done():
			return m.shutdown(nil)
		case <-time.After(binarySettle):
		}
		if binaryStamp(opts.binary) != stamp {
			continue
		}
		built = stamp
		m.rollingRestart(ctx)
	}
}

// binaryStamp says which build of the binary is at path: its size and time,
// or empty when there is none.
func binaryStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", info.Size(), info.ModTime().UnixNano())
}

func waitForFile(ctx context.Context, path string) error {
	logged := false
	for binaryStamp(path) == "" {
		if !logged {
			log.Printf("waiting for the first build of %s", path)
			logged = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(binaryPoll):
		}
	}
	return nil
}

// postgresStep is what ensurePostgres does about the container.
type postgresStep int

const (
	// postgresStart starts (or finds running) the container there is.
	postgresStart postgresStep = iota
	// postgresRun makes the container, on the password kept for its volume.
	postgresRun
	// postgresCreate makes the container and its volume, on a new password.
	postgresCreate
)

// postgresPlan decides what ensurePostgres does from what there is: the
// container, its volume, and the password file. A password is made only with
// a new volume, since PostgreSQL takes POSTGRES_PASSWORD only when it
// initializes its data; one already kept is never replaced.
func postgresPlan(container, volume, password bool, opts options, passwordFile string) (postgresStep, error) {
	switch {
	case password && container:
		return postgresStart, nil
	case password:
		return postgresRun, nil
	case container || volume:
		return 0, fmt.Errorf("PostgreSQL's data (container or volume %s) exists but its password (%s) does not: remove them to start over (docker rm -f %s; docker volume rm %s)",
			opts.container, passwordFile, opts.container, opts.container)
	default:
		return postgresCreate, nil
	}
}

// dockerInspect reports whether the docker object of kind (container,
// volume) named name exists, and format's value for it. Any failure other than
// its not existing (the daemon down) is an error, never taken for absence.
func dockerInspect(ctx context.Context, kind, name, format string) (string, bool, error) {
	cmd := exec.CommandContext(ctx, "docker", kind, "inspect", "-f", format, name) //nolint:gosec // docker, on the container and volume this command's own flags name.
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), true, nil
	}
	// "No such container", "no such volume": Docker words the two apart.
	if strings.Contains(strings.ToLower(stderr.String()), "no such") {
		return "", false, nil
	}
	return "", false, fmt.Errorf("docker %s inspect %s: %w: %s", kind, name, err, strings.TrimSpace(stderr.String()))
}

// ensurePostgres starts the PostgreSQL container, making it on the first run,
// and returns its DSN once it accepts connections.
//
// Its port is published on loopback, which a box of a Docker Desktop pool can
// reach (host.docker.internal), and on Linux the container sits on a bridge
// other containers share. So its password is random, made with its volume and
// kept in dir (0600): a box that reaches the port still cannot log in.
func ensurePostgres(ctx context.Context, opts options, dir string) (string, error) {
	passwordFile := filepath.Join(dir, "postgres.password")
	running, container, err := dockerInspect(ctx, "container", opts.container, "{{.State.Running}}")
	if err != nil {
		return "", err
	}
	_, volume, err := dockerInspect(ctx, "volume", opts.container, "{{.Name}}")
	if err != nil {
		return "", err
	}
	password, err := os.ReadFile(passwordFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	step, err := postgresPlan(container, volume, err == nil, opts, passwordFile)
	if err != nil {
		return "", err
	}
	if step == postgresCreate {
		var b [24]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		password = []byte(hex.EncodeToString(b[:]))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if err := fsdurable.WriteFile(passwordFile, password, 0o600); err != nil {
			return "", err
		}
	}
	switch {
	case step != postgresStart:
		log.Printf("making PostgreSQL container %s (its data is kept in the volume of the same name)", opts.container)
		cmd := exec.CommandContext(ctx, "docker", "run", "-d", "--name", opts.container, //nolint:gosec // docker, on the container and image this command's own flags name.
			"-e", "POSTGRES_USER=discobox", "-e", "POSTGRES_PASSWORD", "-e", "POSTGRES_DB=discobox",
			"-p", fmt.Sprintf("127.0.0.1:%d:5432", opts.postgresPort),
			"-v", opts.container+":/var/lib/postgresql/data",
			opts.image)
		// From the environment, not the command line, which any local user can read.
		cmd.Env = append(os.Environ(), "POSTGRES_PASSWORD="+strings.TrimSpace(string(password)))
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("start PostgreSQL: %w: %s", err, strings.TrimSpace(string(out)))
		}
	case running != "true":
		if out, err := exec.CommandContext(ctx, "docker", "start", opts.container).CombinedOutput(); err != nil { //nolint:gosec // docker, on the container and image this command's own flags name.
			return "", fmt.Errorf("start PostgreSQL: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	for exec.CommandContext(ctx, "docker", "exec", opts.container, "pg_isready", "-U", "discobox", "-d", "discobox").Run() != nil { //nolint:gosec // docker, on the container and image this command's own flags name.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	dsn := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword("discobox", strings.TrimSpace(string(password))),
		Host:     fmt.Sprintf("127.0.0.1:%d", opts.postgresPort),
		Path:     "/discobox",
		RawQuery: "sslmode=disable",
	}
	return dsn.String(), nil
}

// listenFront binds the front socket, refusing one a server already answers
// on: that is `task dev`, which dev:ha replaces rather than joins.
func listenFront(ctx context.Context, path string) (net.Listener, error) {
	dialer := net.Dialer{Timeout: time.Second}
	if conn, err := dialer.DialContext(ctx, "unix", path); err == nil {
		_ = conn.Close()
		return nil, fmt.Errorf("something already answers at %s; stop `task dev` (or the server holding it) first", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	var listen net.ListenConfig
	return listen.Listen(ctx, "unix", path)
}

type manager struct {
	opts    options
	dsn     string
	servers []*server
	next    atomic.Uint64
}

// server is one discobox-server the manager runs.
type server struct {
	index  int
	dir    string
	socket string

	// startMu orders what starts or stops the process: a crash restart, a
	// rolling restart's stop and start, and shutdown. Only one process runs
	// per server, which ADR 0019's lock would otherwise settle by having
	// two displace each other.
	startMu sync.Mutex

	mu       sync.Mutex
	proc     *exec.Cmd
	exited   chan struct{}
	stopping bool
	// gen counts the processes started, so a crash restart that waited out
	// its backoff starts one only if nothing else has since.
	gen int

	ready atomic.Bool
}

func newServer(index int, dir string) *server {
	return &server{index: index, dir: dir, socket: filepath.Join(dir, "server.sock")}
}

func (s *server) name() string { return fmt.Sprintf("server-%d", s.index) }

// pprofListen returns the address s serves pprof on, or "off" when
// -pprof-port is 0. The ports count up from -pprof-port by server index.
func (m *manager) pprofListen(s *server) string {
	if m.opts.pprofPort == 0 {
		return "off"
	}
	return fmt.Sprintf("127.0.0.1:%d", m.opts.pprofPort+s.index-1)
}

// listen is the server's DISCOBOX_SERVER_LISTEN: its own socket, and for the
// first server, when iroh is on, iroh as well. The servers read one iroh key
// from the database they share, and two endpoints claiming one node ID
// conflict at the relays and in discovery (#2232), so one server binds it;
// its iroh clients wait out that server's restart in a rolling restart.
func listen(s *server, iroh bool) string {
	endpoints := "unix://" + s.socket
	if iroh && s.index == 1 {
		endpoints += ",iroh://"
	}
	return endpoints
}

// start runs the server, and supervises it: one that exits while not being
// stopped is started again with backoff, as watchnbuild's retry does. The
// caller holds s.startMu.
func (m *manager) start(ctx context.Context, s *server) error {
	for _, d := range []string{"data", "state", "assets", "cache"} {
		if err := os.MkdirAll(filepath.Join(s.dir, d), 0o700); err != nil {
			return err
		}
	}
	// Not canceled with ctx, which would kill it: stop drains it.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), m.opts.wrapper, m.opts.binary) //nolint:gosec // The binaries this repository's build writes.
	// What every server shares (DISCOBOX_ENV_FILE, the archive retention, the
	// default pool's profiling) is the dev:ha task's environment, inherited;
	// what is each one's own is set here.
	cmd.Env = append(os.Environ(),
		"DATABASE_DSN="+m.dsn,
		"DISCOBOX_DATA_DIR="+filepath.Join(s.dir, "data"),
		"DISCOBOX_STATE_DIR="+filepath.Join(s.dir, "state"),
		"DISCOBOX_ASSET_DIR="+filepath.Join(s.dir, "assets"),
		// The cache too: its image layout and extracted guest images are
		// written without a lock another process would honor.
		"DISCOBOX_CACHE_DIR="+filepath.Join(s.dir, "cache"),
		"DISCOBOX_SERVER_LISTEN="+listen(s, m.opts.iroh),
		"DISCOBOX_PPROF_LISTEN="+m.pprofListen(s),
		// This is the server's default path. It is set here because an
		// inherited DISCOBOX_PPROF_TOKEN_FILE would give every server the
		// same file.
		"DISCOBOX_PPROF_TOKEN_FILE="+filepath.Join(s.dir, "state", "pprof.token"),
	)
	prefix := "[" + s.name() + "] "
	cmd.Stdout = &prefixWriter{prefix: prefix, w: os.Stdout}
	cmd.Stderr = &prefixWriter{prefix: prefix, w: os.Stderr}
	ownProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", s.name(), err)
	}
	exited := make(chan struct{})
	s.mu.Lock()
	s.proc, s.exited, s.stopping = cmd, exited, false
	s.gen++
	gen := s.gen
	s.mu.Unlock()
	log.Printf("%s started (pid %d)", s.name(), cmd.Process.Pid)
	go m.watchHealth(ctx, s, exited)
	go func() {
		err := cmd.Wait()
		s.ready.Store(false)
		// Read before exited closes: once it has, stop returns and a
		// rolling restart's start clears stopping for the next process.
		s.mu.Lock()
		stopping := s.stopping || s.gen != gen
		s.mu.Unlock()
		close(exited)
		if stopping || ctx.Err() != nil {
			return
		}
		log.Printf("%s exited on its own (%v); starting it again", s.name(), err)
		m.restartCrashed(ctx, s, gen)
	}()
	return nil
}

// restartCrashed starts s again after the process of generation gen
// crashed, unless something else (a rolling restart, shutdown) has started
// or stopped it since.
func (m *manager) restartCrashed(ctx context.Context, s *server, gen int) {
	wait := crashBackoff
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		retry, err := m.startCrashed(ctx, s, gen)
		if !retry {
			return
		}
		wait = min(2*wait, crashBackoffMax)
		log.Printf("%s: %v; retrying in %s", s.name(), err, wait)
	}
}

// startCrashed starts s if its process is still the one of generation gen,
// and reports whether to try again.
func (m *manager) startCrashed(ctx context.Context, s *server, gen int) (bool, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.Lock()
	current, stopping := s.gen, s.stopping
	s.mu.Unlock()
	if ctx.Err() != nil || current != gen || stopping {
		return false, nil
	}
	err := m.start(ctx, s)
	return err != nil, err
}

// watchHealth keeps s.ready as its /healthz says, until the process exits.
func (m *manager) watchHealth(ctx context.Context, s *server, exited <-chan struct{}) {
	client := unixClient(s.socket)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-exited:
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		stopping := s.stopping
		s.mu.Unlock()
		ready := !stopping && healthy(ctx, client)
		if ready != s.ready.Swap(ready) {
			if ready {
				log.Printf("%s ready", s.name())
			} else if !stopping {
				log.Printf("%s not ready; out of rotation", s.name())
			}
		}
	}
}

// healthy reports whether the server serves its API: ready, or upgrading
// its pools. A server waiting on its pools' upgrade is serving, and has to
// be routed to: its pools reach it through the front, and until they do
// they cannot report the upgrade it waits on. Only a server still starting
// is not.
func healthy(ctx context.Context, client *http.Client) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://discobox"+health.Path, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	var status health.Status
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&status); err != nil {
		return false
	}
	return serving(resp.StatusCode, status.Status)
}

func serving(code int, status string) bool {
	return code == http.StatusOK || (code == http.StatusServiceUnavailable && status == health.StatusUpgradingPools)
}

func unixClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}
}

func (m *manager) waitReady(ctx context.Context, s *server) error {
	deadline := time.After(readyWait)
	for !s.ready.Load() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("%s did not answer ready within %s; its log is %s", s.name(), readyWait, filepath.Join(s.dir, "state"))
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}

// stop takes s out of rotation and stops it, waiting for it to drain.
func (m *manager) stop(s *server) {
	s.mu.Lock()
	proc, exited := s.proc, s.exited
	s.stopping = true
	s.mu.Unlock()
	s.ready.Store(false)
	if proc == nil {
		return
	}
	select {
	case <-exited:
		return
	default:
	}
	log.Printf("stopping %s", s.name())
	signalGroup(proc, syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(stopGrace):
		log.Printf("%s did not stop within %s; killing it", s.name(), stopGrace)
		signalGroup(proc, syscall.SIGKILL)
		<-exited
	}
}

// rollingRestart restarts the servers one at a time onto the new build, each
// once the one before answers ready, so one is always serving. A server that
// does not come back stops the roll: the rest stay on the build they run.
func (m *manager) rollingRestart(ctx context.Context) {
	log.Printf("new server build; restarting the servers one at a time")
	for _, s := range m.servers {
		if ctx.Err() != nil {
			return
		}
		s.startMu.Lock()
		m.stop(s)
		err := m.start(ctx, s)
		s.startMu.Unlock()
		if err != nil {
			log.Printf("rolling restart stopped: %v", err)
			return
		}
		if err := m.waitReady(ctx, s); err != nil {
			log.Printf("rolling restart stopped: %v", err)
			return
		}
	}
	log.Printf("every server runs the new build")
}

// shutdown stops every server at once and returns cause. A second interrupt
// kills them.
func (m *manager) shutdown(cause error) error {
	log.Printf("stopping the servers (Ctrl-C again kills them)")
	kill := make(chan os.Signal, 1)
	signal.Notify(kill, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(kill)
	var wg sync.WaitGroup
	for _, s := range m.servers {
		wg.Go(func() {
			s.startMu.Lock()
			defer s.startMu.Unlock()
			m.stop(s)
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-kill:
		for _, s := range m.servers {
			s.mu.Lock()
			if s.proc != nil {
				signalGroup(s.proc, syscall.SIGKILL)
			}
			s.mu.Unlock()
		}
		<-done
	}
	if errors.Is(cause, context.Canceled) {
		return nil
	}
	return cause
}

// serveFront hands each connection to a ready server.
func (m *manager) serveFront(ctx context.Context, listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go m.proxy(ctx, conn)
	}
}

func (m *manager) proxy(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	backend, err := m.dialReady(ctx)
	if err != nil {
		log.Printf("front: %v", err)
		return
	}
	defer func() { _ = backend.Close() }()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(backend, conn); closeWrite(backend); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, backend); closeWrite(conn); done <- struct{}{} }()
	<-done
	<-done
}

// dialReady connects to a ready server, round-robin, waiting for one when
// none is.
func (m *manager) dialReady(ctx context.Context) (net.Conn, error) {
	deadline := time.Now().Add(pickWait)
	for time.Now().Before(deadline) {
		n := len(m.servers)
		start := int(m.next.Add(1))
		for i := range n {
			s := m.servers[(start+i)%n]
			if !s.ready.Load() {
				continue
			}
			dialer := net.Dialer{Timeout: 2 * time.Second}
			conn, err := dialer.DialContext(ctx, "unix", s.socket)
			if err == nil {
				return conn, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("no server answered ready within %s", pickWait)
}

func closeWrite(conn net.Conn) {
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = c.CloseWrite()
	}
}

// prefixWriter writes each line it is given with prefix, so the servers'
// output reads apart on one terminal.
type prefixWriter struct {
	prefix string
	w      io.Writer
	mu     sync.Mutex
	buf    []byte
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(p.buf, b...)
	for {
		i := strings.IndexByte(string(p.buf), '\n')
		if i < 0 {
			break
		}
		if _, err := fmt.Fprintf(p.w, "%s%s\n", p.prefix, p.buf[:i]); err != nil {
			return 0, err
		}
		p.buf = p.buf[i+1:]
	}
	return len(b), nil
}
