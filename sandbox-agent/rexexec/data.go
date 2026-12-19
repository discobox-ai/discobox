package rexexec

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"syscall"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec/ghostsnp"
)

// DataStream is a terminal block's output as a data connection carries it,
// with what is rex's and Discobox's own taken out: the snapshot it opens with,
// the in-band messages rex puts between the program's bytes, and a launcher's
// output marks (NewOutputMark). What is left is what the program wrote, which
// is what a transcript records (ADR 26-12-08-817 §4).
type DataStream struct {
	conn   *websocket.Conn
	filter apcFilter
	// opened is set once the snapshot has been passed.
	opened bool
	// rest is what a message held past the snapshot's end.
	rest []byte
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

// ProgramExit is how a block's program ended, as rex reports it.
type ProgramExit struct {
	// Code is the exit status, in the shell's convention for a signal (128
	// and the signal's number).
	Code int64
	// Error is why rex calls the end a failure, as the program's parent
	// would have read it ("exit status 7", "signal: terminated"), and empty
	// for a clean exit.
	Error string
}

// Exit is how the block's program ended as rex reports it, or nil while rex
// reports none: it reports one only once nothing holds the terminal.
func (d *RunData) Exit(ctx context.Context, session, block string) (*ProgramExit, error) {
	var process struct {
		LastExit *struct {
			Code  int64  `json:"exit_code"`
			Error string `json:"error"`
		} `json:"last_exit"`
	}
	if err := d.ctl.terminalMethod(ctx, session, block, "process", nil, &process); err != nil {
		return nil, err
	}
	if process.LastExit == nil {
		return nil, nil
	}
	exit := &ProgramExit{Code: process.LastExit.Code, Error: process.LastExit.Error}
	if name, ok := strings.CutPrefix(exit.Error, "signal: "); ok && exit.Code < 0 {
		exit.Code = signalExit(name)
	}
	return exit, nil
}

// signalExit is the exit status of a program a signal ended, from the signal
// as rex names it.
func signalExit(name string) int64 {
	name, _, _ = strings.Cut(name, " (")
	for number := range 64 {
		if syscall.Signal(number).String() == name {
			return int64(128 + number)
		}
	}
	return 128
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
	conn, err := dialWebSocket(ctx, socket, 0, "/api/data", dataProtocol)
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

// Snapshot decodes the snapshot the stream opens with, the terminal as it was
// when the connection was made; Read then returns the output after it. It is
// called before the first Read, or not at all. A snapshot that cannot be
// decoded is still passed, where its framing holds, and Read goes on.
func (d *DataStream) Snapshot(ctx context.Context, opts ghostsnp.Options) (*ghostsnp.Snapshot, error) {
	if d.opened {
		return nil, errors.New("the stream's snapshot has been read")
	}
	d.opened = true
	return ghostsnp.Decode(&messageReader{ctx: ctx, stream: d}, opts)
}

// Skip passes the snapshot the stream opens with, leaving Read to return the
// output after it. Read does so itself, so it is called only by a caller that
// needs to know the connection has got that far.
func (d *DataStream) Skip(ctx context.Context) error {
	if d.opened {
		return nil
	}
	d.opened = true
	first, err := d.message(ctx)
	if err != nil {
		return err
	}
	d.rest = first
	if !bytes.HasPrefix(first, []byte(ghostsnp.Magic)) {
		return nil
	}
	// A snapshot is as long as the scrollback makes it, over as many
	// messages.
	if err := ghostsnp.Skip(&messageReader{ctx: ctx, stream: d}); err != nil {
		return fmt.Errorf("pass the block's snapshot: %w", err)
	}
	return nil
}

// Read returns the next of the program's output, which may be empty when a
// message held only rex's own.
func (d *DataStream) Read(ctx context.Context) ([]byte, error) {
	if err := d.Skip(ctx); err != nil {
		return nil, err
	}
	if len(d.rest) > 0 {
		data := d.rest
		d.rest = nil
		return d.filter.write(data), nil
	}
	data, err := d.message(ctx)
	if err != nil {
		return nil, err
	}
	return d.filter.write(data), nil
}

func (d *DataStream) message(ctx context.Context) ([]byte, error) {
	_, data, err := d.conn.Read(ctx)
	return data, err
}

// messageReader reads the stream's messages as bytes, leaving what it has not
// been asked for in the stream.
type messageReader struct {
	ctx    context.Context //nolint:containedctx // Lives as long as the one decode it serves.
	stream *DataStream
}

func (r *messageReader) Read(p []byte) (int, error) {
	for len(r.stream.rest) == 0 {
		data, err := r.stream.message(r.ctx)
		if err != nil {
			return 0, err
		}
		r.stream.rest = data
	}
	n := copy(p, r.stream.rest)
	r.stream.rest = r.stream.rest[n:]
	return n, nil
}

// Marked reports whether mark, from NewOutputMark, is the last output mark
// Read has passed. Call it from the goroutine that reads.
func (d *DataStream) Marked(mark []byte) bool {
	return len(mark) > 0 && bytes.Equal(d.filter.mark, mark)
}

// An output mark is an APC string, which terminals ignore, around a name of
// its own, so that no program can have written it beforehand.
const (
	markPrefix = "\x1b_discobox;mark;"
	markSuffix = "\x1b\\"
	markName   = 16
	markLength = len(markPrefix) + 2*markName + len(markSuffix)
)

// NewOutputMark returns bytes for a run's launcher to write to its program's
// terminal to learn when its data stream has carried everything written there
// before: the stream carries the mark in turn, and reports it (Marked).
func NewOutputMark() []byte {
	var name [markName]byte
	_, _ = rand.Read(name[:])
	return []byte(markPrefix + hex.EncodeToString(name[:]) + markSuffix)
}

// Close ends the data connection.
func (d *DataStream) Close() error { return d.conn.CloseNow() }

// apcFilter takes rex's in-band messages, ESC _ rex1;<nonce>;<json> ESC \,
// and output marks (NewOutputMark) out of a byte stream that may split one
// anywhere. Only a message carrying this connection's nonce is rex's: a
// program printing the same introducer would have to know a nonce chosen for
// the connection. A mark is taken out only whole.
type apcFilter struct {
	prefix []byte
	// held is the end of the last write that may begin a message.
	held []byte
	// inside is set while a message is being skipped; escape while its last
	// byte was ESC.
	inside, escape bool
	// mark is the last output mark taken out.
	mark []byte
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
		case len(rest) >= markLength && bytes.HasPrefix(rest, []byte(markPrefix)) &&
			string(rest[markLength-len(markSuffix):markLength]) == markSuffix:
			f.mark = append([]byte(nil), rest[:markLength]...)
			i += markLength
		case bytes.HasPrefix(f.prefix, rest), bytes.HasPrefix([]byte(markPrefix), rest),
			len(rest) < markLength && bytes.HasPrefix(rest, []byte(markPrefix)):
			// What there is so far could be a message's or a mark's start:
			// keep it for the next write to settle.
			f.held = append([]byte(nil), rest...)
			return out
		default:
			out = append(out, 0x1b)
			i++
		}
	}
	return out
}
