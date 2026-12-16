package cli

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
)

// An exec attach asks for the in-band keepalive. An agent that agrees it gets
// the keepalive in the frames: its ping is answered with a pong in the stream,
// and never reaches the session. One that does not gets the websocket
// keepalive, as before.
func TestExecAttachAsksForTheInBandKeepalive(t *testing.T) {
	for _, agree := range []bool{true, false} {
		name := "agreed"
		if !agree {
			name = "not agreed"
		}
		t.Run(name, func(t *testing.T) {
			pong := make(chan uint64, 1)
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				var protocols []string
				if agree {
					protocols = []string{keepalive.Subprotocol}
				}
				socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: protocols})
				if err != nil {
					return
				}
				defer socket.CloseNow()
				conn := websocket.NetConn(r.Context(), socket, websocket.MessageBinary)
				if agree {
					var counter [8]byte
					binary.BigEndian.PutUint64(counter[:], 3)
					_ = frame.Write(conn, frame.KeepalivePing, counter[:])
				}
				_ = frame.Write(conn, frame.Stdout, []byte("output"))
				for {
					next, err := frame.Read(conn)
					if err != nil {
						return
					}
					if next.Type == frame.KeepalivePong {
						pong <- binary.BigEndian.Uint64(next.Payload)
					}
				}
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
			conn, err := app.openSandboxExecAttach(ctx, "project-1", "sandbox-1", "exec-1", false)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			switch conn.(type) {
			case *keepalive.Conn:
				if !agree {
					t.Fatal("an agent that did not agree the in-band keepalive got it")
				}
			case *websocketAttachFrames:
				if agree {
					t.Fatal("an agent that agreed the in-band keepalive did not get it")
				}
			default:
				t.Fatalf("attach is a %T", conn)
			}
			next, err := conn.ReadFrame()
			if err != nil || next.Type != frame.Stdout || string(next.Payload) != "output" {
				t.Fatalf("read frame %d %q (err %v), want Stdout output", next.Type, next.Payload, err)
			}
			if !agree {
				return
			}
			select {
			case n := <-pong:
				if n != 3 {
					t.Fatalf("pong %d, want 3", n)
				}
			case <-ctx.Done():
				t.Fatal("the agent's ping was not answered")
			}
		})
	}
}
