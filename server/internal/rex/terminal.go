package rex

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	poolauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
	"github.com/discobox-ai/discobox/server/internal/services"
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

// blankSnapshot is the GHOSTSNP v1 representation of a blank 80×24 terminal.
// The existing execstream replay restores the live terminal with VT bytes
// immediately after the blank snapshot.
//
//go:embed blank.snapshot
var blankSnapshot []byte

type terminalSize struct {
	Columns      uint16 `json:"columns"`
	Rows         uint16 `json:"rows"`
	CellWidthPx  uint16 `json:"cell_width_px"`
	CellHeightPx uint16 `json:"cell_height_px"`
}

var defaultSize = terminalSize{Columns: 80, Rows: 24, CellWidthPx: 8, CellHeightPx: 16}

type terminalStream struct {
	exec  net.Conn
	data  *websocket.Conn
	nonce uint64
	mu    sync.Mutex // Serializes exec writes from control and data setup.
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
	ctx, stop := context.WithCancel(conn.CloseRead(r.Context()))
	defer stop()
	unregister := context.AfterFunc(ticket.control.ctx, stop)
	defer unregister()

	var welcome [32]byte
	welcome[0] = 0x81
	rand.Read(welcome[1:17])
	binary.LittleEndian.PutUint32(welcome[20:24], 60_000)
	rand.Read(welcome[24:])
	nonce := binary.LittleEndian.Uint64(welcome[24:]) | 1
	binary.LittleEndian.PutUint64(welcome[24:], nonce)
	if err := writeBinary(ctx, conn, welcome[:]); err != nil {
		return
	}
	if err := writeBinary(ctx, conn, blankSnapshot); err != nil {
		return
	}

	upstream, lease, err := s.openPrimary(ctx, ticket.control.projectID, ticket.session.sandboxID, true)
	if err != nil {
		slog.Warn("open Rex primary terminal", "sandbox", ticket.session.sandboxID, "error", err)
		_ = conn.Close(websocket.StatusInternalError, "primary terminal unavailable")
		return
	}
	defer lease.Release()
	defer func() { _ = upstream.Close() }()

	stream := &terminalStream{exec: upstream, data: conn, nonce: nonce}
	c := ticket.control
	sessionID := ticket.session.ID
	stream.mu.Lock()
	c.mu.Lock()
	if !c.attached[sessionID] {
		c.mu.Unlock()
		stream.mu.Unlock()
		return
	}
	old := c.streams[sessionID]
	c.streams[sessionID] = stream
	size := c.terminalSizeLocked(sessionID)
	c.mu.Unlock()
	if old != nil {
		_ = old.exec.Close()
	}
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.streams[sessionID] == stream {
			delete(c.streams, sessionID)
		}
	}()
	err = stream.resizeLocked(ctx, size)
	if err == nil {
		err = stream.writeLocked(frame.Ready, nil)
	}
	stream.mu.Unlock()
	if err != nil {
		return
	}
	for {
		next, err := frame.Read(upstream)
		if err != nil {
			return
		}
		switch next.Type {
		case frame.Stdout, frame.Stderr:
			for chunk := range slices.Chunk(next.Payload, maxMessageBytes) {
				if err := writeBinary(ctx, conn, chunk); err != nil {
					return
				}
			}
		case frame.Exit:
			_ = conn.Close(websocket.StatusNormalClosure, "primary terminal exited")
			return
		case frame.Error:
			_ = conn.Close(websocket.StatusInternalError, "primary terminal attach failed")
			return
		}
	}
}

func writeBinary(ctx context.Context, conn *websocket.Conn, bytes []byte) error {
	ctx, cancel := context.WithTimeout(ctx, handshakeLimit)
	defer cancel()
	return conn.Write(ctx, websocket.MessageBinary, bytes)
}

func (s *server) openPrimary(ctx context.Context, projectID, sandboxID string, replay bool) (net.Conn, *services.HTTPClientLease, error) {
	use := services.SandboxAction("Rex primary terminal attach")
	use.Attach = true
	lease, box, err := s.sandboxes.AcquireSandboxHTTPClient(ctx, projectID, sandboxID,
		[]string{poolauth.ScopeExecRead, poolauth.ScopeExecWrite}, use)
	if err != nil {
		return nil, nil, err
	}
	if lease == nil || box == nil || box.PoolID == "" {
		lease.Release()
		return nil, nil, fmt.Errorf("primary terminal has no pool transport")
	}
	target, err := sandboxagentclient.TargetURL(lease.BaseURL, box.ProjectID, box.PoolID, box.ID, "/execs/primary/attach")
	if err != nil {
		lease.Release()
		return nil, nil, err
	}
	if replay {
		target.RawQuery = "replay=true"
	}
	if target.Scheme == "https" {
		target.Scheme = "wss"
	} else {
		target.Scheme = "ws"
	}
	socket, resp, err := websocket.Dial(ctx, target.String(), &websocket.DialOptions{HTTPClient: sandboxagentclient.HTTPClient(lease)})
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		lease.Release()
		return nil, nil, fmt.Errorf("attach primary exec: %w", err)
	}
	return websocket.NetConn(ctx, socket, websocket.MessageBinary), lease, nil
}

func (t *terminalStream) write(kind byte, data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.writeLocked(kind, data)
}

func (t *terminalStream) writeLocked(kind byte, data []byte) error {
	if err := t.exec.SetWriteDeadline(time.Now().Add(handshakeLimit)); err != nil {
		return err
	}
	return frame.Write(t.exec, kind, data)
}

func (t *terminalStream) resize(ctx context.Context, size terminalSize) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.resizeLocked(ctx, size)
}

func (t *terminalStream) resizeLocked(ctx context.Context, size terminalSize) error {
	meta, err := json.Marshal(fields{
		"type": "resize", "cols": size.Columns, "rows": size.Rows,
		"cell_width_px": size.CellWidthPx, "cell_height_px": size.CellHeightPx, "owner": nil,
	})
	if err != nil {
		return err
	}
	if err := writeBinary(ctx, t.data, fmt.Appendf(nil, "\x1b_rex1;%d;%s\x1b\\", t.nonce, meta)); err != nil {
		return err
	}
	payload, err := frame.EncodeResize(size.Columns, size.Rows)
	if err != nil {
		return err
	}
	return t.writeLocked(frame.Resize, payload)
}

func (c *control) terminalSizeLocked(id string) terminalSize {
	if size, ok := c.sizes[id]; ok {
		return size
	}
	return defaultSize
}

func (c *control) detach(id string) {
	c.mu.Lock()
	stream := c.streams[id]
	delete(c.attached, id)
	delete(c.streams, id)
	delete(c.sizes, id)
	c.mu.Unlock()
	if stream != nil {
		_ = stream.exec.Close()
	}
}
