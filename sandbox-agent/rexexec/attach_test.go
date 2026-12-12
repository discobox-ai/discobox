//go:build linux

package rexexec

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A write outlives its caller's context for rex's answer, and one to a run
// whose program has exited is not sent.
func TestWriteWaitsOutItsAnswerAndSkipsAnExitedRun(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	written := make(chan struct{}, 2)
	r := New(Config{Socket: "/run/rex.sock"})
	r.current = &session{id: "session-1", ctl: fakeControl(t, 0, func(method string) {
		if strings.HasSuffix(method, ".write") {
			// The caller leaves before the answer does.
			cancel()
			time.Sleep(50 * time.Millisecond)
			written <- struct{}{}
		}
	})}
	ref := RunRef{Unit: "discobox-exec-ex_1", Block: "block-1"}
	if err := r.Write(ctx, ref, "input"); err != nil {
		t.Fatalf("write whose caller left: %v", err)
	}
	if len(written) != 1 {
		t.Fatalf("writes sent: %d", len(written))
	}
	run, err := r.run(ref)
	if err != nil {
		t.Fatal(err)
	}
	close(run.exited)
	if err := r.Write(t.Context(), ref, "late"); !errors.Is(err, ErrEnded) {
		t.Fatalf("write to an exited run: %v", err)
	}
	if len(written) != 1 {
		t.Fatalf("writes sent: %d", len(written))
	}
}

// A request that cannot be sent is given up at the call bound, however long its
// answer would be waited for, and takes the connection with it.
func TestSendIsBoundedByTheCallTimeout(t *testing.T) {
	stuck := make(chan struct{})
	ctl := fakeControl(t, 0, func(string) { <-stuck })
	t.Cleanup(func() { close(stuck) })
	// rex takes this one and stops reading.
	first, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := ctl.call(first, "stall", nil, nil); err == nil {
		t.Fatal("a call rex never answered")
	}
	long, cancelLong := context.WithTimeout(t.Context(), writeWait)
	defer cancelLong()
	started := time.Now()
	err := ctl.call(long, "big", map[string]any{"text": strings.Repeat("x", 16<<20)}, nil)
	if err == nil || time.Since(started) > 2*callTimeout {
		t.Fatalf("send to a rex that stopped reading: %v after %s", err, time.Since(started))
	}
	select {
	case <-ctl.done:
	case <-time.After(callTimeout):
		t.Fatal("the connection outlived a send cut off part way")
	}
}
