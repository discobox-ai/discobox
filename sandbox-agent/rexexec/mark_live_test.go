//go:build linux

package rexexec

import (
	"bytes"
	"context"
	"testing"
)

// A launcher learns that its program's output is all in from a mark it writes
// to the terminal after it (NewOutputMark): rex passes it to the data stream,
// after what was written before it.
func TestLiveOutputMark(t *testing.T) {
	ctl, session, socket := liveRex(t)
	mark := NewOutputMark()
	// Raw, so what is written is what the terminal reads; started late, so
	// the data connection is open for it.
	block, err := ctl.openTerminal(t.Context(), session, "mark",
		[]string{"/bin/sh", "-c", "stty raw -echo; sleep 1; printf 'last words'; printf %s \"$0\"; exec sleep 600", string(mark)},
		nil, liveRows, liveCols)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctl.closeBlock(context.WithoutCancel(t.Context()), session, block) })
	ticket, err := ctl.dataTicket(t.Context(), session, block)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := DialData(t.Context(), socket, ticket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	var output []byte
	for !stream.Marked(mark) {
		data, err := stream.Read(ctx)
		if err != nil {
			t.Fatalf("rex did not carry the mark: %v; read %q", err, output)
		}
		output = append(output, data...)
	}
	if !bytes.Equal(output, []byte("last words")) {
		t.Fatalf("read %q before the mark, want %q", output, "last words")
	}
}
