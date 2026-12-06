package rex

import (
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/discobox-ai/discobox/pkg/rexproto"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
)

const ticketDuration = time.Minute

type ticketRequest struct {
	CreatorName string `json:"creator_name"`
	DataRefID   string `json:"data_ref_id"`
	Subprotocol string `json:"subprotocol"`
}

type dataTicket struct {
	control *control
	session session
	expires time.Time
}

func (c *control) ticket(s session) (fields, *rpcError) {
	c.server.mu.Lock()
	defer c.server.mu.Unlock()
	now := time.Now()
	for id, existing := range c.server.tickets {
		if !now.Before(existing.expires) {
			delete(c.server.tickets, id)
		}
	}
	if len(c.server.tickets) >= 4096 {
		return nil, &rpcError{"conflict", "too many pending terminal tickets", http.StatusConflict}
	}
	id := uuid.New()
	c.server.tickets[id] = dataTicket{control: c, session: s, expires: now.Add(ticketDuration)}
	return fields{"ticket": base64.RawURLEncoding.EncodeToString(id[:]), "expires_in_ms": ticketDuration.Milliseconds()}, nil
}

func (s *server) consumeTicket(id uuid.UUID, projectID string, principal user) (dataTicket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ticket, ok := s.tickets[id]
	delete(s.tickets, id)
	return ticket, ok && time.Now().Before(ticket.expires) &&
		ticket.control.projectID == projectID && ticket.control.user == principal && ticket.control.ctx.Err() == nil &&
		ticket.control.isAttached(ticket.session.ID)
}

func (s *server) serveData(w http.ResponseWriter, r *http.Request) {
	conn := accept(w, r, dataProtocol)
	if conn == nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	helloCtx, cancel := context.WithTimeout(r.Context(), handshakeLimit)
	kind, hello, err := conn.Read(helloCtx)
	cancel()
	if err != nil {
		return
	}
	if kind != websocket.MessageBinary || len(hello) != 17 || hello[0] != 1 {
		_ = writeBinary(r.Context(), conn, []byte{0x82, 5})
		return
	}
	id := uuid.UUID(hello[1:])
	ticket, ok := s.consumeTicket(id, chi.URLParam(r, "projectId"), requestUser(r.Context()))
	if !ok {
		_ = writeBinary(r.Context(), conn, []byte{0x82, 1})
		return
	}
	c := ticket.control
	ctx, cancel := context.WithCancel(conn.CloseRead(r.Context()))
	defer cancel()
	unregister := context.AfterFunc(c.ctx, cancel)
	defer unregister()
	c.mu.Lock()
	if !c.attached[ticket.session.ID] {
		c.mu.Unlock()
		return
	}
	stream := &connection{cancel}
	previous := c.streams[ticket.session.ID]
	c.streams[ticket.session.ID] = stream
	c.mu.Unlock()
	if previous != nil {
		previous.cancel()
	}
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.streams[ticket.session.ID] == stream {
			delete(c.streams, ticket.session.ID)
		}
	}()

	target, lease, err := c.terminalEndpoint(ctx, ticket.session, true)
	if err != nil {
		slog.Warn("acquire Rex terminal", "sandbox", ticket.session.sandboxID, "error", err)
		_ = conn.Close(websocket.StatusInternalError, "primary terminal unavailable")
		return
	}
	defer lease.Release()
	if target.Scheme == "https" {
		target.Scheme = "wss"
	} else {
		target.Scheme = "ws"
	}
	upstream, response, err := websocket.Dial(ctx, target.String(), &websocket.DialOptions{
		HTTPClient: sandboxagentclient.HTTPClient(lease), Subprotocols: []string{rexproto.DataProtocol},
	})
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		slog.Warn("open Rex terminal agent stream", "sandbox", ticket.session.sandboxID, "error", err)
		_ = conn.Close(websocket.StatusInternalError, "primary terminal unavailable")
		return
	}
	defer func() { _ = upstream.CloseNow() }()
	if upstream.Subprotocol() != rexproto.DataProtocol {
		_ = conn.Close(websocket.StatusInternalError, "sandbox agent did not select the Rex data protocol")
		return
	}
	upstream.SetReadLimit(rexproto.MaxMessage)
	for {
		messageType, payload, err := upstream.Read(ctx)
		if err != nil {
			if status := websocket.CloseStatus(err); status >= websocket.StatusNormalClosure && status != websocket.StatusAbnormalClosure {
				_ = conn.Close(status, "sandbox terminal stream closed")
			}
			return
		}
		if messageType != websocket.MessageBinary || writeBinary(ctx, conn, payload) != nil {
			return
		}
	}
}

func writeBinary(ctx context.Context, conn *websocket.Conn, bytes []byte) error {
	ctx, cancel := context.WithTimeout(ctx, handshakeLimit)
	defer cancel()
	return conn.Write(ctx, websocket.MessageBinary, bytes)
}

func (c *control) detach(id string) {
	c.mu.Lock()
	stream := c.streams[id]
	delete(c.attached, id)
	delete(c.streams, id)
	c.mu.Unlock()
	if stream != nil {
		stream.cancel()
	}
}
