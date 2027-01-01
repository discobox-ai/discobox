package execs

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"time"
)

// heldBack waits until a Record is blocked waiting for room, or until done
// closes; it reports which.
func heldBack(t *testing.T, logger *AsyncLogger, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case <-done:
			return false
		default:
		}
		logger.mu.Lock()
		waiting := logger.waiting > 0
		logger.mu.Unlock()
		if waiting {
			return true
		}
		if time.Now().After(deadline) {
			t.Fatal("no Record waited for room, and the recorder did not finish, within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// A store slower than an exec's input left every chunk the shim recorded on
// its heap: `yes | discobox exec … -- cat >/dev/null` grew a shim to 6.9 GB
// until it was OOM-killed (#2248). What the logger holds unflushed is bounded,
// counting the batch run has taken as well as the queue (ADR 26-12-09-997).
func TestAsyncLoggerMemoryIsBoundedWhenTheSinkFallsBehind(t *testing.T) {
	const chunk, total, limit = 32 << 10, 64 << 20, 16 << 20
	sink := newFakeLogSink()
	sink.gate = make(chan struct{})
	logger, err := NewAsyncLogger(sink, "ex_test", nil)
	if err != nil {
		t.Fatal(err)
	}
	heap := func() int64 {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}
	before := heap()
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		data := make([]byte, chunk)
		for range total / chunk {
			logger.Record(LogStreamInput, data)
		}
	}()
	// A logger that holds back leaves the recorder blocked; one that keeps
	// everything lets it finish.
	select {
	case <-recorded:
	case <-time.After(time.Second):
	}
	grew := heap() - before
	close(sink.gate)
	<-recorded
	logger.Close()
	if grew > limit {
		t.Fatalf("logger holds %d MiB after %d MiB of input its sink had not taken, want at most %d MiB", grew>>20, total>>20, limit>>20)
	}
}

// Held back is not dropped: once the store catches up, every byte recorded is
// in the transcript, in the order it was recorded.
func TestAsyncLoggerKeepsEveryChunkItHeldBack(t *testing.T) {
	const chunk = 32 << 10
	sink := newFakeLogSink()
	sink.gate = make(chan struct{})
	logger, err := NewAsyncLogger(sink, "exec_held", nil)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		for i := range 4 * maxPendingBytes / chunk {
			data := bytes.Repeat([]byte{byte(i)}, chunk)
			want.Write(data)
			logger.Record(LogStreamStdout, data)
		}
	}()
	if !heldBack(t, logger, recorded) {
		t.Fatal("every chunk was recorded while the sink took none, want Record held back")
	}
	close(sink.gate)
	<-recorded
	logger.Close()

	entries, err := ReadExecLog(context.Background(), sink, "exec_held")
	if err != nil {
		t.Fatalf("read exec log: %v", err)
	}
	var got bytes.Buffer
	for _, entry := range entries {
		got.Write(entry.Data)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("transcript has %d bytes, want the %d recorded, in order", got.Len(), want.Len())
	}
}

// A Record waiting for room must not outlive its logger, and must not lose
// what it holds: the shim records input after the command has taken it, so a
// Record still waiting when the exec ends and Close is called holds bytes the
// command read. Close frees it, and its data is in the transcript.
func TestAsyncLoggerCloseKeepsAHeldBackRecord(t *testing.T) {
	sink := newFakeLogSink()
	sink.gate = make(chan struct{})
	logger, err := NewAsyncLogger(sink, "exec_close", nil)
	if err != nil {
		t.Fatal(err)
	}
	logger.Record(LogStreamStdout, make([]byte, maxPendingBytes))
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		logger.Record(LogStreamInput, []byte("late"))
	}()
	if !heldBack(t, logger, recorded) {
		t.Fatal("a Record past the budget returned while the sink took nothing")
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		logger.Close()
	}()
	select {
	case <-recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not free the Record waiting for room")
	}
	close(sink.gate)
	<-closed
	logger.Record(LogStreamInput, []byte("after"))
	entries, err := ReadExecLog(context.Background(), sink, "exec_close")
	if err != nil {
		t.Fatalf("read exec log: %v", err)
	}
	var late, after bool
	for _, entry := range entries {
		late = late || string(entry.Data) == "late"
		after = after || string(entry.Data) == "after"
	}
	if !late {
		t.Fatal("the Record waiting when Close was called is not in the transcript")
	}
	if after {
		t.Fatal("a Record called after Close is in the transcript")
	}
}

// A chunk bigger than the room left (a one-shot attach sends its whole stdin
// as one frame) waits for the open bucket, which alone would flush only on
// its 15s timer. A waiting Record flushes it at once.
func TestAsyncLoggerFlushesTheOpenBucketForAWaitingRecord(t *testing.T) {
	sink := newFakeLogSink()
	logger, err := NewAsyncLogger(sink, "exec_big", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	logger.Record(LogStreamStdout, []byte("prompt$ "))
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		logger.Record(LogStreamInput, make([]byte, 2*maxPendingBytes))
	}()
	select {
	case <-recorded:
	case <-time.After(2 * time.Second):
		t.Fatal("a chunk past the budget waited on the open bucket's timer")
	}
}

// Smaller chunks that would fit must not overtake a waiting one: a command
// writing output steadily would otherwise keep the logger from ever holding
// nothing, and a one-shot attach's stdin frame behind it would wait as long
// as the output lasts.
func TestAsyncLoggerAdmitsAWaitingChunkUnderSteadyOutput(t *testing.T) {
	sink := newFakeLogSink()
	logger, err := NewAsyncLogger(sink, "exec_fair", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	stop := make(chan struct{})
	writing := make(chan struct{})
	go func() {
		defer close(writing)
		line := []byte("building...\r\n")
		for {
			select {
			case <-stop:
				return
			default:
				logger.Record(LogStreamStdout, line)
			}
		}
	}()
	defer func() {
		close(stop)
		<-writing
	}()
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		logger.Record(LogStreamInput, make([]byte, 2*maxPendingBytes))
	}()
	select {
	case <-recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("a chunk past the budget was overtaken by steady output for 5s")
	}
}
