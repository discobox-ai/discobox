// Package rex serves Discobox project terminals to Rex-compatible clients.
package rex

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/discobox-ai/discobox/pkg/rexproto"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/services"
)

const (
	controlProtocol = "rex.control.v1"
	dataProtocol    = rexproto.DataProtocol
	apiRevision     = 31
	maxMessageBytes = 1 << 20
	handshakeLimit  = 5 * time.Second
)

type fields map[string]any

type server struct {
	sandboxes services.SandboxService
	instance  string
	started   time.Time
	mu        sync.Mutex
	tickets   map[uuid.UUID]dataTicket
}

type control struct {
	server    *server
	ctx       context.Context
	projectID string
	user      user
	id        string

	mu       sync.Mutex
	attached map[string]bool
	streams  map[string]*connection
}

type connection struct{ cancel context.CancelFunc }

type user struct {
	id, issuer, peer string
}

func requestUser(ctx context.Context) user {
	p, _ := auth.PrincipalFromContext(ctx)
	return user{p.UserID, p.Issuer, p.IrohPeer}
}

// RegisterRoutes requires the server's project authorization middleware.
func RegisterRoutes(router chi.Router, sandboxes services.SandboxService) {
	s := &server{
		sandboxes: sandboxes,
		instance:  uuid.NewString(),
		started:   time.Now().UTC(),
		tickets:   make(map[uuid.UUID]dataTicket),
	}
	router.Get("/rex/{projectId}/api/help", s.serveHelp)
	router.Get("/rex/{projectId}/api/control", s.serveControl)
	router.Get("/rex/{projectId}/api/data", s.serveData)
}

func accept(w http.ResponseWriter, r *http.Request, protocol string) *websocket.Conn {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol}})
	if err != nil {
		return nil
	}
	if conn.Subprotocol() != protocol {
		_ = conn.Close(websocket.StatusPolicyViolation, "Rex WebSocket subprotocol required")
		return nil
	}
	conn.SetReadLimit(maxMessageBytes)
	return conn
}

type request struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Payload json.RawMessage `json:"payload"`
}

type rpcError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

type response struct {
	Type    string    `json:"type"`
	ID      string    `json:"id"`
	Seq     int       `json:"seq"`
	Payload any       `json:"payload,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

func (s *server) serveControl(w http.ResponseWriter, r *http.Request) {
	conn := accept(w, r, controlProtocol)
	if conn == nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	ctx, closeControl := context.WithCancel(r.Context())
	defer closeControl()
	helloCtx, cancel := context.WithTimeout(ctx, handshakeLimit)
	var hello request
	err := wsjson.Read(helloCtx, conn, &hello)
	cancel()
	if err != nil || hello.Type != "hello" {
		return
	}
	c := &control{
		server: s, ctx: ctx, projectID: chi.URLParam(r, "projectId"), user: requestUser(ctx),
		id: "client:" + uuid.NewString(), attached: make(map[string]bool),
		streams: make(map[string]*connection),
	}
	if err := writeJSON(ctx, conn, fields{
		"type": "welcome", "protocol": controlProtocol,
		"limits":       fields{"max_message_bytes": maxMessageBytes},
		"client":       fields{"id": c.id, "reconnect_token": uuid.NewString()},
		"api_revision": apiRevision, "api_server_revision": apiRevision,
	}); err != nil {
		return
	}
	for {
		var req request
		if err := wsjson.Read(ctx, conn, &req); err != nil {
			return
		}
		if req.Type != "request" || req.ID == "" || req.Method == "" {
			_ = conn.Close(websocket.StatusPolicyViolation, "invalid Rex control request")
			return
		}
		payload, failure := c.call(ctx, req)
		slog.Debug("Rex control request", "project", c.projectID, "method", req.Method, "error", failure)
		if err := writeJSON(ctx, conn, response{Type: "response", ID: req.ID, Payload: payload, Error: failure}); err != nil {
			return
		}
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, message any) error {
	ctx, cancel := context.WithTimeout(ctx, handshakeLimit)
	defer cancel()
	return wsjson.Write(ctx, conn, message)
}

func (c *control) markAttached(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attached[id] = true
}

func (c *control) isAttached(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attached[id]
}
