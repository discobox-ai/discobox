package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/health"
)

// shortDir is a directory short enough to hold a unix socket on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dha")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// backend serves name on a socket, as one server.
func backend(t *testing.T, index int, name string) *server {
	t.Helper()
	s := newServer(index, shortDir(t))
	var listen net.ListenConfig
	listener, err := listen.Listen(context.Background(), "unix", s.socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, name)
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

func get(t *testing.T, client *http.Client) string {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://discobox/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// The front hands a connection only to a server that answers ready, and one
// taken out of rotation for a restart gets none.
func TestTheFrontReachesOnlyReadyServers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets and process groups")
	}
	a, b := backend(t, 1, "a"), backend(t, 2, "b")
	m := &manager{servers: []*server{a, b}}
	front := filepath.Join(shortDir(t), "front.sock")
	listener, err := listenFront(context.Background(), front)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go m.serveFront(ctx, listener)
	client := unixClient(front)

	a.ready.Store(true)
	for range 4 {
		if got := get(t, client); got != "a" {
			t.Fatalf("got %q from the front with only a ready", got)
		}
	}
	b.ready.Store(true)
	seen := map[string]bool{}
	for range 4 {
		seen[get(t, client)] = true
	}
	if !seen["a"] || !seen["b"] {
		t.Fatalf("the front used %v of two ready servers", seen)
	}
	a.ready.Store(false)
	for range 4 {
		if got := get(t, client); got != "b" {
			t.Fatalf("got %q from a server out of rotation", got)
		}
	}

	// With none ready, a connection waits for one rather than failing.
	b.ready.Store(false)
	answered := make(chan string, 1)
	go func() { answered <- get(t, client) }()
	select {
	case got := <-answered:
		t.Fatalf("got %q with no server ready", got)
	case <-time.After(500 * time.Millisecond):
	}
	a.ready.Store(true)
	select {
	case got := <-answered:
		if got != "a" {
			t.Fatalf("the waiting connection reached %q, want a", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting connection never reached the server that came back")
	}
}

func TestListenFrontRefusesASocketAServerAnswersOn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets and process groups")
	}
	s := backend(t, 1, "a")
	if _, err := listenFront(context.Background(), s.socket); err == nil {
		t.Fatal("the front took a socket a server is listening on")
	}
}

func TestPrefixWriterPrefixesEachLine(t *testing.T) {
	var out bytes.Buffer
	w := &prefixWriter{prefix: "[server-1] ", w: &out}
	_, _ = w.Write([]byte("one\ntw"))
	_, _ = w.Write([]byte("o\n"))
	if got, want := out.String(), "[server-1] one\n[server-1] two\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A server waiting on its pools' upgrade is serving, and is routed to: its
// pools reach it only through the front, so holding it out of rotation
// until they report would wait forever.
func TestAServerUpgradingItsPoolsIsServing(t *testing.T) {
	for _, c := range []struct {
		code   int
		status string
		want   bool
	}{
		{http.StatusOK, health.StatusReady, true},
		{http.StatusServiceUnavailable, health.StatusUpgradingPools, true},
		{http.StatusServiceUnavailable, health.StatusStarting, false},
		{http.StatusInternalServerError, "", false},
	} {
		if got := serving(c.code, c.status); got != c.want {
			t.Errorf("serving(%d, %q) = %v, want %v", c.code, c.status, got, c.want)
		}
	}
}

// A crash restart that waited out its backoff starts nothing once another
// process was started for the server, or it is being stopped: two processes
// on one data directory would displace each other.
func TestACrashRestartStartsNothingOnceTheServerWasStartedAgain(t *testing.T) {
	m := &manager{opts: options{binary: "/nonexistent", wrapper: "/nonexistent"}}
	s := newServer(1, shortDir(t))
	s.gen = 2
	if retry, err := m.startCrashed(context.Background(), s, 1); retry || err != nil {
		t.Fatalf("a crash restart of generation 1 with generation 2 running: retry %v, %v", retry, err)
	}
	s.gen, s.stopping = 1, true
	if retry, err := m.startCrashed(context.Background(), s, 1); retry || err != nil {
		t.Fatalf("a crash restart of a server being stopped: retry %v, %v", retry, err)
	}
	s.stopping = false
	if retry, err := m.startCrashed(context.Background(), s, 1); !retry || err == nil {
		t.Fatalf("a crash restart of the crashed process did not try to start it: retry %v, %v", retry, err)
	}
}

// Each server serves pprof on its own port, with its token in its own state
// directory, whatever the environment dev:ha was started from says.
func TestStartGivesEachServerItsOwnPprof(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in server is a shell script")
	}
	t.Setenv("DISCOBOX_PPROF_LISTEN", "127.0.0.1:1")
	t.Setenv("DISCOBOX_PPROF_TOKEN_FILE", "/inherited/pprof.token")
	// Run in place of the server's wrapper, it records what it was given.
	wrapper := filepath.Join(shortDir(t), "wrapper")
	script := "#!/bin/sh\nprintf '%s %s' \"$DISCOBOX_PPROF_LISTEN\" \"$DISCOBOX_PPROF_TOKEN_FILE\" >\"$DISCOBOX_STATE_DIR/got\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { //nolint:gosec // The test runs it.
		t.Fatal(err)
	}
	for _, c := range []struct {
		port   int
		listen []string
	}{
		{18060, []string{"127.0.0.1:18060", "127.0.0.1:18061", "127.0.0.1:18062"}},
		{0, []string{"off", "off", "off"}},
	} {
		m := &manager{opts: options{wrapper: wrapper, binary: "unused", pprofPort: c.port}}
		for i, listen := range c.listen {
			s := newServer(i+1, shortDir(t))
			// The manager takes the script's exit for a crash. Canceling
			// ends its wait to start the script again.
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			s.startMu.Lock()
			err := m.start(ctx, s)
			s.startMu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			<-s.exited
			got, err := os.ReadFile(filepath.Join(s.dir, "state", "got"))
			if err != nil {
				t.Fatal(err)
			}
			want := listen + " " + filepath.Join(s.dir, "state", "pprof.token")
			if string(got) != want {
				t.Errorf("-pprof-port %d, %s: got %q, want %q", c.port, s.name(), got, want)
			}
		}
	}
}

// A password is made only with a new volume: PostgreSQL reads it only when it
// initializes its data, so replacing one kept for an existing volume would
// lock the manager out of it.
func TestPostgresPlanMakesAPasswordOnlyWithANewVolume(t *testing.T) {
	opts := options{container: "pg"}
	for _, c := range []struct {
		name                        string
		container, volume, password bool
		want                        postgresStep
		fails                       bool
	}{
		{name: "nothing yet", want: postgresCreate},
		{name: "everything", container: true, volume: true, password: true, want: postgresStart},
		{name: "container removed, volume kept", volume: true, password: true, want: postgresRun},
		{name: "volume removed, password kept", password: true, want: postgresRun},
		{name: "password lost, volume kept", volume: true, fails: true},
		{name: "password lost, container kept", container: true, volume: true, fails: true},
	} {
		step, err := postgresPlan(c.container, c.volume, c.password, opts, "pg.password")
		if c.fails != (err != nil) || (!c.fails && step != c.want) {
			t.Errorf("%s: step %v, error %v", c.name, step, err)
		}
	}
}

func TestOnlyTheFirstServerListensOnIroh(t *testing.T) {
	first, second := newServer(1, "/ha/server-1"), newServer(2, "/ha/server-2")
	for _, c := range []struct {
		s    *server
		iroh bool
		want string
	}{
		{first, true, "unix:///ha/server-1/server.sock,iroh://"},
		{second, true, "unix:///ha/server-2/server.sock"},
		{first, false, "unix:///ha/server-1/server.sock"},
	} {
		if got := listen(c.s, c.iroh); got != c.want {
			t.Errorf("listen(%s, %t) = %q, want %q", c.s.name(), c.iroh, got, c.want)
		}
	}
}
