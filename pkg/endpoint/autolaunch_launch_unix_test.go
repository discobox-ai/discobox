//go:build !windows

package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/health"
)

// A server that dies on startup used to be invisible: its output went nowhere,
// so the only symptom was a caller waiting out its timeout against a socket
// nothing had bound. That is exactly how `discobox server` — a command that no
// longer existed — failed for every user without saying so once.
//
// It is also reported as soon as the process is gone rather than at the start
// timeout. A server that refuses to start — a Windows host with no WSL
// Containers, a project with no harness — exits in milliseconds with its
// explanation already in the log, and spending ten more seconds on it delays
// every command that autolaunches after it.
func TestEnsureRunningReportsWhyTheServerDied(t *testing.T) {
	socket := testSocketPath(t)
	// No systemd-run or systemctl on this PATH, so the launch is the direct
	// one: a server started as a user service belongs to the service manager
	// and this process has no handle on it, which is a different path with a
	// different report. The command below is absolute and runs regardless.
	t.Setenv("PATH", t.TempDir())
	opts := LaunchOptions{
		Endpoint: "unix://" + socket,
		LogPath:  filepath.Join(t.TempDir(), "server.log"),
		Command:  staticCommand("/bin/sh", "-c", `echo 'unknown command "server" for "discobox"' >&2; exit 1`),
		// Generous, as it is in production. The point of the test is that this
		// is not what bounds the wait.
		StartTimeout:  30 * time.Second,
		ProbeInterval: 20 * time.Millisecond,
		ProbeTimeout:  100 * time.Millisecond,
	}

	start := time.Now()
	_, err := EnsureRunning(context.Background(), opts)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "exited during startup") {
		t.Fatalf("error %q does not say the server exited", err)
	}
	if !strings.Contains(err.Error(), `unknown command "server"`) {
		t.Fatalf("error %q does not carry what the server said", err)
	}
	if !strings.Contains(err.Error(), opts.LogPath) {
		t.Fatalf("error %q does not say where the rest of the log is", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("waited %s, want the wait to end with the process rather than at the start timeout", elapsed)
	}
}

// The log outlives the launch that wrote it: a server that died and was
// restarted by the next command would otherwise take its own explanation with
// it. Each launch is still reported on its own, from its banner down.
func TestEnsureRunningKeepsEarlierLaunchesInTheLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "server.log")
	launch := func(message string) {
		opts := LaunchOptions{
			Endpoint:      "unix://" + testSocketPath(t),
			LogPath:       logPath,
			Command:       staticCommand("/bin/sh", "-c", "echo "+message+" >&2; exit 1"),
			StartTimeout:  500 * time.Millisecond,
			ProbeInterval: 20 * time.Millisecond,
			ProbeTimeout:  100 * time.Millisecond,
		}
		_, err := EnsureRunning(context.Background(), opts)
		if err == nil {
			t.Fatal("expected an error")
		}
		if !strings.Contains(err.Error(), message) {
			t.Fatalf("error %q does not carry this launch's output", err)
		}
		// The launch before this one is not what failed now, so it is not what
		// the error reports.
		if message == "second-launch" && strings.Contains(err.Error(), "first-launch") {
			t.Fatalf("error %q carries an earlier launch's output", err)
		}
	}
	launch("first-launch")
	launch("second-launch")

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first-launch", "second-launch"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("log %q lost %q", data, want)
		}
	}
	if got := strings.Count(string(data), serverLogBanner); got != 2 {
		t.Fatalf("log has %d launch banners, want 2", got)
	}
}

// A server that is still starting is waited on, not raced. Launching a second
// one alongside it is how a slow first run turned into two servers fighting
// over the same data directory.
func TestEnsureRunningWaitsOutAStartingServer(t *testing.T) {
	socket := testSocketPath(t)
	endpointURL := "unix://" + socket
	listener, _, cleanup, err := Listen(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	var probes atomic.Int32
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// Ready only once it has been asked a few times, so the wait is
			// exercised rather than satisfied by the first probe.
			if probes.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				writeStatus(t, w, health.Status{Status: health.StatusStarting, Phase: "migrating the database"})
				return
			}
			writeStatus(t, w, health.Status{Status: health.StatusReady, Warnings: []string{"Docker fallback"}})
		}),
	}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()

	var phases []string
	var warnings []string
	opts := LaunchOptions{
		Endpoint:      endpointURL,
		LogPath:       filepath.Join(t.TempDir(), "server.log"),
		Command:       staticCommand("/bin/sh", "-c", "exit 7"), // must never run
		ProbeInterval: 10 * time.Millisecond,
		ProbeTimeout:  time.Second,
		ReadyTimeout:  10 * time.Second,
		OnProgress: func(s health.Status) {
			if s.Starting() {
				phases = append(phases, s.Phase)
			}
			warnings = append(warnings, s.Warnings...)
		},
	}
	started, err := EnsureRunning(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	// It waited on the server that was already there rather than starting one.
	if started {
		t.Fatal("EnsureRunning reported starting a server that was already running")
	}
	if len(phases) != 1 || phases[0] != "migrating the database" {
		t.Fatalf("phases = %v, want the starting phase reported exactly once", phases)
	}
	if len(warnings) != 1 || warnings[0] != "Docker fallback" {
		t.Fatalf("ready warning lost: %q", warnings)
	}
}

// The other half of waiting one out: a server that answers "starting" and then
// stops answering has exited, because a server holds its listeners from before
// it opens the database until the process ends. Waiting out the ready deadline
// for a process that is gone is five minutes of a status line saying the step
// it died on — which is exactly what a server that refuses to start without a
// harness would have looked like.
func TestEnsureRunningReportsAServerThatDiedWhileStarting(t *testing.T) {
	socket := testSocketPath(t)
	endpointURL := "unix://" + socket
	listener, _, cleanup, err := Listen(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	var probes atomic.Int32
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			writeStatus(t, w, health.Status{
				Status: health.StatusStarting,
				Phase:  "checking the built-in harnesses",
			})
			probes.Add(1)
		}),
	}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()

	opts := LaunchOptions{
		Endpoint:      endpointURL,
		LogPath:       filepath.Join(t.TempDir(), "server.log"),
		Command:       staticCommand("/bin/sh", "-c", "exit 7"), // must never run
		ProbeInterval: 10 * time.Millisecond,
		ProbeTimeout:  time.Second,
		// Generous, as it is in production. The point of the test is that this
		// is not what bounds the wait.
		ReadyTimeout: 30 * time.Second,
	}
	// Answer a few probes, then stop listening the way an exiting process does.
	go func() {
		for probes.Load() < 2 {
			time.Sleep(5 * time.Millisecond)
		}
		_ = server.Close()
		cleanup()
	}()

	start := time.Now()
	_, err = EnsureRunning(context.Background(), opts)
	if err == nil {
		t.Fatal("expected an error for a server that stopped while starting")
	}
	if !strings.Contains(err.Error(), "stopped while starting") {
		t.Fatalf("error %q does not say the server stopped while starting", err)
	}
	if !strings.Contains(err.Error(), "checking the built-in harnesses") {
		t.Fatalf("error %q does not name the step it stopped on", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("waited %s, want the wait to end with the server rather than at the ready deadline", elapsed)
	}
}

// An already-ready server needs neither a launch nor a wait.
func TestEnsureRunningAcceptsAServerWithNoStatusBody(t *testing.T) {
	socket := testSocketPath(t)
	endpointURL := "unix://" + socket
	listener, _, cleanup, err := Listen(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		// No body at all: an older server, or a proxy answering the probe.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
	}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()

	opts := LaunchOptions{
		Endpoint:     endpointURL,
		LogPath:      filepath.Join(t.TempDir(), "server.log"),
		Command:      staticCommand("/bin/sh", "-c", "exit 7"), // must never run
		ProbeTimeout: time.Second,
	}
	started, err := EnsureRunning(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if started {
		t.Fatal("EnsureRunning reported starting a server that was already running")
	}
}

func TestEnsureRunningReplacesAnOlderServer(t *testing.T) {
	socket := testSocketPath(t)
	endpointURL := "unix://" + socket
	listener, _, cleanup, err := Listen(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	var shutdownAsked atomic.Bool
	var shutdownReported atomic.Bool
	var launchReported bool
	var oldServer *http.Server
	oldServer = &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusServiceUnavailable)
				writeStatus(t, w, health.Status{Status: health.StatusStarting, Phase: "stuck", Version: "v0.5.0"})
			case "/shutdown":
				if !shutdownReported.Load() {
					t.Error("shutdown began before progress was reported")
				}
				if reason := r.Header.Get(ShutdownReasonHeader); !strings.Contains(reason, "is replacing this older server with version ") {
					t.Errorf("%s = %q, want it to say a CLI is replacing the server", ShutdownReasonHeader, reason)
				}
				shutdownAsked.Store(true)
				w.WriteHeader(http.StatusAccepted)
				// Shutdown, as the real server does: Close can cut this
				// connection before the buffered 202 is flushed, and the
				// client reads EOF.
				go func() { _ = oldServer.Shutdown(context.Background()) }()
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = oldServer.Serve(listener) }()

	t.Setenv("PATH", t.TempDir()) // force the directly launched process path
	opts := LaunchOptions{
		Endpoint: endpointURL,
		LogPath:  filepath.Join(t.TempDir(), "server.log"),
		// Resolving is where a new version downloads its server and images, so
		// it has to happen while the older server is still up: resolved after
		// the shutdown, the user would have no server for the whole download.
		Command: func(ctx context.Context) (Command, error) {
			if shutdownAsked.Load() {
				t.Error("the command was resolved after the older server had been asked to stop")
			}
			return staticCommand(os.Args[0], "-test.run=^TestAutolaunchReplacementHelper$")(ctx)
		},
		Env: []string{
			"DISCOBOX_TEST_SERVER_ENDPOINT=" + endpointURL,
			"DISCOBOX_TEST_SERVER_DELAY=150ms",
		},
		ExpectedVersion: "v0.5.1",
		OnProgress: func(status health.Status) {
			switch status.Phase {
			case "stopping the older server":
				shutdownReported.Store(true)
			case "launching the server":
				launchReported = true
			}
		},
		// The replacement can wait behind the old server's data-directory lock
		// after its listener is gone. Prove that transition gets ReadyTimeout,
		// not this ordinary never-bound-child deadline.
		StartTimeout:  50 * time.Millisecond,
		ReadyTimeout:  5 * time.Second,
		ProbeInterval: 20 * time.Millisecond,
		ProbeTimeout:  time.Second,
	}
	started, err := EnsureRunning(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Fatal("EnsureRunning did not replace the older server")
	}
	if !launchReported {
		t.Error("replacement launch was silent")
	}

	baseURL, client, err := HTTPClient(mustParse(t, endpointURL), nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/shutdown", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

// TestAutolaunchReplacementHelper is re-executed as the replacement server by
// TestEnsureRunningReplacesAnOlderServer.
func TestAutolaunchReplacementHelper(t *testing.T) {
	endpointURL := os.Getenv("DISCOBOX_TEST_SERVER_ENDPOINT")
	if endpointURL == "" {
		t.Skip("helper process")
	}
	if delay, err := time.ParseDuration(os.Getenv("DISCOBOX_TEST_SERVER_DELAY")); err == nil {
		time.Sleep(delay)
	}
	listener, _, cleanup, err := Listen(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	done := make(chan struct{})
	var server *http.Server
	server = &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				writeStatus(t, w, health.Status{Status: health.StatusReady, Version: "v0.5.1", Warnings: []string{"Docker fallback"}})
			case "/shutdown":
				w.WriteHeader(http.StatusAccepted)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					_ = server.Shutdown(ctx)
					close(done)
				}()
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = server.Serve(listener) }()
	<-done
}

func writeStatus(t *testing.T, w http.ResponseWriter, status health.Status) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(status); err != nil {
		t.Errorf("encode status: %v", err)
	}
}

// A server may finish initialization before the launcher's first successful
// probe. Its ready response must still deliver the first-start warning.
func TestEnsureRunningReportsWarningsOnFirstReadyProbe(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	endpointURL := "unix://" + testSocketPath(t)
	var warnings []string
	started, err := EnsureRunning(t.Context(), LaunchOptions{
		Endpoint:   endpointURL,
		LogPath:    filepath.Join(t.TempDir(), "server.log"),
		Command:    staticCommand(os.Args[0], "-test.run=^TestAutolaunchReplacementHelper$"),
		Env:        []string{"DISCOBOX_TEST_SERVER_ENDPOINT=" + endpointURL},
		OnProgress: func(s health.Status) { warnings = append(warnings, s.Warnings...) },
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := Parse(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	baseURL, client, err := HTTPClient(target, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/shutdown", nil)
		if err != nil {
			t.Error(err)
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		_ = resp.Body.Close()
	}()
	if !started || len(warnings) != 1 || warnings[0] != "Docker fallback" {
		t.Fatalf("started=%t warnings=%q", started, warnings)
	}
	warnings = nil
	if started, err := EnsureRunning(t.Context(), LaunchOptions{Endpoint: endpointURL, OnProgress: func(s health.Status) { warnings = append(warnings, s.Warnings...) }}); err != nil || started || len(warnings) != 0 {
		t.Fatalf("already running: started=%t warnings=%q err=%v", started, warnings, err)
	}
}

// A socket something listens on but nobody answers is a server too busy to
// answer, not an absent one; a socket path nothing listens on is absent, and
// says so at once rather than after the probe timeout, so a cold start waits
// for nothing.
func TestProbeTellsABusySocketFromAnEmptyOne(t *testing.T) {
	socket := testSocketPath(t)
	opts := LaunchOptions{Endpoint: "unix://" + socket, ProbeTimeout: 200 * time.Millisecond}

	start := time.Now()
	_, err := probeEndpoint(context.Background(), opts)
	if err == nil || errors.Is(err, errProbeUnanswered) || !isProbeConnectionError(err) {
		t.Fatalf("probe of a missing socket = %v, want no server", err)
	}
	if elapsed := time.Since(start); elapsed >= opts.ProbeTimeout {
		t.Fatalf("probe of a missing socket took %s, want it refused at once", elapsed)
	}

	// Accepts, and never answers.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 4)
	go func() {
		defer close(accepted)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	_, err = probeEndpoint(context.Background(), opts)
	if !errors.Is(err, errProbeUnanswered) || isProbeConnectionError(err) {
		t.Fatalf("probe of a busy socket = %v, want a server too busy to answer", err)
	}

	// Left behind by a server that is gone: refused, so absent.
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = listener.Close()
	for conn := range accepted {
		_ = conn.Close()
	}
	_, err = probeEndpoint(context.Background(), opts)
	if err == nil || errors.Is(err, errProbeUnanswered) || !isProbeConnectionError(err) {
		t.Fatalf("probe of a stale socket = %v, want no server", err)
	}
}

// A launched server that cannot listen yet because another server still holds
// the data directory — one just told to shut down, stopping its pools — says
// so through its wait record. That is a live server with a reason, not one
// that never came up: the launcher shows the wait and sits it out past the
// start timeout until the server listens (#1884).
func TestEnsureRunningWaitsOutAServerWaitingForTheDataDirectory(t *testing.T) {
	socket := testSocketPath(t)
	endpointURL := "unix://" + socket
	t.Setenv("PATH", t.TempDir()) // the direct launch, as above
	const phase = "waiting for another discobox-server (pid 4321) to finish stopping"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // and with it the stand-in server below
	const startTimeout = 300 * time.Millisecond
	opts := LaunchOptions{
		Endpoint: endpointURL,
		LogPath:  filepath.Join(t.TempDir(), "server.log"),
		// Stands in for a server waiting on the lock: it reports the wait, and
		// stays alive while it waits.
		Command:       staticCommand("/bin/sh", "-c", `printf '%s' '`+phase+`' > "$`+StartupWaitFileEnv+`"; exec /bin/sleep 30`),
		StartTimeout:  startTimeout,
		ReadyTimeout:  10 * time.Second,
		ProbeInterval: 20 * time.Millisecond,
		ProbeTimeout:  100 * time.Millisecond,
	}
	var phases []string
	opts.OnProgress = func(s health.Status) {
		if s.Starting() {
			phases = append(phases, s.Phase)
		}
	}
	// The lock comes free well past the start timeout, and the server binds.
	go func() {
		time.Sleep(6 * startTimeout)
		listener, _, cleanup, err := Listen(endpointURL)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(cleanup)
		server := &http.Server{
			ReadHeaderTimeout: 5 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeStatus(t, w, health.Status{Status: health.StatusReady})
			}),
		}
		t.Cleanup(func() { _ = server.Close() })
		go func() { _ = server.Serve(listener) }()
	}()

	started, err := EnsureRunning(ctx, opts)
	if err != nil {
		t.Fatalf("a server waiting for the data directory was given up on: %v", err)
	}
	if !started {
		t.Fatal("EnsureRunning did not report the launch")
	}
	if !slices.Contains(phases, phase) {
		t.Fatalf("phases = %q, want the server's wait shown", phases)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(opts.LogPath), ".server-start-wait-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("wait record leaked: %v %v", files, err)
	}
}
