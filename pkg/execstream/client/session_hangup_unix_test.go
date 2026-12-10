//go:build !windows

package client

import (
	"context"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// A session that outlives its attach treats a hangup as the attach going away:
// Run ends as a detach and the remote is sent nothing, so the program it was
// showing keeps running.
func TestHangupDetachesWithoutForwardingWhenAsked(t *testing.T) {
	conn, remote := newPipe(t)
	console := newFakeConsole()
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Console: console, Kind: "test", DetachOnHangup: true,
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	console.deliver(t, testHangupSignal)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v on a hangup, want a detach", err)
		}
		if !s.HungUp() {
			t.Fatal("a hangup detach is not reported as a hangup")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session still running 3s after a hangup")
	}
	// Run closed the connection, so the remote reads what was sent and then
	// the end of the stream: a Signal frame would come first.
	if f, err := frame.Read(remote); err == nil {
		t.Fatalf("remote got %+v on a hangup, want nothing", f)
	}
}

// A one-off command gets its hangup, as ssh delivers it: without
// DetachOnHangup it is forwarded like any other signal, and the session goes on.
func TestHangupIsForwardedByDefault(t *testing.T) {
	conn, remote := newPipe(t)
	console := newFakeConsole()
	s := New(Options{
		Conn: conn, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Console: console, Kind: "test",
	})
	go func() { _ = s.Run(context.Background()) }()

	console.deliver(t, testHangupSignal)
	console.deliver(t, syscall.SIGTERM)
	got := readFrames(t, remote, 2)
	if string(got[0].Payload) != "HUP" || string(got[1].Payload) != "TERM" {
		t.Fatalf("frames = %+v, want HUP then TERM", got)
	}
}
