// Package ghostsnp reads Ghostty's terminal snapshot format, GHOSTSNP, which
// rex-server writes at the start of every terminal data stream, and draws a
// decoded snapshot as the escape sequences that repaint it (VT).
//
// The format is Ghostty's, documented and implemented in Zig under
// src/terminal/snapshot in github.com/ghostty-org/ghostty (MIT), with a
// machine-readable layout in that directory's snapshot.ksy. This is a decoder
// of format version 1, which Ghostty does not yet promise to keep: rex is not
// pinned, so a release of it may write what this does not read. Skip needs
// only the record framing, so it still consumes such a snapshot, and
// sandbox-agent/rexexec/snapshot_live_test.go, which CI runs against the
// newest rex, says when Decode stops reading what rex writes
// (ADR 26-12-08-817 §7).
package ghostsnp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// Magic is what every snapshot begins with.
const Magic = "GHOSTSNP"

// version is the format version this package decodes.
const version = 1

// Record tags. A reader skips a record whose tag it does not know.
const (
	tagTerminal     = 1
	tagScreen       = 2
	tagPage         = 3
	tagHistory      = 4
	tagReady        = 5
	tagFinish       = 6
	tagContinuation = 7
)

const (
	envelopeSize     = len(Magic) + 2
	recordHeaderSize = 10
	// maxRecord bounds one record's payload, far above what a page or a
	// terminal's state takes: a length past it is a stream that is not a
	// snapshot, not one to allocate for.
	maxRecord = 64 << 20
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ErrVersion is a snapshot of a format version this package does not decode.
var ErrVersion = errors.New("unsupported snapshot version")

// reader reads a snapshot's records, taking from the underlying reader exactly
// the bytes of each, so what follows the FINISH record is left unread.
type reader struct {
	src     io.Reader
	header  [recordHeaderSize]byte
	payload []byte
}

// envelope reads the magic and returns the format version.
func (r *reader) envelope() (uint16, error) {
	var head [envelopeSize]byte
	if _, err := io.ReadFull(r.src, head[:]); err != nil {
		return 0, fmt.Errorf("read the snapshot's envelope: %w", err)
	}
	if string(head[:len(Magic)]) != Magic {
		return 0, errors.New("not a terminal snapshot")
	}
	return binary.LittleEndian.Uint16(head[len(Magic):]), nil
}

// next reads one record. The payload is good until the following call.
func (r *reader) next() (tag uint16, payload []byte, err error) {
	if _, err := io.ReadFull(r.src, r.header[:]); err != nil {
		return 0, nil, fmt.Errorf("read a snapshot record: %w", noEOF(err))
	}
	tag = binary.LittleEndian.Uint16(r.header[0:])
	length := binary.LittleEndian.Uint32(r.header[2:])
	if length > maxRecord {
		return 0, nil, fmt.Errorf("snapshot record %d is %d bytes long", tag, length)
	}
	if cap(r.payload) < int(length) {
		r.payload = make([]byte, length)
	}
	payload = r.payload[:length]
	if _, err := io.ReadFull(r.src, payload); err != nil {
		return 0, nil, fmt.Errorf("read snapshot record %d: %w", tag, noEOF(err))
	}
	// The checksum covers the tag, the length and the payload.
	sum := crc32.Update(crc32.Checksum(r.header[:6], castagnoli), castagnoli, payload)
	if sum != binary.LittleEndian.Uint32(r.header[6:]) {
		return 0, nil, fmt.Errorf("snapshot record %d fails its checksum", tag)
	}
	return tag, payload, nil
}

// noEOF makes an end of input inside a snapshot the truncation it is.
func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// Skip consumes one snapshot, through its FINISH record, from src. It reads
// only the framing, so it passes a snapshot of any version that keeps it.
func Skip(src io.Reader) error {
	r := reader{src: src}
	if _, err := r.envelope(); err != nil {
		return err
	}
	for {
		tag, _, err := r.next()
		if err != nil {
			return err
		}
		if tag == tagFinish {
			return nil
		}
	}
}
