package execs

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/discobox-ai/x/shorttmp"

	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/host"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
	"github.com/discobox-ai/discobox/pkg/execstream/resume"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// An ended run's output can still be on its way: a connection not yet past its
// snapshot has said nothing, which is not the same as having no more to say.
func TestDrainWaitsForAConnectionStillStarting(t *testing.T) {
	a := &rexAttach{ctx: context.Background()}
	feed := &rexFeed{done: make(chan struct{})}
	const starting = 3 * rexQuiet
	time.AfterFunc(starting, func() { feed.outputAt.Store(time.Now().UnixNano()) })
	began := time.Now()
	a.drain(feed)
	if waited := time.Since(began); waited < starting+rexQuiet {
		t.Errorf("drained after %v, before the connection's output", waited)
	}
}

// Input reaches rex as whole characters, and a rex error leaves the client's
// attach up: what did not reach rex is sent again, and what may have is not.
func TestRexAttachInput(t *testing.T) {
	rex := &fakeRex{ready: true}
	manager, _ := newRexManager(t, rex)
	exec := startRex(t, manager)
	attach := manager.newRexAttach(t.Context(), testCaller, exec)
	defer attach.close()
	attach.awaitRun()

	typed := func(payload string) error { return attach.input([]byte(payload)) }
	// A character split between two frames is typed once it is whole.
	for _, payload := range []string{"a\xc3", "\xa9b"} {
		if err := typed(payload); err != nil {
			t.Fatal(err)
		}
	}

	rex.writeErrs = []error{fmt.Errorf("no session: %w", rexexec.ErrNotUp)}
	if err := typed("\xc3"); err != nil {
		t.Fatal(err)
	}
	if err := typed("\xa9"); !errors.Is(err, host.ErrRetry) {
		t.Fatalf("input that did not reach rex: %v", err)
	}
	// The client sends the frame again, and finds the held byte.
	if err := typed("\xa9"); err != nil {
		t.Fatal(err)
	}

	// One that may have reached rex is sent again too: it is unacknowledged.
	rex.writeErrs = []error{errors.New("rex block.terminal: connection lost")}
	if err := typed("maybe"); !errors.Is(err, host.ErrRetry) {
		t.Fatalf("input that may have reached rex: %v", err)
	}
	if err := typed("maybe"); err != nil {
		t.Fatal(err)
	}
	// A fault of rex's own may pass, so that is sent again as well.
	rex.writeErrs = []error{&rexexec.Error{Code: "internal", Status: 500}}
	if err := typed("faulted"); !errors.Is(err, host.ErrRetry) {
		t.Fatalf("input rex faulted on: %v", err)
	}
	if err := typed("faulted"); err != nil {
		t.Fatal(err)
	}
	// One rex refused would be refused again: it is not left to be resent.
	rex.writeErrs = []error{&rexexec.Error{Code: "bad_request", Status: 400}}
	if err := typed("refused"); err == nil || errors.Is(err, host.ErrRetry) {
		t.Fatalf("input rex refused: %v", err)
	}
	if want := []string{"a", "éb", "é", "maybe", "faulted"}; !slices.Equal(rex.written, want) {
		t.Fatalf("written %q, want %q", rex.written, want)
	}
}

// An attach is fed by a data connection of its own, opened again after a
// failure, and opened by the attach when the launch's never arrives.
func TestRexAttachOpensData(t *testing.T) {
	t.Run("after a failure", func(t *testing.T) {
		rex := &fakeRex{ready: true}
		open := fakeData(t)
		var failed atomic.Bool
		rex.open = func(ctx context.Context, ref rexexec.RunRef) (*rexexec.RunData, error) {
			if failed.CompareAndSwap(false, true) {
				return nil, errors.New("rex refused")
			}
			return open(ctx, ref)
		}
		manager, _ := newRexManager(t, rex)
		client := dialRexAttach(t, manager, startRex(t, manager), false)
		client.await(t, fakeDataOutput)
	})
	// An attach made before the start is fed by the stream the launch opens
	// for it, and opens its own only if that never arrives.
	for name, delivered := range map[string]bool{"from the launch's": true, "without the launch's": false} {
		t.Run(name, func(t *testing.T) {
			open := fakeData(t)
			var opened atomic.Int32
			rex := &fakeRex{ready: true, launched: make(chan rexexec.DataBlock, 1)}
			rex.open = func(ctx context.Context, ref rexexec.RunRef) (*rexexec.RunData, error) {
				opened.Add(1)
				return open(ctx, ref)
			}
			manager, _ := newRexManager(t, rex)
			created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
			if err != nil {
				t.Fatal(err)
			}
			// With replay, as `discobox attach` does: a stream fed since the
			// start needs no repaint as the client joins.
			client := dialRexAttach(t, manager, created, true)
			if delivered {
				stream, err := open(t.Context(), rexexec.RunRef{Block: "block"})
				if err != nil {
					t.Fatal(err)
				}
				rex.launched <- rexexec.DataBlock{Block: "block", Stream: stream}
			}
			if _, err := manager.Start(t.Context(), testCaller, created.ID); err != nil {
				t.Fatal(err)
			}
			client.await(t, fakeDataOutput)
			if got := opened.Load(); (got == 0) != delivered {
				t.Errorf("opened %d data connections", got)
			}
		})
	}
}

// A signal that fails leaves the attach up, and input it could not type is left
// for the client to send again.
func TestRexAttachFailures(t *testing.T) {
	t.Run("a signal that fails", func(t *testing.T) {
		rex := &fakeRex{ready: true, signalErr: errors.New("the launcher is gone")}
		manager, _ := newRexManager(t, rex)
		attach := manager.newRexAttach(t.Context(), testCaller, startRex(t, manager))
		defer attach.close()
		attach.awaitRun()
		if err := attach.signal("INT"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("before the run has started", func(t *testing.T) {
		manager, _ := newRexManager(t, &fakeRex{ready: true})
		created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
		if err != nil {
			t.Fatal(err)
		}
		attach := manager.newRexAttach(t.Context(), testCaller, created)
		defer attach.close()
		// The wait for the start ends with the attach, as it does on time.
		attach.cancel()
		if err := attach.input([]byte("x")); !errors.Is(err, host.ErrRetry) {
			t.Errorf("input: %v", err)
		}
		if err := attach.signal("INT"); !errors.Is(err, host.ErrRetry) {
			t.Errorf("signal: %v", err)
		}
	})
	t.Run("part of the input", func(t *testing.T) {
		rex := &fakeRex{ready: true, writeErrs: []error{nil, rexexec.ErrNotUp}}
		manager, _ := newRexManager(t, rex)
		attach := manager.newRexAttach(t.Context(), testCaller, startRex(t, manager))
		defer attach.close()
		attach.awaitRun()
		// The frame sent again does not type its first chunk twice.
		first := strings.Repeat("a", rexInputChunk)
		if err := attach.input([]byte(first + "rest")); !errors.Is(err, host.ErrRetry) {
			t.Fatal(err)
		}
		if err := attach.input([]byte(first + "rest")); err != nil {
			t.Fatal(err)
		}
		if len(rex.written) != 2 || rex.written[0] != first || rex.written[1] != "rest" {
			t.Fatalf("wrote %d chunks, the last %q", len(rex.written), rex.written[len(rex.written)-1])
		}
	})
}

// A run that ends under an attach ends the attach with its exit; one that is
// lost, deleted, or relaunched ends it with none, so the client reconnects to
// what the exec is now.
func TestRexAttachRunGoesAway(t *testing.T) {
	record := func(t *testing.T, m *Manager, id string, status Status) {
		t.Helper()
		exec, _ := m.readRuntime(id)
		exec.Status, exec.ExitedAt = status, ptrTime(time.Now())
		if err := writeRuntime(exec.RuntimePath, exec); err != nil {
			t.Fatal(err)
		}
	}
	for name, test := range map[string]struct {
		end  func(*testing.T, *Manager, string)
		exit bool
	}{
		"exited": {end: func(t *testing.T, m *Manager, id string) { record(t, m, id, StatusExited) }, exit: true},
		"lost":   {end: func(t *testing.T, m *Manager, id string) { record(t, m, id, StatusLost) }},
		"deleted": {end: func(t *testing.T, m *Manager, id string) {
			if err := m.Delete(t.Context(), testCaller, id); err != nil {
				t.Fatal(err)
			}
		}},
		"relaunched": {end: func(t *testing.T, m *Manager, id string) {
			record(t, m, id, StatusExited)
			if _, err := m.Relaunch(t.Context(), testCaller, RelaunchRequest{ID: id}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			rex := &fakeRex{ready: true, open: fakeData(t), done: make(chan struct{})}
			manager, _ := newRexManager(t, rex)
			exec := startRex(t, manager)
			client := dialRexAttach(t, manager, exec, false)
			client.await(t, fakeDataOutput)
			test.end(t, manager, exec.ID)
			close(rex.done)
			select {
			case <-client.closed:
			case <-time.After(10 * time.Second):
				t.Fatal("the attach did not end")
			}
			if exited := client.sent(frame.Exit) != ""; exited != test.exit {
				t.Errorf("sent an exit: %v", exited)
			}
			if got := client.sent(frame.Error); got != "" {
				t.Errorf("sent an error: %s", got)
			}
		})
	}
}

func startRex(t *testing.T, manager *Manager) Exec {
	t.Helper()
	created, err := manager.Create(t.Context(), testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(t.Context(), testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	return started
}

// awaitAttaches is for the attaches a test serves, which are waited for as it
// ends: one can still be keeping its run's state in a directory about to be
// removed. Ask before making the connections, so they are closed first.
func awaitAttaches(t *testing.T) *sync.WaitGroup {
	t.Helper()
	attaches := &sync.WaitGroup{}
	t.Cleanup(attaches.Wait)
	return attaches
}

// rexClient is the client's end of an attach: what it has been sent.
type rexClient struct {
	mu     sync.Mutex
	frames map[byte]string
	closed chan struct{}
}

func dialRexAttach(t *testing.T, manager *Manager, exec Exec, replay bool) *rexClient {
	t.Helper()
	attaches := awaitAttaches(t)
	conn, server := net.Pipe()
	t.Cleanup(func() { _ = conn.Close() })
	// Made before the client goes on, as one served over HTTP is.
	attach := manager.newRexAttach(t.Context(), testCaller, exec)
	attaches.Go(func() {
		defer attach.close()
		_ = attach.serve(shimruntime.FrameConn(server, bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))), replay)
	})
	if replay {
		go func() { _ = frame.Write(conn, frame.Ready, nil) }()
	}
	client := &rexClient{frames: map[byte]string{}, closed: make(chan struct{})}
	go func() {
		defer close(client.closed)
		for {
			next, err := frame.Read(conn)
			if err != nil {
				return
			}
			client.mu.Lock()
			client.frames[next.Type] += string(next.Payload)
			client.mu.Unlock()
		}
	}()
	return client
}

func (c *rexClient) sent(typ byte) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frames[typ]
}

func (c *rexClient) await(t *testing.T, output string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(c.sent(frame.Stdout), output); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in %q", output, c.sent(frame.Stdout))
		}
	}
}

const fakeDataOutput = "from the block"

// fakeData is a rex-server that only opens data connections: each sends a
// snapshot, then fakeDataOutput, and stays open.
func fakeData(t *testing.T) func(context.Context, rexexec.RunRef) (*rexexec.RunData, error) {
	t.Helper()
	snapshot, err := os.ReadFile("../rexexec/ghostsnp/testdata/rex-1.0.1.ghostsnp")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(shorttmp.Dir(t), "s.sock")
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: websocketProtocols(r)})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		if r.URL.Path == "/api/data" {
			welcome := make([]byte, 32)
			welcome[0] = 0x81
			for _, message := range [][]byte{welcome, snapshot, []byte(fakeDataOutput)} {
				if err := conn.Write(ctx, websocket.MessageBinary, message); err != nil {
					return
				}
			}
			_, _, _ = conn.Read(ctx)
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome"}`)); err != nil {
			return
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var request struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(data, &request); err != nil {
				return
			}
			answer := fmt.Sprintf(`{"type":"response","id":%q,"payload":{"ticket":"dGlja2V0"}}`, request.ID)
			if err := conn.Write(ctx, websocket.MessageText, []byte(answer)); err != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return func(ctx context.Context, ref rexexec.RunRef) (*rexexec.RunData, error) {
		return rexexec.OpenRunData(ctx, socket, "session", ref.Block)
	}
}

func websocketProtocols(r *http.Request) []string {
	return strings.Split(r.Header.Get("Sec-WebSocket-Protocol"), ",")
}

// Input whose write failed is unacknowledged: the client's own buffer sends it
// again over a new connection, and it is typed once.
func TestRexAttachResendsAFailedWrite(t *testing.T) {
	rex := &fakeRex{ready: true, writeErrs: []error{errors.New("rex block.terminal: connection lost")}}
	manager, _ := newRexManager(t, rex)
	exec := startRex(t, manager)
	attaches := awaitAttaches(t)
	dial := func(context.Context) (execstream.Conn, error) {
		client, server := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		attach := manager.newRexAttach(t.Context(), testCaller, exec)
		attaches.Go(func() {
			defer attach.close()
			_ = attach.serve(shimruntime.FrameConn(server, bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))), false)
		})
		return shimruntime.FrameConn(client, bufio.NewReadWriter(bufio.NewReader(client), bufio.NewWriter(client))), nil
	}
	physical, _ := dial(t.Context())
	conn, err := resume.New(t.Context(), physical, resume.Options{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	failed := make(chan error, 1)
	go func() {
		for {
			next, err := conn.ReadFrame()
			if err == nil && next.Type == frame.Error {
				err = errors.New(string(next.Payload))
			}
			if err != nil {
				failed <- err
				return
			}
		}
	}()
	if err := conn.WriteFrame(frame.Input, []byte("once")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		rex.mu.Lock()
		written := slices.Clone(rex.written)
		rex.mu.Unlock()
		if slices.Equal(written, []string{"once"}) {
			return
		}
		select {
		case err := <-failed:
			t.Fatalf("the attach ended: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("written %q", written)
		}
	}
}

// Input a client holds as unacknowledged across an agent restart reaches the
// program once, and what was acknowledged is not typed again: a restarted
// agent continues the host its client was resuming with.
func TestRexAttachResumesAcrossAnAgentRestart(t *testing.T) {
	// The second write fails, standing for one the restart cut off.
	rex := &fakeRex{ready: true, writeErrs: []error{nil, rexexec.ErrNotUp}}
	before, units := newRexManager(t, rex)
	exec := startRex(t, before)
	after, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace", RuntimeDir: before.runtimeDir, Units: units, Rex: rex,
	})
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	attaches := awaitAttaches(t)
	dial := func(context.Context) (execstream.Conn, error) {
		manager := before
		if dials.Add(1) > 1 {
			manager = after
		}
		client, server := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		attach := manager.newRexAttach(t.Context(), testCaller, exec)
		attaches.Go(func() {
			defer attach.close()
			_ = attach.serve(shimruntime.FrameConn(server, bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))), false)
		})
		return shimruntime.FrameConn(client, bufio.NewReadWriter(bufio.NewReader(client), bufio.NewWriter(client))), nil
	}
	physical, _ := dial(t.Context())
	conn, err := resume.New(t.Context(), physical, resume.Options{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		for {
			if _, err := conn.ReadFrame(); err != nil {
				return
			}
		}
	}()
	// The first frame ends with half a character, held over the restart.
	for _, payload := range []string{"one\xc3", "\xa9two"} {
		if err := conn.WriteFrame(frame.Input, []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"one", "étwo"}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		rex.mu.Lock()
		written := slices.Clone(rex.written)
		rex.mu.Unlock()
		// Acknowledged too: a frame is kept after rex has it.
		accepted, acknowledged := conn.Positions()
		if slices.Equal(written, want) && accepted == acknowledged {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("written %q, want %q; acknowledged %d of %d", written, want, acknowledged, accepted)
		}
	}
	// A run since replaced does not write over the current one's state.
	current, err := os.ReadFile(after.rexRunPath(exec.ID))
	if err != nil {
		t.Fatal(err)
	}
	after.loadRexRun(&rexRun{}, exec.ID, "replaced")
	if now, err := os.ReadFile(after.rexRunPath(exec.ID)); err != nil || string(now) != string(current) {
		t.Errorf("attach state after a replaced run's save: %s, %v", now, err)
	}
	// A save waits for a delete in progress, so none lands after it.
	record := after.lockRecord(exec.ID)
	saved := make(chan struct{})
	go func() {
		after.loadRexRun(&rexRun{}, exec.ID, unitBaseName(exec.Unit))
		close(saved)
	}()
	select {
	case <-saved:
		t.Error("saved without the record's lock")
	case <-time.After(100 * time.Millisecond):
	}
	record.Unlock()
	<-saved
	// State that cannot be read starts a new host over it.
	if err := os.WriteFile(after.rexRunPath(exec.ID), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	after.loadRexRun(&rexRun{}, exec.ID, unitBaseName(exec.Unit))
	var fresh rexRunState
	data, err := os.ReadFile(after.rexRunPath(exec.ID))
	if err == nil {
		err = json.Unmarshal(data, &fresh)
	}
	if err != nil || len(fresh.Resume.Instance) == 0 || len(fresh.Resume.Applied) != 0 {
		t.Errorf("state kept over a corrupt file: %s, %v", data, err)
	}
	if err := after.Delete(t.Context(), testCaller, exec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(after.rexRunPath(exec.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a deleted exec's attach state: %v", err)
	}
}

// An attach whose client has gone lets go of the client at once, whether or not
// its input has been released: a wait for a session ends with the attach, and a
// write rex has been sent is waited for whatever becomes of the attach.
func TestRexAttachEndsWhileItsInputIsWritten(t *testing.T) {
	for name, sent := range map[string]bool{"waiting for a session": false, "sent to rex": true} {
		t.Run(name, func(t *testing.T) {
			writing, release := make(chan struct{}), make(chan struct{})
			rex := &fakeRex{ready: true, writing: func(ctx context.Context) error {
				close(writing)
				if sent {
					ctx = context.WithoutCancel(ctx)
				}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			manager, _ := newRexManager(t, rex)
			exec := startRex(t, manager)
			attach := manager.newRexAttach(t.Context(), testCaller, exec)
			left := make(chan struct{})
			attach.left = func() { close(left) }
			client, server := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			served := make(chan struct{})
			go func() {
				defer close(served)
				defer attach.close()
				_ = attach.serve(shimruntime.FrameConn(server, bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))), false)
			}()
			go func() { _, _ = io.Copy(io.Discard, client) }()
			if err := frame.Write(client, frame.Input, []byte("x")); err != nil {
				t.Fatal(err)
			}
			<-writing
			for _, attacher := range attach.stream.Attachers() {
				attacher.Close()
			}
			<-left
			if current, _ := manager.Get(context.Background(), exec.ID); current.AttacherCount != 0 {
				t.Errorf("%d attachers counted after the client left", current.AttacherCount)
			}
			if sent {
				select {
				case <-served:
					t.Error("serve returned with a write still under way")
				default:
				}
				close(release)
			}
			select {
			case <-served:
			case <-time.After(rexAttachCall / 2):
				t.Fatal("the attach is over and its input still waits on rex")
			}
		})
	}
}

// A rex attach that agreed the in-band keepalive, served by Manager.Attach
// over a websocket: the agent judges the client only by what it reads, so a
// client that pings while it reads nothing is not taken for gone past the
// silence, and the run's output and its exit reach the client once it reads,
// exit last. After the exit the agent writes nothing but keepalive frames
// and Attach returns only once the client closes: returning sooner ends the
// request context the connection lives on, and so closes it.
func TestRexAttachWithKeepaliveHoldsAPausedClient(t *testing.T) {
	timing := keepalive.Timing{Interval: 50 * time.Millisecond, Silence: time.Second, MaxGrace: 10 * time.Second}
	saved := attachKeepalive
	attachKeepalive.InBand = timing
	t.Cleanup(func() { attachKeepalive = saved })
	rex := &fakeRex{ready: true, open: fakeData(t), done: make(chan struct{})}
	manager, _ := newRexManager(t, rex)
	exec := startRex(t, manager)

	served := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served <- manager.Attach(r.Context(), testCaller, w, r, exec.ID, false, func() {})
	}))
	t.Cleanup(server.Close)
	ws, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		Subprotocols:   []string{keepalive.Subprotocol},
		OnPingReceived: func(context.Context, []byte) bool { return false },
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := ws.Subprotocol(); got != keepalive.Subprotocol {
		t.Fatalf("agent agreed subprotocol %q, want %q", got, keepalive.Subprotocol)
	}
	conn := websocket.NetConn(t.Context(), ws, websocket.MessageBinary)
	t.Cleanup(func() { _ = conn.Close() })

	// The client pings, so the agent hears from it, but reads nothing yet.
	stopPinging := make(chan struct{})
	pinging := make(chan struct{})
	go func() {
		defer close(pinging)
		for n := uint64(1); ; n++ {
			select {
			case <-stopPinging:
				return
			case <-time.After(timing.Interval):
			}
			var counter [8]byte
			binary.BigEndian.PutUint64(counter[:], n)
			if frame.Write(conn, frame.KeepalivePing, counter[:]) != nil {
				return
			}
		}
	}()
	stop := sync.OnceFunc(func() { close(stopPinging); <-pinging })
	t.Cleanup(stop)

	// The run ends while the client is paused, which lasts past the agent's
	// silence.
	time.Sleep(timing.Silence / 2)
	ended, _ := manager.readRuntime(exec.ID)
	ended.Status, ended.ExitedAt = StatusExited, ptrTime(time.Now())
	if err := writeRuntime(ended.RuntimePath, ended); err != nil {
		t.Fatal(err)
	}
	close(rex.done)
	select {
	case err := <-served:
		t.Fatalf("the attach ended while its client was paused: %v", err)
	case <-time.After(3 * timing.Silence):
	}

	// The client reads again: the output, then the exit, last.
	var stdout strings.Builder
	exited := make(chan struct{})
	readEnded := make(chan error, 1)
	go func() {
		sawExit := false
		for {
			next, err := frame.Read(conn)
			if err != nil {
				readEnded <- err
				return
			}
			switch next.Type {
			case frame.KeepalivePing, frame.KeepalivePong:
			case frame.Exit:
				sawExit = true
				close(exited)
			default:
				if sawExit {
					readEnded <- fmt.Errorf("frame %d after the exit", next.Type)
					return
				}
				if next.Type == frame.Stdout {
					stdout.WriteString(string(next.Payload))
				}
			}
		}
	}()
	select {
	case <-exited:
	case err := <-readEnded:
		t.Fatalf("the client's read ended before the exit: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no exit reached the client")
	}
	if !strings.Contains(stdout.String(), fakeDataOutput) {
		t.Fatalf("no %q before the exit in %q", fakeDataOutput, stdout.String())
	}

	// After the exit the attach is served until the client closes.
	select {
	case err := <-served:
		t.Fatalf("the attach ended after the exit, before the client closed: %v", err)
	case err := <-readEnded:
		t.Fatalf("the client's read ended after the exit: %v", err)
	case <-time.After(3 * timing.Silence):
	}
	stop()
	_ = ws.Close(websocket.StatusNormalClosure, "")
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("the attach was still served after the client closed")
	}
}
