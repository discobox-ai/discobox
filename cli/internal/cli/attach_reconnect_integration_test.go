package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/host"
	"github.com/discobox-ai/discobox/pkg/execstream/resume"
	"github.com/discobox-ai/discobox/pkg/wskeepalive"
)

// This test crosses the actual CLI websocket boundary. It deliberately drops
// the first upgraded connection, accepts input while the replacement handshake
// is held off, and verifies the shared host applies and echoes that input once.
func TestOpenReconnectingSandboxExecAttachPreservesInputAcrossWebSocketReplacement(t *testing.T) {
	applied := make(chan []byte, 4)
	server := newFakeExecAttachServer(t, func(stream *host.Stream, next frame.Frame) error {
		if next.Type != frame.Input {
			return fmt.Errorf("unexpected applied frame type %d", next.Type)
		}
		payload := append([]byte(nil), next.Payload...)
		applied <- payload
		// Produce output before Apply returns. This exercises output racing
		// ahead of the acknowledgement during the reconnect handshake.
		stream.Broadcast(frame.Stdout, append([]byte("echo:"), payload...))
		return nil
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	app := &App{serverURL: server.url, autoStart: autoStartServerFalse}
	events := make(chan resume.Event, 4)
	timings := make(chan resume.TimingEvent, 16)
	conn, err := app.openReconnectingSandboxExecAttach(ctx, "project-1", "sandbox-1", "exec-1", execAttachOptions{replay: true, event: func(event resume.Event) {
		events <- event
	}, timing: resume.TimingOptions{
		Observe:           func(event resume.TimingEvent) { timings <- event },
		HeartbeatInterval: 10 * time.Millisecond,
		HeartbeatTimeout:  time.Second,
	}})
	if err != nil {
		t.Fatal(err)
	}
	// Registered after the server's cleanup, so it runs first: the client
	// stops reconnecting before the server is closed and waited for.
	t.Cleanup(func() { _ = conn.Close() })

	firstPhysical := <-server.accepted
	readResult := make(chan frame.Frame, 1)
	readError := make(chan error, 1)
	go func() {
		next, err := conn.ReadFrame()
		if err != nil {
			readError <- err
			return
		}
		readResult <- next
	}()
	if err := firstPhysical.CloseNow(); err != nil {
		t.Fatal(err)
	}

	select {
	case event := <-events:
		if event.State != resume.ConnectionReconnecting {
			t.Fatalf("first connection event = %q, want reconnecting", event.State)
		}
	case <-ctx.Done():
		t.Fatal("client did not notice websocket loss")
	}
	if err := conn.WriteFrame(frame.Input, []byte("during-outage")); err != nil {
		t.Fatalf("write while disconnected: %v", err)
	}
	server.allowReplacements()

	select {
	case next := <-readResult:
		if next.Type != frame.Stdout || string(next.Payload) != "echo:during-outage" {
			t.Fatalf("reconnected output = %#v", next)
		}
	case err := <-readError:
		t.Fatalf("read after reconnect: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for reconnected output")
	}
	if got := string(<-applied); got != "during-outage" {
		t.Fatalf("applied input = %q, want during-outage", got)
	}
	select {
	case duplicate := <-applied:
		t.Fatalf("input was applied more than once: %q", duplicate)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case event := <-events:
		if event.State != resume.ConnectionReconnected {
			t.Fatalf("second connection event = %q, want reconnected", event.State)
		}
	case <-ctx.Done():
		t.Fatal("client did not report websocket reconnection")
	}
	replays := server.attachReplays()
	if len(replays) < 2 {
		t.Fatalf("attach requests = %d, want the first and its replacement", len(replays))
	}
	for _, replay := range replays[:2] {
		if !replay {
			t.Fatal("websocket replacement did not request terminal replay")
		}
	}
	if err := server.err(); err != nil {
		t.Fatalf("websocket test server: %v", err)
	}

	// Keep the websocket reader active while Ping waits for its Pong. Real
	// attach sessions continuously read output; this extra read recreates that
	// steady state after readResult consumed the first output frame.
	heartbeatReadDone := make(chan error, 1)
	go func() {
		_, err := conn.ReadFrame()
		heartbeatReadDone <- err
	}()
	var gotHeartbeat, gotInputAcknowledgement bool
	timingDeadline := time.After(time.Second)
	for !gotHeartbeat || !gotInputAcknowledgement {
		select {
		case event := <-timings:
			switch event.Source {
			case resume.TimingHeartbeat:
				gotHeartbeat = event.Err == nil && event.RoundTrip > 0
			case resume.TimingActionAcknowledgement:
				gotInputAcknowledgement = event.Input() && event.RoundTrip > 0
			}
		case <-timingDeadline:
			t.Fatalf("timing events: heartbeat=%t input acknowledgement=%t", gotHeartbeat, gotInputAcknowledgement)
		}
	}
}

func TestAttachWebSocketKeepaliveClosesUnresponsivePeerAndUnblocksRead(t *testing.T) {
	releaseServer := make(chan struct{})
	serverSocket := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		serverSocket <- socket
		// Deliberately never read: control frames are not processed and the
		// client's Ping cannot receive a Pong.
		<-releaseServer
		_ = socket.CloseNow()
	}))
	defer server.Close()
	defer close(releaseServer)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	socket, response, err := websocket.Dial(ctx, "ws"+server.URL[len("http"):], nil)
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	<-serverSocket
	frames := newWebsocketAttachFrames(ctx, socket, wskeepalive.NewWatch())

	readDone := make(chan error, 1)
	go func() {
		_, err := frames.ReadFrame()
		readDone <- err
	}()
	pingDone := make(chan error, 1)
	go func() {
		err := frames.watch.Keepalive(ctx, socket, 10*time.Millisecond, 30*time.Millisecond)
		if err != nil {
			_ = frames.Close()
		}
		pingDone <- err
	}()

	select {
	case err := <-pingDone:
		if err == nil {
			t.Fatal("keepalive returned nil for an unresponsive websocket peer")
		}
	case <-ctx.Done():
		t.Fatal("keepalive did not detect the unresponsive websocket peer")
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("blocked websocket read returned nil after keepalive failure")
		}
	case <-ctx.Done():
		t.Fatal("keepalive failure did not unblock the websocket read")
	}
}

// A paused stdout consumer stops the attach session from reading frames. The
// server is alive and answering pings the whole time, so the keepalive must not
// call it dead just because the client is not reading.
func TestAttachWebSocketKeepaliveSurvivesPausedReader(t *testing.T) {
	releaseServer := make(chan struct{})
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		// The server reads continuously, so it answers every ping.
		ctx := socket.CloseRead(r.Context())
		// Output is waiting for the client, as an exec's would be.
		_ = socket.Write(ctx, websocket.MessageBinary, []byte("output"))
		select {
		case <-releaseServer:
		case <-ctx.Done():
		}
		_ = socket.CloseNow()
	}))
	defer server.Close()
	defer close(releaseServer)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	socket, response, err := websocket.Dial(ctx, "ws"+server.URL[len("http"):], nil)
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	frames := newWebsocketAttachFrames(ctx, socket, wskeepalive.NewWatch())

	// No one reads the client's socket: the output consumer is paused.
	pingCtx, stopPing := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stopPing()
	if err := frames.watch.Keepalive(pingCtx, socket, 10*time.Millisecond, 30*time.Millisecond); err != nil {
		t.Fatalf("keepalive declared a live peer dead while output delivery was paused: %v", err)
	}
}

// fillAttachInput writes input frames until one stays blocked: the server has
// stopped reading, as the sandbox agent does while the command is not reading
// its stdin, and the client's write now holds the websocket's one writer. It
// returns that write's result. The write can still finish later, and the
// input is then no longer backed up: a write pending 200ms may only have been
// slow (a loaded -race runner), or the kernel may take more bytes for a peer
// that never reads. A test checks the write is still pending once it has
// asserted on a backed-up end.
func fillAttachInput(t *testing.T, frames *websocketAttachFrames) <-chan error {
	t.Helper()
	chunk := make([]byte, 64*1024)
	for {
		done := make(chan error, 1)
		go func() { done <- frames.WriteFrame(frame.Input, chunk) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("input write failed before backing up: %v", err)
			}
		case <-time.After(200 * time.Millisecond):
			return done
		}
	}
}

// stillBackedUp reports whether the input write fillAttachInput left blocked
// is still pending. One that finished without an error was only slow or let
// through, and the window proved nothing; one that failed is a failure.
func stillBackedUp(t *testing.T, pending <-chan error) bool {
	t.Helper()
	select {
	case err := <-pending:
		if err != nil {
			t.Fatalf("backed-up input write failed: %v", err)
		}
		return false
	default:
		return true
	}
}

// The command is not reading its stdin, so the server stops reading the
// socket and the client's input write blocks holding the writer. The server is
// alive; the keepalive's own ping, which cannot take the writer, must not call
// it dead.
//
// The claim holds only while the input stays backed up. A blocked write that
// finishes during the window (fillAttachInput) leaves the client idle, and a ping then unanswered
// by a server that never reads is the keepalive's designed verdict, not this
// test's failure: such a window proves nothing, and the test tries again on a
// fresh connection until one window stays backed up throughout.
func TestAttachWebSocketKeepaliveSurvivesBackedUpInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			t.Fatalf("input never stayed backed up through a keepalive window in %d attempts", attempt-1)
		}
		backedUp, probeErr, keepaliveErr := keepaliveBehindBackedUpInput(ctx, t)
		if !backedUp {
			t.Logf("attempt %d: the blocked input write finished during the window; trying again", attempt)
			continue
		}
		// A timing probe sends no ping behind the blocked write either.
		if !errors.Is(probeErr, execstream.ErrProbeSkipped) {
			t.Fatalf("probe while input was backed up: %v, want %v", probeErr, execstream.ErrProbeSkipped)
		}
		if keepaliveErr != nil {
			t.Fatalf("keepalive declared a live peer dead while its input was backed up: %v", keepaliveErr)
		}
		return
	}
}

// keepaliveBehindBackedUpInput backs up a fresh attach's input against a
// server that never reads, then runs a timing probe and the keepalive for a
// window. backedUp reports whether the blocked input write was still pending
// when the whole window ended, so the results describe a backed-up end.
func keepaliveBehindBackedUpInput(ctx context.Context, t *testing.T) (backedUp bool, probeErr, keepaliveErr error) {
	t.Helper()
	releaseServer := make(chan struct{})
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		// Never reads: the command is not taking its input.
		<-releaseServer
		_ = socket.CloseNow()
	}))
	defer server.Close()
	defer close(releaseServer)

	socket, response, err := websocket.Dial(ctx, "ws"+server.URL[len("http"):], nil)
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	frames := newWebsocketAttachFrames(ctx, socket, wskeepalive.NewWatch())

	// The session's read waits the whole time, as it does behind an exec.
	go func() { _, _ = frames.ReadFrame() }()
	pending := fillAttachInput(t, frames)

	probeErr = frames.Probe(ctx)
	pingCtx, stopPing := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stopPing()
	keepaliveErr = frames.watch.Keepalive(pingCtx, socket, 10*time.Millisecond, 30*time.Millisecond)
	if ctx.Err() != nil {
		// The test's deadline cut the window short.
		return false, probeErr, keepaliveErr
	}
	return stillBackedUp(t, pending), probeErr, keepaliveErr
}

// The server pings the client while the client's input is backed up behind a
// command not reading it. The client's automatic pong cannot take the writer
// held by that input write, and must not end the attach. As above, a window
// whose input write finished proves nothing (the pong was simply sent), and
// the test tries again on a fresh attach.
func TestAttachWebSocketServerPingSurvivesBackedUpInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Every attempt there finished its write within the pong's five
		// seconds (eight in a row on CI, #2391): Windows keeps taking loopback
		// bytes for a peer that never reads, so no attempt can count.
		t.Skip("a loopback write does not stay blocked for five seconds on Windows")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			t.Fatalf("input never stayed backed up through the server's ping in %d attempts", attempt-1)
		}
		if serverPingBehindBackedUpInput(ctx, t) {
			return
		}
		t.Logf("attempt %d: the blocked input write finished before the pong's writer deadline; trying again", attempt)
	}
}

// serverPingBehindBackedUpInput has the server ping a fresh attach whose input
// is backed up, checks the attach read outlives the automatic pong's five
// seconds, then lets the server read again. It reports whether the blocked
// input write was still pending when those five seconds ended, so the attempt
// tested a pong behind it.
func serverPingBehindBackedUpInput(ctx context.Context, t *testing.T) (backedUp bool) {
	t.Helper()
	ping := make(chan struct{})
	resumeReading := make(chan struct{})
	attemptDone := make(chan struct{}) // releases a server left waiting by an attempt that proved nothing
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		select {
		case <-ping:
		case <-attemptDone:
			return
		}
		pingCtx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
		_ = socket.Ping(pingCtx) // the pong is never read: the server is not reading
		cancel()
		select {
		case <-resumeReading:
		case <-attemptDone:
			return
		}
		// The command takes its input again, and writes some output.
		conn := websocket.NetConn(r.Context(), socket, websocket.MessageBinary)
		drained := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, conn)
			close(drained)
		}()
		_ = frame.Write(conn, frame.Stdout, []byte("output"))
		<-drained
	}))
	defer server.Close()
	defer close(attemptDone)

	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	conn, err := app.openSandboxExecAttach(ctx, "project-1", "sandbox-1", "exec-1", false)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	frames := conn.(*websocketAttachFrames)

	read := make(chan error, 1)
	go func() {
		next, err := frames.ReadFrame()
		if err == nil && string(next.Payload) != "output" {
			err = fmt.Errorf("read %q, want output", next.Payload)
		}
		read <- err
	}()
	pending := fillAttachInput(t, frames)
	close(ping)

	// coder/websocket gives the automatic pong 5s to take the writer.
	select {
	case err := <-read:
		if stillBackedUp(t, pending) {
			t.Fatalf("attach read ended while input was backed up: %v", err)
		}
		return false
	case <-time.After(6 * time.Second):
	}
	if !stillBackedUp(t, pending) {
		return false
	}
	close(resumeReading)
	if err := <-read; err != nil {
		t.Fatalf("attach read after input drained: %v", err)
	}
	return true
}
