package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/discobox-ai/discobox/pkg/execstream/client"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/inputwindow"
)

func TestPoolConsoleCommandParsing(t *testing.T) {
	for _, tt := range []struct {
		args    []string
		pool    string
		command []string
	}{
		{args: nil},
		{args: []string{"pool_1"}, pool: "pool_1"},
		{args: []string{"--", "docker", "ps", "-a"}, command: []string{"docker", "ps", "-a"}},
		{args: []string{"pool_1", "--", "sh", "-c", "echo a b", "--"}, pool: "pool_1", command: []string{"sh", "-c", "echo a b", "--"}},
		{args: []string{"pool_1", "docker", "ps", "-a"}, pool: "pool_1", command: []string{"docker", "ps", "-a"}},
		{args: []string{"pool_1", "sh", "-c", "echo a b", "--"}, pool: "pool_1", command: []string{"sh", "-c", "echo a b", "--"}},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			cmd := (&App{}).newPoolConsoleCommand()
			if err := cmd.ParseFlags(tt.args); err != nil {
				t.Fatal(err)
			}
			line, err := splitTargetCommand(cmd, cmd.Flags().Args())
			if err != nil {
				t.Fatal(err)
			}
			if line.target != tt.pool || !slices.Equal(line.command, tt.command) {
				t.Fatalf("got %q %q", line.target, line.command)
			}
		})
	}
}

// The shell, and -t, need a terminal on stdin: without one they are refused
// before anything is dialed, and the refusal says a command still runs.
func TestPoolConsoleTerminalNeedsATerminal(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want string
	}{
		{args: nil, want: "give a command to run without one"},
		{args: []string{"pool_1"}, want: "give a command to run without one"},
		{args: []string{"--"}, want: "give a command to run without one"},
		{args: []string{"-t", "pool_1", "--", "top"}, want: "-t runs the command on a terminal"},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			cmd := (&App{}).newPoolConsoleCommand()
			cmd.SetArgs(tt.args)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

// A terminal asks for one in the query, with its size: the shell by having no
// command, a command by tty=true. A command without one asks for neither.
func TestPoolConsoleAttachQuery(t *testing.T) {
	for _, tt := range []struct {
		name string
		argv []string
		tty  bool
		want string
	}{
		{name: "shell", tty: true, want: "cols=120&rows=40"},
		{name: "command on a terminal", argv: []string{"top"}, tty: true, want: "cols=120&command=top&rows=40&tty=true"},
		{name: "command", argv: []string{"ps"}, want: "command=ps"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			query := make(chan string, 1)
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				query <- r.URL.RawQuery
				socket, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				_ = socket.Close(websocket.StatusNormalClosure, "")
			}))
			defer server.Close()
			app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
			frames, err := app.openPoolExecAttach(ctx, poolConsoleRoute("proj_1", "pool_1"), tt.argv, tt.tty, 40, 120)
			if err != nil {
				t.Fatal(err)
			}
			_ = frames.Close()
			if got := <-query; got != tt.want {
				t.Fatalf("query = %q, want %q", got, tt.want)
			}
		})
	}
}

// Exercise the real attach client, including EOF and nonzero exit, without
// leaking console narration or terminal cleanup into redirected output.
func TestPoolConsoleCommandStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	received := make(chan string, 1)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query()["command"]; !reflect.DeepEqual(got, []string{"sh", "-c", "echo a b"}) || r.URL.Query().Has("tty") || r.URL.Query().Has("rows") {
			t.Errorf("query = %v", r.URL.Query())
		}
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		conn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
		var input strings.Builder
		for {
			f, err := frame.Read(conn)
			if err != nil {
				t.Error(err)
				return
			}
			if f.Type == frame.Input {
				input.Write(f.Payload)
			}
			if f.Type == frame.CloseInput {
				break
			}
		}
		received <- input.String()
		_ = frame.Write(conn, frame.Stdout, []byte("out\n"))
		_ = frame.Write(conn, frame.Stderr, []byte("err\n"))
		code := int64(37)
		payload, _ := frame.EncodeExit("exited", &code, "")
		_ = frame.Write(conn, frame.Exit, payload)
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	var out, errout bytes.Buffer
	err := app.attachPoolExec(ctx, poolConsoleRoute("proj_1", "pool_1"), []string{"sh", "-c", "echo a b"}, false, strings.NewReader("piped input\n"), &out, &errout)
	if code, ok := ExitCode(err); !ok || code != 37 {
		t.Fatalf("exit=%v", err)
	}
	if out.String() != "out\n" || errout.String() != "err\n" {
		t.Fatalf("stdout=%q stderr=%q", out.String(), errout.String())
	}
	if input := <-received; input != "piped input\n" {
		t.Fatalf("stdin=%q", input)
	}
}

func TestPoolConsoleCommandRequiresCompletion(t *testing.T) {
	for _, outcome := range []string{"EOF", "detached", "provider-error"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				socket, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer socket.Close(websocket.StatusNormalClosure, "done")
				conn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
				// Drain client input before ending so a concurrent input write cannot
				// hide the missing-completion response this test exercises.
				for {
					next, err := frame.Read(conn)
					if err != nil {
						return
					}
					if next.Type == frame.CloseInput {
						break
					}
				}
				switch outcome {
				case "detached":
					payload, _ := frame.EncodeExit("detached", nil, "")
					_ = frame.Write(conn, frame.Exit, payload)
				case "provider-error":
					_ = frame.Write(conn, frame.Error, []byte("pool host unavailable"))
				}
			}))
			defer server.Close()
			app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
			err := app.attachPoolExec(ctx, poolConsoleRoute("proj_1", "pool_1"), []string{"true"}, false, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil {
				t.Fatal("incomplete/failed command returned success")
			}
			if outcome == "provider-error" && !strings.Contains(err.Error(), "pool host unavailable") {
				t.Fatalf("error=%v", err)
			}
			if outcome != "provider-error" && !strings.Contains(err.Error(), "without an exit status") {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

// A command's Ctrl-C is a Signal frame, and it reaches the server however much
// stdin the command has left unread: the CLI sends no more than the window
// past what the server has acknowledged, and waiting for room holds up no
// other frame. An acknowledgement lets the input go on, and is not output.
func TestPoolConsoleSignalPassesInputWaitingForItsWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	full := make(chan struct{})
	signal := make(chan struct{})
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{inputwindow.Subprotocol}})
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		conn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
		received := 0
		for {
			next, err := frame.Read(conn)
			if err != nil {
				t.Error(err)
				return
			}
			if next.Type == frame.Signal {
				break
			}
			received += len(next.Payload)
			if received > inputwindow.Size {
				t.Errorf("%d bytes of unacknowledged input, past the window", received)
				return
			}
			if received == inputwindow.Size {
				close(full)
			}
		}
		close(signal)
		// Room for the rest, which the client is waiting to send.
		_ = frame.Write(conn, frame.InputAck, inputwindow.EncodeAck(uint64(received)))
		for received < inputwindow.Size+100 {
			next, err := frame.Read(conn)
			if err != nil {
				t.Error(err)
				return
			}
			received += len(next.Payload)
		}
		code := int64(130)
		payload, _ := frame.EncodeExit("exited", &code, "")
		_ = frame.Write(conn, frame.Exit, payload)
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	frames, err := app.openPoolExecAttach(ctx, poolConsoleRoute("proj_1", "pool_1"), []string{"sleep", "600"}, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer frames.Close()
	session := client.New(client.Options{Conn: frames, InputWindow: frames.window})
	read := make(chan frame.Frame, 1)
	go func() {
		next, err := frames.ReadFrame()
		if err != nil {
			t.Error(err)
		}
		read <- next
	}()
	sent := make(chan error, 1)
	// The first payload leaves less room than the second needs, so the second
	// is split.
	go func() {
		err := session.WriteFrame(frame.Input, make([]byte, inputwindow.Size-100))
		if err == nil {
			err = session.WriteFrame(frame.Input, make([]byte, 200))
		}
		sent <- err
	}()
	select {
	case <-full:
	case <-ctx.Done():
		t.Fatal("the window was not filled")
	}
	select {
	case err := <-sent:
		t.Fatalf("input past the window did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := session.WriteFrame(frame.Signal, []byte("INT")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatal("the signal did not pass the waiting input")
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if next := <-read; next.Type != frame.Exit {
		t.Fatalf("frame = %d, want the exit with no acknowledgement before it", next.Type)
	}
}
