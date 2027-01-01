// Package inputqueue holds a stream's input between the goroutine that reads
// it and the one that writes it on, so that the reader need not wait on the
// writer: what an exec's frames carry can't be dropped, and a reader held
// behind a write stops seeing everything else its peer sends (a resize, a
// signal, its leaving).
//
// It is shared because both ends of the pool console's terminal need it: the
// control plane's relay, between the client and the helper's exec, and the
// agent's helper, between its stdin and the pty (ADR 26-12-11-469). The
// control plane's pump for a console command uses it too: it waits for room
// only with a client that did not agree flow control
// (pkg/execstream/inputwindow).
package inputqueue

import (
	"context"
	"sync"
)

// Queue is input waiting to be written: pushed up to a limit in bytes, by Push
// without waiting or by PushWait waiting for room, and taken in order.
type Queue struct {
	mu     sync.Mutex
	chunks [][]byte
	size   int
	limit  int
	closed bool
	// ready holds a wakeup for Next once there is a chunk or the end.
	ready chan struct{}
	// room holds a wakeup for PushWait once Next has taken a chunk.
	room chan struct{}
}

// New is a queue holding at most limit bytes.
func New(limit int) *Queue {
	return &Queue{limit: limit, ready: make(chan struct{}, 1), room: make(chan struct{}, 1)}
}

// Push queues chunk, which the queue then owns, and reports false, queuing
// nothing, when it would take the queue past its limit.
func (q *Queue) Push(chunk []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.size+len(chunk) > q.limit {
		return false
	}
	q.chunks = append(q.chunks, chunk)
	q.size += len(chunk)
	q.wake()
	return true
}

// PushWait queues chunk, which the queue then owns, waiting for Next to make
// room for it, and reports false, queuing nothing, when ctx ends first. An
// empty queue takes a chunk however large. It is for one pusher.
func (q *Queue) PushWait(ctx context.Context, chunk []byte) bool {
	for {
		q.mu.Lock()
		if q.size == 0 || q.size+len(chunk) <= q.limit {
			q.chunks = append(q.chunks, chunk)
			q.size += len(chunk)
			q.wake()
			q.mu.Unlock()
			return true
		}
		q.mu.Unlock()
		select {
		case <-q.room:
		case <-ctx.Done():
			return false
		}
	}
}

// Close ends the queue: Next returns what is queued, then false.
func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.wake()
}

func (q *Queue) wake() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// Next waits for the next chunk, or reports false once the queue is closed
// and empty.
func (q *Queue) Next() ([]byte, bool) {
	for {
		q.mu.Lock()
		if len(q.chunks) > 0 {
			chunk := q.chunks[0]
			q.chunks[0] = nil
			q.chunks = q.chunks[1:]
			q.size -= len(chunk)
			q.mu.Unlock()
			select {
			case q.room <- struct{}{}:
			default:
			}
			return chunk, true
		}
		if q.closed {
			q.mu.Unlock()
			return nil, false
		}
		q.mu.Unlock()
		<-q.ready
	}
}
