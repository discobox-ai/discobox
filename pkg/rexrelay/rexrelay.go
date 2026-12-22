// Package rexrelay carries a Rex client's WebSocket connections across the
// hops between the client and the rex-server in a box (ADR 26-12-08-817 §9):
// the box's Rex route, which the sandbox agent serves onto rex's socket and
// the pool agent and the server proxy like attach, and the project endpoint,
// which routes onto each box's route. It holds what every hop shares: the
// protocols and paths, the bounds on one message, the methods a hop passes
// to a box's rex and how it reads a request to decide, the client end of a
// connection with its keepalive, and a relay that copies one message at a
// time and ends each side the way the other ended.
//
// A hop holds at most one message in each direction, so a slow or stuck
// client costs it one message's worth of memory, never a backlog: what backs
// up does so in rex, which bounds it itself.
package rexrelay

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/wskeepalive"
)

const (
	// ControlProtocol is the subprotocol of a Rex control connection.
	ControlProtocol = "rex.control.v1"
	// TerminalDataProtocol is the subprotocol of a terminal block's data
	// connection. A data connection may ask for another: a hop passes on
	// whichever the client asked for.
	TerminalDataProtocol = "rex.data.terminal.v1"

	// ControlPath and DataPath are the box's Rex route below a sandbox's
	// agent routes, and the project endpoint's below /api/rex/{projectId}: a
	// Rex client takes a server's address and appends them.
	ControlPath = "/rex/api/control"
	DataPath    = "/rex/api/data"

	// MaxControlMessage bounds one control message, both ways. It is rex's
	// own limit, the most any rex-server sends or takes.
	MaxControlMessage = 1 << 20
	// MaxDataMessage bounds one data message. rex sends at most 64 KiB in
	// one; a client sends only its handshake.
	MaxDataMessage = 64<<10 + 64

	// keepaliveEvery and keepaliveWait are rex's own schedule: a ping every
	// two minutes, and a minute for its answer.
	keepaliveEvery = 2 * time.Minute
	keepaliveWait  = time.Minute
)

// Subprotocols are the WebSocket subprotocols r asks for, in its order.
func Subprotocols(r *http.Request) []string {
	var protocols []string
	for _, header := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, protocol := range strings.Split(header, ",") {
			if protocol = strings.TrimSpace(protocol); protocol != "" {
				protocols = append(protocols, protocol)
			}
		}
	}
	return protocols
}

// Conn is one side of a relay: a client's end or a connection to rex.
type Conn interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
	Write(ctx context.Context, kind websocket.MessageType, message []byte) error
	Close(code websocket.StatusCode, reason string) error
	CloseNow() error
}

// Client is a hop's end of a Rex client's connection. Its reads and writes
// are marked on a wskeepalive.Watch, which its Keepalive judges the client
// by: a client backed up behind the hop's writes, or a hop whose reads wait
// on a box, is never taken for gone.
type Client struct {
	*websocket.Conn
	watch *wskeepalive.Watch
}

// Accept takes a Rex client's connection, offering protocols, with limit
// bounding one message from it. It is nil when the upgrade failed, which
// Accept has answered.
func Accept(w http.ResponseWriter, r *http.Request, protocols []string, limit int64) *Client {
	watch := wskeepalive.NewWatch()
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: protocols, OnPingReceived: watch.AnswerPing})
	if err != nil {
		return nil
	}
	conn.SetReadLimit(limit)
	return &Client{Conn: conn, watch: watch}
}

// Read reads the client's next message.
func (c *Client) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	c.watch.ReadStarted()
	defer c.watch.ReadEnded()
	return c.Conn.Read(ctx)
}

// Write writes a message to the client.
func (c *Client) Write(ctx context.Context, kind websocket.MessageType, message []byte) error {
	c.watch.WriteStarted()
	defer c.watch.WriteEnded()
	return c.Conn.Write(ctx, kind, message)
}

// Keepalive pings the client on rex's schedule until ctx ends, and drops its
// connection, with no close frame, once it is found gone.
func (c *Client) Keepalive(ctx context.Context) {
	if err := c.watch.Keepalive(ctx, c.Conn, keepaliveEvery, keepaliveWait); err != nil && ctx.Err() == nil {
		_ = c.CloseNow()
	}
}

// Copy copies src's messages to dst, one at a time and as they are, until a
// read or a write fails, and returns that failure.
func Copy(ctx context.Context, dst, src Conn) error {
	for {
		kind, message, err := src.Read(ctx)
		if err != nil {
			return err
		}
		if err := dst.Write(ctx, kind, message); err != nil {
			return err
		}
	}
}

// CloseAs ends conn the way the connection err came from ended. A close
// frame is passed on with its status and reason, so a client is told what
// rex told the hop. Anything else, a connection that dropped, drops conn
// without one: rex keeps a client whose connection dropped for a while, so
// it can reconnect, and ends at once one that closed.
func CloseAs(conn Conn, err error) {
	var closed websocket.CloseError
	if errors.As(err, &closed) && closed.Code != websocket.StatusNoStatusRcvd && closed.Code != websocket.StatusAbnormalClosure {
		_ = conn.Close(closed.Code, closed.Reason)
		return
	}
	_ = conn.CloseNow()
}
