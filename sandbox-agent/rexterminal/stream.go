package rexterminal

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/rexproto"
	"github.com/discobox-ai/discobox/sandbox-agent/rexterminal/internal/ghostty"
)

type terminalSize struct {
	Columns      uint16 `json:"columns"`
	Rows         uint16 `json:"rows"`
	CellWidthPx  uint16 `json:"cell_width_px"`
	CellHeightPx uint16 `json:"cell_height_px"`
}

type stream struct {
	execID string
	exec   net.Conn
	data   *websocket.Conn
	nonce  uint64
	mu     sync.Mutex
	size   terminalSize
}

func (s *Service) ServeData(w http.ResponseWriter, r *http.Request) {
	client := clientID(r)
	if client == "" {
		http.Error(w, "invalid Rex client", http.StatusBadRequest)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{rexproto.DataProtocol}})
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	if ws.Subprotocol() != rexproto.DataProtocol {
		_ = ws.Close(websocket.StatusPolicyViolation, "Rex data protocol required")
		return
	}
	ctx := ws.CloseRead(r.Context())
	var welcome [32]byte
	welcome[0] = 0x81
	rand.Read(welcome[1:17])
	binary.LittleEndian.PutUint32(welcome[20:24], 60_000)
	rand.Read(welcome[24:])
	nonce := binary.LittleEndian.Uint64(welcome[24:]) | 1
	binary.LittleEndian.PutUint64(welcome[24:], nonce)
	if err := writeData(ctx, ws, welcome[:]); err != nil {
		return
	}

	conn, exec, release, err := s.attach(ctx, frame.ScreenReplayMode)
	if err != nil {
		slog.Debug("attach Rex primary terminal", "error", err)
		_ = ws.Close(websocket.StatusInternalError, "primary terminal unavailable")
		return
	}
	defer release()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	stream := &stream{execID: exec.ID, exec: conn, data: ws, nonce: nonce}
	snapshot, err := stream.initialize(ctx)
	if err != nil {
		slog.Warn("initialize Rex terminal snapshot", "exec", exec.ID, "error", err)
		_ = ws.Close(websocket.StatusInternalError, "primary terminal snapshot unavailable")
		return
	}

	stream.mu.Lock()
	s.mu.Lock()
	previous := s.streams[client]
	s.streams[client] = stream
	s.mu.Unlock()
	if previous != nil {
		_ = previous.exec.Close()
	}
	defer s.releaseStream(client, stream)
	err = stream.send(ctx, snapshot)
	stream.mu.Unlock()
	if err != nil {
		return
	}
	stream.run(ctx, s.resizeOwner)

}

func (t *stream) initialize(ctx context.Context) ([]byte, error) {
	if err := t.write(frame.Ready, nil); err != nil {
		return nil, err
	}
	if err := t.exec.SetReadDeadline(time.Now().Add(operationTimeout)); err != nil {
		return nil, err
	}
	first, err := frame.Read(t.exec)
	if err != nil {
		return nil, err
	}
	if err := t.exec.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	if first.Type != frame.ScreenReplay {
		return nil, fmt.Errorf("expected sized screen replay, got exec frame %d", first.Type)
	}
	size, vt, err := frame.DecodeScreenReplay(first.Payload)
	if err != nil {
		return nil, err
	}
	t.size = terminalSize{Columns: size.Cols, Rows: size.Rows}
	snapshotCtx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	return ghostty.Snapshot(snapshotCtx, size.Cols, size.Rows, vt)
}

func (t *stream) run(ctx context.Context, owner func() any) {
	for {
		next, err := frame.Read(t.exec)
		if err != nil {
			return
		}
		switch next.Type {
		case frame.Stdout, frame.Stderr:
			if err := t.send(ctx, next.Payload); err != nil {
				return
			}
		case frame.Resize:
			size, err := frame.DecodeResize(next.Payload)
			if err != nil || t.reportResize(ctx, size, owner()) != nil {
				return
			}
		case frame.Exit:
			exit, err := frame.DecodeExit(next.Payload)
			if err == nil {
				_ = t.metadata(ctx, fields{"type": "exit", "exit_code": exit.ExitCode, "error": exit.Error})
			}
			_ = t.data.Close(websocket.StatusNormalClosure, "primary terminal exited")
			return
		case frame.Error:
			_ = t.data.Close(websocket.StatusInternalError, "primary terminal attach failed")
			return
		}
	}
}

func writeData(ctx context.Context, conn *websocket.Conn, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	return conn.Write(ctx, websocket.MessageBinary, data)
}

func (t *stream) send(ctx context.Context, data []byte) error {
	for chunk := range slices.Chunk(data, rexproto.MaxMessage) {
		if err := writeData(ctx, t.data, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (t *stream) metadata(ctx context.Context, value fields) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > rexproto.MaxMessage-64 {
		return fmt.Errorf("terminal metadata exceeds the Rex message limit")
	}
	message := strconv.AppendUint([]byte("\x1b_rex1;"), t.nonce, 10)
	message = append(message, ';')
	message = append(message, data...)
	return writeData(ctx, t.data, append(message, '\x1b', '\\'))
}

func (t *stream) write(kind byte, data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return writeExec(t.exec, kind, data)
}

func writeExec(conn net.Conn, kind byte, data []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(operationTimeout)); err != nil {
		return err
	}
	return frame.Write(conn, kind, data)
}

func (t *stream) reportResize(ctx context.Context, size frame.ResizePayload, owner any) error {
	t.mu.Lock()
	t.size = terminalSize{
		Columns: size.Cols, Rows: size.Rows, CellWidthPx: size.CellWidthPx, CellHeightPx: size.CellHeightPx,
	}
	t.mu.Unlock()
	return t.metadata(ctx, fields{
		"type": "resize", "cols": size.Cols, "rows": size.Rows,
		"cell_width_px": size.CellWidthPx, "cell_height_px": size.CellHeightPx, "owner": owner,
	})
}
