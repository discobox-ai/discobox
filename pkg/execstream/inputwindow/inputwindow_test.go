package inputwindow

import (
	"errors"
	"net"
	"testing"
	"time"
)

// The window grants what room it has, never more than asked, waits at none,
// and an acknowledgement makes room again.
func TestWindowGrantsAndWaitsForRoom(t *testing.T) {
	w := New()
	if n, err := w.Take(Size - 10); n != Size-10 || err != nil {
		t.Fatalf("take = %d %v", n, err)
	}
	if n, err := w.Take(100); n != 10 || err != nil {
		t.Fatalf("take past the room = %d %v, want the 10 left", n, err)
	}
	granted := make(chan int)
	go func() {
		n, _ := w.Take(100)
		granted <- n
	}()
	select {
	case n := <-granted:
		t.Fatalf("a full window granted %d", n)
	case <-time.After(20 * time.Millisecond):
	}
	total, err := DecodeAck(EncodeAck(40))
	if err != nil {
		t.Fatal(err)
	}
	w.Acknowledge(total)
	select {
	case n := <-granted:
		if n != 40 {
			t.Fatalf("take after an acknowledgement = %d, want 40", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an acknowledgement did not wake the wait")
	}
}

// Closing ends a wait, with an error that reads as a closed connection.
func TestWindowCloseEndsAWait(t *testing.T) {
	w := New()
	_, _ = w.Take(Size)
	waited := make(chan error)
	go func() {
		_, err := w.Take(1)
		waited <- err
	}()
	w.Close()
	select {
	case err := <-waited:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not end the wait")
	}
}
