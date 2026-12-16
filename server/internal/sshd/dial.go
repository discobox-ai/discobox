package sshd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
)

// dialFrameWebSocket dials a websocket at u (already built via
// sandboxagentclient.TargetURL) using client, converting an http(s) scheme to
// ws(s), and wraps the result for frame read/write. Shared by the
// session-channel exec attach and the direct-tcpip tunnel attach: both are
// "dial a websocket at the pool-agent target and speak execstream/frame over
// it" (ADR 0024 §§1, 4).
//
// It asks for the in-band keepalive (keepalive.Subprotocol), which an exec
// attach agrees (ADR 26-11-24-684 §5): the frames then carry the keepalive,
// and no websocket ping is answered. An endpoint that does not agree it, the
// tunnel attach or an older agent, gets a plain frame stream with the
// websocket's automatic pong, as before.
func dialFrameWebSocket(ctx context.Context, client *http.Client, u *url.URL, what string) (execstream.Conn, error) {
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	var agreed atomic.Bool
	wsConn, wsResp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
		HTTPClient:     client,
		Subprotocols:   []string{keepalive.Subprotocol},
		OnPingReceived: func(context.Context, []byte) bool { return !agreed.Load() },
	})
	if err != nil {
		if wsResp != nil && wsResp.Body != nil {
			defer wsResp.Body.Close()
			data, _ := io.ReadAll(io.LimitReader(wsResp.Body, 64*1024))
			return nil, fmt.Errorf("%s: %s: %s", what, wsResp.Status, strings.TrimSpace(string(data)))
		}
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	netConn := websocket.NetConn(ctx, wsConn, websocket.MessageBinary)
	if wsConn.Subprotocol() == keepalive.Subprotocol {
		agreed.Store(true)
		return keepalive.New(ctx, netConn, keepalive.Client, keepalive.DefaultTiming), nil
	}
	return &frameConn{conn: netConn}, nil
}
