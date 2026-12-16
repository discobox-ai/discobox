package sshd

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
)

// The SSH server's frame stream asks for the in-band keepalive. An exec attach
// that agrees it carries the keepalive in its frames: the agent's ping is
// answered with a pong in the stream and never reaches the pump. An endpoint
// that does not agree it, the tunnel attach or an older agent, gets a plain
// frame stream.
func TestDialFrameWebSocketAsksForTheInBandKeepalive(t *testing.T) {
	for _, agree := range []bool{true, false} {
		name := "agreed"
		if !agree {
			name = "not agreed"
		}
		t.Run(name, func(t *testing.T) {
			pong := make(chan uint64, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					binary.BigEndian.PutUint64(counter[:], 5)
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
			u, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := dialFrameWebSocket(ctx, server.Client(), u, "attach exec")
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, ok := conn.(*keepalive.Conn); ok != agree {
				t.Fatalf("attach is a %T, want the in-band keepalive %v", conn, agree)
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
				if n != 5 {
					t.Fatalf("pong %d, want 5", n)
				}
			case <-ctx.Done():
				t.Fatal("the agent's ping was not answered")
			}
		})
	}
}
