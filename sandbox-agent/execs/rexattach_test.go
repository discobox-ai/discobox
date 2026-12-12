package execs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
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

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/host"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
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
	attach := manager.newRexAttach(t.Context(), exec)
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

	rex.writeErrs = []error{errors.New("rex block.terminal: connection lost")}
	if err := typed("maybe"); err != nil {
		t.Fatalf("input that may have reached rex: %v", err)
	}
	if err := typed("next"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "éb", "é", "next"}; !slices.Equal(rex.written, want) {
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
		client := dialRexAttach(t, manager, startRex(t, manager))
		client.await(t, fakeDataOutput)
	})
	t.Run("without the launch's", func(t *testing.T) {
		rex := &fakeRex{ready: true, open: fakeData(t)}
		manager, _ := newRexManager(t, rex)
		created, err := manager.Create(t.Context(), CreateRequest{Command: []string{"bash"}, TTY: true})
		if err != nil {
			t.Fatal(err)
		}
		// Attached before the start, whose launch hands it no stream.
		client := dialRexAttach(t, manager, created)
		if _, err := manager.Start(t.Context(), created.ID); err != nil {
			t.Fatal(err)
		}
		client.await(t, fakeDataOutput)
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
			if err := m.Delete(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}},
		"relaunched": {end: func(t *testing.T, m *Manager, id string) {
			record(t, m, id, StatusExited)
			if _, err := m.Relaunch(t.Context(), RelaunchRequest{ID: id}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			rex := &fakeRex{ready: true, open: fakeData(t), done: make(chan struct{})}
			manager, _ := newRexManager(t, rex)
			exec := startRex(t, manager)
			client := dialRexAttach(t, manager, exec)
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
	created, err := manager.Create(t.Context(), CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	return started
}

// rexClient is the client's end of an attach: what it has been sent.
type rexClient struct {
	mu     sync.Mutex
	frames map[byte]string
	closed chan struct{}
}

func dialRexAttach(t *testing.T, manager *Manager, exec Exec) *rexClient {
	t.Helper()
	conn := manager.pipeAttach(t.Context(), exec)
	t.Cleanup(func() { _ = conn.Close() })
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
