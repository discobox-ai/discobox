package server

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// captureLog sends the standard logger to a buffer for the test. Tests using
// it must not run in parallel.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	var buf syncBuffer
	previous, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previous)
		log.SetFlags(flags)
	})
	return &buf
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newTestHTTPServer is configured as Run configures its server.
func newTestHTTPServer() *http.Server {
	return &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       baseContext,
		ConnContext:       connContext,
	}
}

func TestSignalLogsWhichOneBeforeCancelling(t *testing.T) {
	logs := captureLog(t)
	signals := make(chan os.Signal, 1)
	ctx, stop := cancelOnSignal(context.Background(), signals, func(sig os.Signal) string { return describeSignal(sig, "linux", "") })
	defer stop()

	signals <- syscall.SIGTERM
	<-ctx.Done()

	// Logged before the cancel, so it precedes every "context canceled".
	if got, want := logs.String(), "shutting down: received SIGTERM\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
	if cause := context.Cause(ctx); cause == nil || cause.Error() != "received SIGTERM" {
		t.Fatalf("context.Cause = %v, want the signal", cause)
	}
}

func TestStoppedSignalContextLogsNothing(t *testing.T) {
	logs := captureLog(t)
	ctx, stop := cancelOnSignal(context.Background(), make(chan os.Signal), func(os.Signal) string { return "" })
	stop()
	<-ctx.Done()
	time.Sleep(10 * time.Millisecond)
	if got := logs.String(); got != "" {
		t.Fatalf("log = %q, want nothing for a stop that was no signal", got)
	}
}

func TestDescribeSignalNamesWindowsConsoleEvents(t *testing.T) {
	for _, tc := range []struct {
		sig   os.Signal
		goos  string
		event string
		want  string
	}{
		{os.Interrupt, "linux", "", "SIGINT"},
		{syscall.SIGTERM, "darwin", "", "SIGTERM"},
		{syscall.SIGTERM, "windows", "the user logged off", "SIGTERM (the user logged off)"},
		{os.Interrupt, "windows", "Ctrl+Break in the server's console", "SIGINT (Ctrl+Break in the server's console)"},
		// The console handler saw nothing (it could not be registered).
		{os.Interrupt, "windows", "", "SIGINT (Ctrl+C or Ctrl+Break in the server's console)"},
		{syscall.SIGTERM, "windows", "", "SIGTERM (the server's console was closed, the user logged off, or Windows is shutting down)"},
	} {
		if got := describeSignal(tc.sig, tc.goos, tc.event); got != tc.want {
			t.Errorf("describeSignal(%v, %s, %q) = %q, want %q", tc.sig, tc.goos, tc.event, got, tc.want)
		}
	}
}

// failingListener fails its first Accept as a listener that has gone wrong.
type failingListener struct {
	net.Listener
	once sync.Once
}

func (l *failingListener) Accept() (net.Conn, error) {
	var first bool
	l.once.Do(func() { first = true })
	if first {
		return nil, errors.New("accept: too many open files")
	}
	return l.Listener.Accept()
}

func TestServeErrorIsLoggedWhenItHappens(t *testing.T) {
	logs := captureLog(t)
	inner, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer inner.Close()
	httpServer := newTestHTTPServer()

	serving := &serveGroup{server: httpServer}
	serving.serve([]serverListener{{Listener: &failingListener{Listener: inner}, display: "http://example.test"}})
	err = serving.wait()
	if err == nil || !strings.Contains(err.Error(), "http://example.test: accept: too many open files") {
		t.Fatalf("serveGroup.wait() = %v, want the listener's error", err)
	}
	if want := "shutting down: listener http://example.test failed: accept: too many open files\n"; !strings.Contains(logs.String(), want) {
		t.Fatalf("log = %q, want %q", logs.String(), want)
	}
}
