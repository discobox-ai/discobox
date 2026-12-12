package execs

import (
	"context"
	"testing"
	"time"
)

// An ended run's output can still be on its way: a connection not yet past its
// snapshot has said nothing, which is not the same as having no more to say.
func TestDrainWaitsForAConnectionStillStarting(t *testing.T) {
	a := &rexAttach{ctx: context.Background()}
	feed := &rexFeed{done: make(chan struct{})}
	const starting = 3 * rexQuiet
	time.AfterFunc(starting, func() { feed.outputAt.Store(time.Now().UnixNano()) })
	began := time.Now()
	a.drain(feed)
	if waited := time.Since(began); waited < starting+rexQuiet {
		t.Errorf("drained after %v, before the connection's output", waited)
	}
}
