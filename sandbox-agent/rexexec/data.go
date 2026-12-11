package rexexec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"

	"github.com/coder/websocket"
)

// DataStream is a terminal block's output as a data connection carries it,
// with what is rex's own taken out: the snapshot it opens with and the
// in-band messages it puts between the program's bytes. What is left is what
// the program wrote, which is what a transcript records (ADR 26-12-08-817 §4).
type DataStream struct {
	conn   *websocket.Conn
	filter apcFilter
	// opened is set once the snapshot has been passed.
	opened bool
}

// RunData is a run's own data stream: a data connection to its block, opened
// on a control client of the run's own, which it keeps for as long as the
// stream. rex ends a data stream when the client that opened it leaves the
// server, and the agent's client leaves with every agent restart, so a stream
// opened on the agent's would end the transcript there (ADR 26-12-08-817 §4).
type RunData struct {
	*DataStream
	ctl *control
}

// OpenRunData opens a run's data stream to block, in session.
func OpenRunData(ctx context.Context, socket, session, block string) (*RunData, error) {
	ctl, err := dialControl(ctx, socket, nil)
	if err != nil {
		return nil, err
	}
	if err := ctl.call(ctx, "session.attach", map[string]any{"session_id": session}, nil); err != nil {
		ctl.close()
		return nil, err
	}
	ticket, err := ctl.dataTicket(ctx, session, block)
	if err != nil {
		ctl.close()
		return nil, fmt.Errorf("open the block's data: %w", err)
	}
	stream, err := DialData(ctx, socket, ticket)
	if err != nil {
		ctl.close()
		return nil, err
	}
	// The client stays attached for as long as the stream: rex ends a data
	// stream whose client detaches from the block's session.
	return &RunData{DataStream: stream, ctl: ctl}, nil
}

// Answers reports whether rex-server is up: the client this stream was
// opened on, which rex keeps attached for as long as it is up, still is, and
// rex answers a call on it within ctx. The data stream alone does not say
// so, since rex may end it while it is up.
func (d *RunData) Answers(ctx context.Context) bool {
	select {
	case <-d.ctl.done:
		return false
	default:
	}
	return d.ctl.call(ctx, "session.list", nil, nil) == nil
}

// Close ends the stream and its client.
func (d *RunData) Close() error {
	err := d.DataStream.Close()
	d.ctl.close()
	return err
}

// DialData opens a data connection to the block a ticket names.
func DialData(ctx context.Context, socket, ticket string) (*DataStream, error) {
	id, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		return nil, fmt.Errorf("rex data ticket: %w", err)
	}
	conn, err := dialWebSocket(ctx, socket, "/api/data", dataProtocol)
	if err != nil {
		return nil, fmt.Errorf("rex data connection: %w", err)
	}
	// The stream is as long as the program runs.
	conn.SetReadLimit(-1)
	if err := conn.Write(ctx, websocket.MessageBinary, append([]byte{0x01}, id...)); err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex data hello: %w", err)
	}
	_, welcome, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex data welcome: %w", err)
	}
	if len(welcome) < 32 || welcome[0] != 0x81 {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex refused the data connection: %x", welcome[:min(len(welcome), 8)])
	}
	nonce := binary.LittleEndian.Uint64(welcome[24:32])
	return &DataStream{conn: conn, filter: apcFilter{prefix: fmt.Appendf(nil, "\x1b_rex1;%d;", nonce)}}, nil
}

// Read returns the next of the program's output, which may be empty when a
// message held only rex's own.
func (d *DataStream) Read(ctx context.Context) ([]byte, error) {
	for {
		_, data, err := d.conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		if !d.opened {
			d.opened = true
			if bytes.HasPrefix(data, []byte("GHOSTSNP")) {
				continue
			}
		}
		return d.filter.write(data), nil
	}
}

// Close ends the data connection.
func (d *DataStream) Close() error { return d.conn.CloseNow() }

// apcFilter takes rex's in-band messages, ESC _ rex1;<nonce>;<json> ESC \,
// out of a byte stream that may split one anywhere. Only one carrying this
// connection's nonce is rex's: a program printing the same introducer would
// have to know a nonce chosen for the connection.
type apcFilter struct {
	prefix []byte
	// held is the end of the last write that may begin a message.
	held []byte
	// inside is set while a message is being skipped; escape while its last
	// byte was ESC.
	inside, escape bool
}

func (f *apcFilter) write(data []byte) []byte {
	if len(f.held) > 0 {
		data = append(f.held, data...)
		f.held = nil
	}
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); {
		if f.inside {
			b := data[i]
			i++
			if f.escape && b == '\\' {
				f.inside, f.escape = false, false
				continue
			}
			f.escape = b == 0x1b
			continue
		}
		at := bytes.IndexByte(data[i:], 0x1b)
		if at < 0 {
			out = append(out, data[i:]...)
			break
		}
		out = append(out, data[i:i+at]...)
		i += at
		rest := data[i:]
		switch {
		case bytes.HasPrefix(rest, f.prefix):
			f.inside, f.escape = true, false
			i += len(f.prefix)
		case bytes.HasPrefix(f.prefix, rest):
			// What there is so far could be a message's start: keep it for
			// the next write to settle.
			f.held = append([]byte(nil), rest...)
			return out
		default:
			out = append(out, 0x1b)
			i++
		}
	}
	return out
}
