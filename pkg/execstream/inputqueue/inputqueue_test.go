package inputqueue

import (
	"context"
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

// PushWait waits at the bound for Next to make room, takes a chunk larger than
// the bound into an empty queue, and gives up when its context ends.
func TestPushWaitWaitsForRoom(t *testing.T) {
	q := New(2)
	if !q.PushWait(context.Background(), []byte("abc")) {
		t.Fatal("an empty queue refused a chunk")
	}
	pushed := make(chan bool)
	go func() { pushed <- q.PushWait(context.Background(), []byte("d")) }()
	select {
	case <-pushed:
		t.Fatal("push past the bound did not wait")
	case <-time.After(20 * time.Millisecond):
	}
	_, _ = q.Next()
	select {
	case ok := <-pushed:
		if !ok {
			t.Fatal("push refused after next freed the room")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("push did not wake for room")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if q.PushWait(ctx, []byte("ee")) {
		t.Fatal("push past the bound taken with its context ended")
	}
}
