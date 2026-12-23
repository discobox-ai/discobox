// Package inputwindow is flow control for a command's stdin over an execstream
// attach that ends with its connection: the server acknowledges the bytes of
// input it has taken, and the client keeps the bytes it has sent and not had
// acknowledged within a window (ADR 26-12-21-918).
//
// The server can then read every frame its client sends, since what it holds
// is bounded by the window, so a Signal frame or the client leaving is never
// behind input the command is not reading.
//
// A client asks for it with Subprotocol. A server that agreed it sends
// frame.InputAck frames, and no other end does: an end that does not know the
// frame closes the connection on it.
package inputwindow

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"
)

// Subprotocol is the websocket subprotocol a client asks for acknowledged
// stdin with. Size is part of it: another window is another name.
const Subprotocol = "discobox-exec-input-window-8m"

// Size is how many bytes of Input payload a client may have sent and not had
// acknowledged.
const Size = 8 << 20

// EncodeAck is a frame.InputAck payload: how many bytes of Input payload the
// server has taken in all, 8 bytes big-endian.
func EncodeAck(total uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, total)
}

// DecodeAck reads a frame.InputAck payload.
func DecodeAck(payload []byte) (uint64, error) {
	if len(payload) != 8 {
		return 0, fmt.Errorf("input acknowledgement of %d bytes, want 8", len(payload))
	}
	return binary.BigEndian.Uint64(payload), nil
}

// ErrClosed ends a wait for room in a window whose connection is over. It is a
// net.ErrClosed, as a write on that connection would be.
var ErrClosed = fmt.Errorf("input window: %w", net.ErrClosed)

// Window is the client's account of one connection's input.
type Window struct {
	mu      sync.Mutex
	changed *sync.Cond
	sent    uint64
	acked   uint64
	closed  bool
}

// New is the window of a connection that has sent nothing.
func New() *Window {
	w := &Window{}
	w.changed = sync.NewCond(&w.mu)
	return w
}

// Take waits for room and counts up to want bytes of it as sent, returning how
// many: the caller sends that much now and asks again for the rest, so no
// frame waits for more room than there can be.
func (w *Window) Take(want int) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for !w.closed && w.sent-w.acked >= Size {
		w.changed.Wait()
	}
	if w.closed {
		return 0, ErrClosed
	}
	n := min(want, int(Size-(w.sent-w.acked)))
	w.sent += uint64(n)
	return n, nil
}

// Acknowledge takes the server's count of the bytes it has taken. A count
// behind the last one, or ahead of what was sent, moves nothing past those.
func (w *Window) Acknowledge(total uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.acked = max(w.acked, min(total, w.sent))
	w.changed.Broadcast()
}

// Close ends every wait for room.
func (w *Window) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.changed.Broadcast()
}
