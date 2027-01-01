package execs

import (
	"context"
	"slices"
	"sync"
	"time"
)

// fakeLogSink is an in-memory LogSink test double, standing in for the
// sqlite-backed store.Store the real exec-shim process opens (see
// docs/adr/0028). It's shared by tests in this package that exercise
// AsyncLogger/ReadExecLog through a real shim run.
type fakeLogSink struct {
	mu     sync.Mutex
	chunks map[string][]LogChunk
	// failAppend, if non-nil, is returned by AppendExecLogChunk instead of
	// recording the chunk — used to exercise AsyncLogger's onFlushErr path.
	failAppend error
	// gate, if non-nil, holds every AppendExecLogChunk until it is closed: a
	// store slower than the exec's input and output.
	gate chan struct{}
}

func newFakeLogSink() *fakeLogSink {
	return &fakeLogSink{chunks: map[string][]LogChunk{}}
}

func (s *fakeLogSink) AppendExecLogChunk(_ context.Context, execID string, bucketStart time.Time, codec string, data []byte, rawSize int) error {
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failAppend != nil {
		return s.failAppend
	}
	s.chunks[execID] = append(s.chunks[execID], LogChunk{
		BucketStart: bucketStart,
		Codec:       codec,
		Data:        append([]byte{}, data...),
		RawSize:     rawSize,
	})
	return nil
}

func (s *fakeLogSink) ListExecLogChunks(_ context.Context, execID string) ([]LogChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]LogChunk{}, s.chunks[execID]...), nil
}

func (s *fakeLogSink) DeleteExecLog(_ context.Context, execID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.chunks, execID)
	return nil
}

func (s *fakeLogSink) DeleteExecLogsBefore(_ context.Context, before time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, chunks := range s.chunks {
		s.chunks[id] = slices.DeleteFunc(chunks, func(c LogChunk) bool { return c.BucketStart.Before(before) })
	}
	return nil
}
