package inputqueue

import (
	"testing"
	"time"
)

// The queue never waits: it takes chunks up to its limit in bytes, however
// small each is, refuses the one past it, and hands what it holds on in
// order, then its end.
func TestQueueIsBoundedByBytesAndKeepsOrder(t *testing.T) {
	q := New(10)
	for i := range 10 {
		if !q.Push([]byte{byte(i)}) {
			t.Fatalf("push %d refused under the limit", i)
		}
	}
	if q.Push([]byte{10}) {
		t.Fatal("push past the limit taken")
	}
	q.Close()
	for i := range 10 {
		chunk, ok := q.Next()
		if !ok || len(chunk) != 1 || chunk[0] != byte(i) {
			t.Fatalf("next %d = %v %v", i, chunk, ok)
		}
	}
	if _, ok := q.Next(); ok {
		t.Fatal("next after the end")
	}
}

// Room taken by Next is room for Push again, and Next waits for a push.
func TestNextWaitsAndFreesRoom(t *testing.T) {
	q := New(2)
	got := make(chan []byte)
	go func() {
		chunk, _ := q.Next()
		got <- chunk
	}()
	time.Sleep(10 * time.Millisecond)
	if !q.Push([]byte("ab")) {
		t.Fatal("push refused")
	}
	select {
	case chunk := <-got:
		if string(chunk) != "ab" {
			t.Fatalf("next = %q", chunk)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("next did not wake for a push")
	}
	if !q.Push([]byte("cd")) {
		t.Fatal("push refused after next freed the room")
	}
}
