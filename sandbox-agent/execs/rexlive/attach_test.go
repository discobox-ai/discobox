//go:build linux

package rexlive_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/resume"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// attachServer serves a box's attach route: ?id=&replay=.
func (b box) attachServer(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		replay, _ := strconv.ParseBool(r.URL.Query().Get("replay"))
		if err := b.manager.Attach(r.Context(), testCaller, w, r, r.URL.Query().Get("id"), replay, func() {}); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// wire is a websocket to an attach, as frames.
type wire struct {
	net.Conn
	mu sync.Mutex
}

func (w *wire) ReadFrame() (frame.Frame, error) { return frame.Read(w.Conn) }

func (w *wire) WriteFrame(typ byte, payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return frame.Write(w.Conn, typ, payload)
}

func dialAttach(t *testing.T, url, id string, replay bool) *wire {
	t.Helper()
	ws, resp, err := websocket.Dial(t.Context(), url+"?id="+id+"&replay="+strconv.FormatBool(replay), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	return &wire{Conn: websocket.NetConn(context.WithoutCancel(t.Context()), ws, websocket.MessageBinary)}
}

// viewer is one attached client: what it has been sent.
type viewer struct {
	conn execstream.Conn

	mu   sync.Mutex
	out  bytes.Buffer
	exit *frame.ExitPayload
	err  error
}

func watch(t *testing.T, conn execstream.Conn) *viewer {
	t.Helper()
	v := &viewer{conn: conn}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		for {
			next, err := conn.ReadFrame()
			v.mu.Lock()
			switch {
			case err != nil:
				v.err = err
			case next.Type == frame.Stdout:
				v.out.Write(next.Payload)
			case next.Type == frame.Exit:
				exit, decodeErr := frame.DecodeExit(next.Payload)
				v.exit, v.err = &exit, decodeErr
			case next.Type == frame.Error:
				v.err = context.Canceled
				v.out.WriteString("ERROR FRAME: " + string(next.Payload))
			}
			v.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return v
}

// attach attaches as the CLI does: a size, then that it is reading.
func (b box) attach(t *testing.T, url, id string, rows, cols uint16) *viewer {
	t.Helper()
	v := watch(t, dialAttach(t, url, id, true))
	v.resize(t, rows, cols)
	v.write(t, frame.Ready, nil)
	return v
}

func (v *viewer) write(t *testing.T, typ byte, payload []byte) {
	t.Helper()
	if err := v.conn.WriteFrame(typ, payload); err != nil {
		t.Fatal(err)
	}
}

func (v *viewer) resize(t *testing.T, rows, cols uint16) {
	t.Helper()
	payload, err := frame.EncodeResize(cols, rows)
	if err != nil {
		t.Fatal(err)
	}
	v.write(t, frame.Resize, payload)
}

func (v *viewer) typed(t *testing.T, text string) {
	t.Helper()
	v.write(t, frame.Input, []byte(text))
}

func (v *viewer) output() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.out.String()
}

// mark is where the output is up to.
func (v *viewer) mark() int { return len(v.output()) }

// await waits for output past from to hold want.
func (v *viewer) await(t *testing.T, from int, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(v.output()[from:], want) {
		if time.Now().After(deadline) {
			v.mu.Lock()
			defer v.mu.Unlock()
			t.Fatalf("never sent %q: %q, %v", want, v.out.String()[from:], v.err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (v *viewer) awaitExit(t *testing.T) frame.ExitPayload {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		v.mu.Lock()
		exit, err := v.exit, v.err
		v.mu.Unlock()
		if exit != nil {
			return *exit
		}
		if time.Now().After(deadline) {
			t.Fatalf("never sent an exit: %q, %v", v.output(), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// An attach is repainted with what the terminal shows, takes input, sizes the
// terminal to the last client to ask, repaints on request, and ends with the
// program's exit.
func TestAttach(t *testing.T) {
	b := newBox(t)
	url := b.attachServer(t)
	run := b.start(t)
	b.send(t, run.ID, shimruntime.InputPart{Text: "echo before-$((40+2))"}, shimruntime.InputPart{Key: "Enter"})
	b.awaitScreen(t, run.ID, "before-42")

	first := b.attach(t, url, run.ID, 30, 90)
	first.await(t, 0, "before-42")
	from := first.mark()
	first.typed(t, "echo typed-$((1+1)); stty size\r")
	first.await(t, from, "typed-2")
	first.await(t, from, "30 90")

	second := b.attach(t, url, run.ID, 20, 70)
	second.await(t, 0, "typed-2")
	from, fromSecond := first.mark(), second.mark()
	second.typed(t, "echo both-$((2+3)); stty size\r")
	for _, v := range []struct {
		viewer *viewer
		from   int
	}{{first, from}, {second, fromSecond}} {
		v.viewer.await(t, v.from, "both-5")
		v.viewer.await(t, v.from, "20 70")
	}
	if got, ok := b.manager.Get(context.Background(), run.ID); !ok || got.AttacherCount != 2 || got.LastAccessedAt == nil {
		t.Errorf("attached: %d attachers, accessed %v", got.AttacherCount, got.LastAccessedAt)
	}

	// A repaint goes to the client that asked.
	from, fromSecond = first.mark(), second.mark()
	first.write(t, frame.Repaint, nil)
	first.await(t, from, "before-42")
	if got := second.output()[fromSecond:]; strings.Contains(got, "before-42") {
		t.Errorf("the other client was repainted too: %q", got)
	}

	// A query rex answered is not sent on, and its answer is rex's alone.
	from = first.mark()
	first.typed(t, `printf 'ask\033[6n\033[c-asked\n'; read -rsd c reply; echo answered-${#reply}`+"\r")
	first.await(t, from, "answered-")
	// The echoed command line spells the escape out, so only a query has
	// the byte.
	for _, query := range []string{"\x1b[6n", "\x1b[c-asked"} {
		if strings.Contains(first.output()[from:], query) {
			t.Errorf("the client was sent the query %q", query)
		}
	}
	if !strings.Contains(first.output()[from:], "ask-asked") {
		t.Errorf("the output around the queries: %q", first.output()[from:])
	}

	from = first.mark()
	first.typed(t, "sleep 60; echo slept-$?\r")
	first.await(t, from, "sleep 60")
	time.Sleep(300 * time.Millisecond)
	first.write(t, frame.Signal, []byte("INT"))
	first.typed(t, "echo after-$((6*7))\r")
	first.await(t, from, "after-42")

	first.typed(t, "exit 7\r")
	for _, v := range []*viewer{first, second} {
		// As a shim's: an exit other than zero is a failed run.
		if exit := v.awaitExit(t); exit.Status != string(execs.StatusFailed) || exit.ExitCode == nil || *exit.ExitCode != 7 {
			t.Errorf("exit: %s %v", exit.Status, exit.ExitCode)
		}
	}

	// While its block lingers, a late client is shown how it ended.
	late := b.attach(t, url, run.ID, 24, 80)
	if exit := late.awaitExit(t); exit.ExitCode == nil || *exit.ExitCode != 7 {
		t.Errorf("late exit: %+v", exit)
	}
	late.await(t, 0, "after-42")
}

// A dropped connection resumes: input typed while it was down arrives once,
// and the client is repainted.
func TestAttachResumes(t *testing.T) {
	b := newBox(t)
	url := b.attachServer(t)
	run := b.start(t)

	var (
		mu      sync.Mutex
		current *wire
		dials   int
	)
	gate := make(chan struct{}, 1)
	dial := func(ctx context.Context) (execstream.Conn, error) {
		mu.Lock()
		again := dials > 0
		dials++
		mu.Unlock()
		if again {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		conn := dialAttach(t, url, run.ID, true)
		mu.Lock()
		current = conn
		mu.Unlock()
		return conn, nil
	}
	physical, err := dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := resume.New(t.Context(), physical, resume.Options{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	v := watch(t, conn)
	v.resize(t, 24, 100)
	v.write(t, frame.Ready, nil)
	v.typed(t, "n=0\r")
	v.typed(t, "n=$((n+1)); echo count-$n\r")
	v.await(t, 0, "count-1")

	mu.Lock()
	_ = current.Close()
	mu.Unlock()
	from := v.mark()
	v.typed(t, "n=$((n+1)); echo count-$n\r")
	gate <- struct{}{}
	v.await(t, from, "count-2")
	v.typed(t, "n=$((n+1)); echo count-$n\r")
	v.await(t, from, "count-3")
	if strings.Contains(v.output(), "count-4") {
		t.Errorf("input was applied twice: %q", v.output())
	}
}

// A one-shot attached before the start is sent all the command writes.
func TestOneShot(t *testing.T) {
	b := newBox(t)
	ctx := t.Context()
	for range 5 {
		created, err := b.manager.Create(ctx, testCaller, execs.CreateRequest{Command: []string{"/bin/sh", "-c", "read line; echo got-$line; seq 3"}, TTY: true})
		if err != nil {
			t.Fatal(err)
		}
		oneShot, err := b.manager.ConnectOneShot(ctx, testCaller, created.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.manager.Start(ctx, testCaller, created.ID); err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err := oneShot.Run(runCtx, []byte("hello\n"))
		cancel()
		oneShot.Close()
		if err != nil || !strings.Contains(string(out), "got-hello") || !strings.Contains(string(out), "1\r\n2\r\n3\r\n") {
			t.Errorf("one-shot: %q, %v", out, err)
		}
		_ = b.manager.Delete(ctx, testCaller, created.ID)
	}
}

// A client attached before the start, as `discobox exec -t` is, is sent all
// the output of a command that ends at once, and its size is the terminal's.
func TestAttachBeforeStart(t *testing.T) {
	b := newBox(t)
	url := b.attachServer(t)
	ctx := t.Context()
	for range 5 {
		created, err := b.manager.Create(ctx, testCaller, execs.CreateRequest{Command: []string{"/bin/sh", "-c", "echo start-$((1+2)); sleep 0.3; stty size"}, TTY: true})
		if err != nil {
			t.Fatal(err)
		}
		v := b.attach(t, url, created.ID, 33, 77)
		time.Sleep(100 * time.Millisecond)
		if _, err := b.manager.Start(ctx, testCaller, created.ID); err != nil {
			t.Fatal(err)
		}
		if exit := v.awaitExit(t); exit.ExitCode == nil || *exit.ExitCode != 0 {
			t.Errorf("exit: %+v", exit)
		}
		v.await(t, 0, "start-3")
		v.await(t, 0, "33 77")
		if n := strings.Count(v.output(), "start-3"); n != 1 {
			t.Errorf("sent the output %d times: %q", n, v.output())
		}
		_ = b.manager.Delete(ctx, testCaller, created.ID)
	}
}
