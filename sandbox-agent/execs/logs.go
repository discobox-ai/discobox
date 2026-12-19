package execs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// logBucketDuration is how often a live logger flushes to its LogSink on a
// timer. A bucket also flushes early if it crosses flushSizeThreshold, and
// always flushes (partial or not) when Close is called — see AsyncLogger.run.
const logBucketDuration = 15 * time.Second

// flushSizeThreshold flushes a bucket early once its buffered raw bytes cross
// this size, bounding both how stale a read of a still-running exec's log can
// be and how much output an unclean kill (OOM, SIGKILL, forced container
// stop) can lose, independent of the time-based trigger.
const flushSizeThreshold = 256 * 1024

// maxPendingBytes bounds the raw transcript bytes a logger holds and has not
// yet flushed: those queued and those run has taken into its bucket. Record
// blocks while a chunk would not fit, so an exec whose stdin or output outruns
// the store runs at the store's speed instead of growing the shim's heap
// without bound (ADR 26-12-09-997). Four buckets, so run can compress and
// insert one while the next fills.
const maxPendingBytes = 4 * flushSizeThreshold

// logEncoderWindow is the zstd window a logger compresses with. A bucket is
// compressed on its own (EncodeAll), so matches never reach past the one
// being flushed. A full bucket is flushSizeThreshold of output as base64 in
// JSON lines, one per recorded write: about 350 KiB when the writes are large,
// inside this window, and up to ~640 KiB when they are small reads (a
// spinner), where a match further back than the window is lost — measured, a
// ratio of 17.29 against 17.32 at the default window. zstd's default window is
// 8 MiB, and the encoder sizes its history and tables to the window: ~18 MB
// held for the shim's whole life, against ~2.6 MB at this size.
const logEncoderWindow = 512 * 1024

const zstdCodec = "zstd"

// flushTimeout bounds each individual flush write to the LogSink. It is
// deliberately its own fresh context rather than one derived from the
// exec-shim's lifetime context: the final drain-on-close flush (see Close)
// must not be aborted by the same SIGTERM that triggered shutdown.
const flushTimeout = 10 * time.Second

type LogStream string

// Log streams, matching the attach frames they are recorded alongside. A TTY
// exec records its single merged stream as stdout and never records stderr,
// exactly as it does on the wire: a reader should not be able to tell a TTY exec
// from a pipe exec that wrote nothing to stderr.
const (
	LogStreamInput  LogStream = "input"
	LogStreamStdout LogStream = "stdout"
	LogStreamStderr LogStream = "stderr"
)

type LogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Stream    LogStream `json:"stream"`
	Data      []byte    `json:"data"`
}

type logFileEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Stream    LogStream `json:"stream"`
	Data      string    `json:"data"`
}

// AsyncLogger batches an exec's transcript into a LogSink. Entries are
// buffered in memory and flushed as one compressed row per bucket, not one
// write per chunk, so a verbose or long-running exec does not turn into a
// stream of tiny sqlite transactions (see docs/adr/0028). What it holds is
// bounded by maxPendingBytes: Record waits for room rather than queueing past
// it (ADR 26-12-09-997).
type AsyncLogger struct {
	sink       LogSink
	execID     string
	encoder    *zstd.Encoder
	onFlushErr func(error)
	mu         sync.Mutex
	// cond wakes run for new entries or Close; room wakes a Record waiting
	// for pending to fall, or for Close.
	cond  *sync.Cond
	room  *sync.Cond
	queue []LogEntry
	// pending counts the raw bytes recorded and not yet flushed, wherever
	// they are: in queue, or taken by run and not yet through flushBucket.
	pending int
	// waiting counts the Records blocked for room or for their turn. run
	// flushes its open bucket at once while any is, rather than on its timer,
	// and does not finish after Close until each has queued what it holds.
	waiting int
	// nextTicket and serving admit Records in the order they were called, so
	// a chunk waiting for room is not overtaken, and starved, by smaller ones
	// that would fit.
	nextTicket uint64
	serving    uint64
	closed     bool
	wg         sync.WaitGroup
}

// NewAsyncLogger starts a logger that batches execID's transcript into sink.
// onFlushErr, if non-nil, is called (from the logger's background goroutine)
// whenever a flush to sink fails — for example because sqlite's busy_timeout
// was exceeded under multi-process write contention (see docs/adr/0028). A
// failed flush's bucket is otherwise dropped silently, so a caller that wants
// flush failures to be observable rather than silently lost data must supply
// this. It follows the same optional-callback shape as secretswatch.Watch's
// onError, keeping this package free of a logging dependency.
func NewAsyncLogger(sink LogSink, execID string, onFlushErr func(error)) (*AsyncLogger, error) {
	execID = strings.TrimSpace(execID)
	if sink == nil || execID == "" {
		return nil, nil
	}
	// A nil-writer encoder is only usable via EncodeAll, which is safe to call
	// repeatedly on one instance (klauspost/compress/zstd docs) — one encoder
	// is reused across every flush this logger does, rather than paying setup
	// cost per flush.
	//
	// Concurrency 1 because run is the only caller. The default is GOMAXPROCS
	// encoders, and EncodeAll takes them round-robin, so even one caller
	// touches every one. Each holds its own tables and history, ~18 MB
	// measured, and an exec-shim on a 64-CPU host grew to ~400 MB of them.
	encoder, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(logEncoderWindow))
	if err != nil {
		return nil, err
	}
	l := &AsyncLogger{sink: sink, execID: execID, encoder: encoder, onFlushErr: onFlushErr}
	l.cond = sync.NewCond(&l.mu)
	l.room = sync.NewCond(&l.mu)
	l.wg.Add(1)
	go l.run()
	return l, nil
}

// Record adds data to the transcript. It blocks while the logger already
// holds maxPendingBytes it has not flushed and data would not fit, until a
// flush makes room or the logger is closed; a chunk larger than the whole
// budget is taken once nothing else is held. Records are admitted in the
// order they were called. A Record waiting when Close is
// called still records its data, which the command has already taken or
// written; one called after Close records nothing.
func (l *AsyncLogger) Record(stream LogStream, data []byte) {
	if l == nil || len(data) == 0 {
		return
	}
	data = append([]byte(nil), data...)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	ticket := l.nextTicket
	l.nextTicket++
	for !l.closed && (ticket != l.serving || l.pending > 0 && l.pending+len(data) > maxPendingBytes) {
		l.waiting++
		// Tell run someone is waiting, so it flushes a part-filled bucket
		// now instead of on its timer.
		l.cond.Signal()
		l.room.Wait()
		l.waiting--
	}
	// The next ticket's turn; a closed logger admits every waiter at once.
	l.serving++
	l.room.Broadcast()
	// Stamped once it fits, so a chunk that waited is dated when it entered
	// the transcript, after every chunk already in it.
	l.queue = append(l.queue, LogEntry{
		Timestamp: time.Now().UTC(),
		Stream:    stream,
		Data:      data,
	})
	l.pending += len(data)
	l.cond.Signal()
}

func (l *AsyncLogger) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		l.cond.Signal()
		l.room.Broadcast()
	}
	l.mu.Unlock()
	l.wg.Wait()
	l.encoder.Close()
}

func (l *AsyncLogger) run() {
	defer l.wg.Done()
	var bucket []LogEntry
	var bucketStart time.Time
	var bucketRawSize int
	flush := func() {
		if len(bucket) == 0 {
			return
		}
		l.flushBucket(bucketStart, bucket)
		l.release(bucketRawSize)
		bucket = nil
		bucketRawSize = 0
	}
	for {
		entries, pressed, done := l.nextBatch(bucketStart, len(bucket) > 0)
		for _, entry := range entries {
			if len(bucket) == 0 {
				bucketStart = entry.Timestamp
			}
			bucket = append(bucket, entry)
			bucketRawSize += len(entry.Data)
			if bucketRawSize >= flushSizeThreshold {
				flush()
			}
		}
		if len(bucket) > 0 && (pressed || time.Since(bucketStart) >= logBucketDuration) {
			flush()
		}
		if done {
			flush()
			return
		}
	}
}

// release gives back the room a flushed bucket's bytes held, whether its
// flush succeeded or not, and wakes the Records waiting for it.
func (l *AsyncLogger) release(n int) {
	l.mu.Lock()
	l.pending -= n
	l.room.Broadcast()
	l.mu.Unlock()
}

// nextBatch blocks for new entries, waking early once logBucketDuration has
// elapsed since bucketStart if a bucket is already open, so a slow trickle of
// output still flushes on the timer instead of waiting indefinitely for the
// next chunk to arrive. It reports pressed when a Record is waiting for room,
// which only flushing the open bucket can give it, and done once the logger
// is closed and no Record is still waiting to queue what it holds.
func (l *AsyncLogger) nextBatch(bucketStart time.Time, haveBucket bool) (entries []LogEntry, pressed, done bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.queue) == 0 && (!l.closed || l.waiting > 0) {
		if haveBucket && l.waiting > 0 {
			return nil, true, false
		}
		if haveBucket {
			remaining := logBucketDuration - time.Since(bucketStart)
			if remaining <= 0 {
				return nil, false, false
			}
			timer := time.AfterFunc(remaining, l.cond.Signal)
			l.cond.Wait()
			timer.Stop()
			continue
		}
		l.cond.Wait()
	}
	entries = l.queue
	l.queue = nil
	return entries, l.waiting > 0, l.closed && l.waiting == 0
}

func (l *AsyncLogger) flushBucket(bucketStart time.Time, entries []LogEntry) {
	encoded, rawSize, ok := encodeLogChunk(l.encoder, entries)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	if err := l.sink.AppendExecLogChunk(ctx, l.execID, bucketStart, zstdCodec, encoded, rawSize); err != nil && l.onFlushErr != nil {
		l.onFlushErr(fmt.Errorf("flush exec log chunk: %w", err))
	}
}

// encodeLogChunk is entries as one chunk's compressed data, and their raw
// size; not ok when there is nothing to write.
func encodeLogChunk(encoder *zstd.Encoder, entries []LogEntry) (encoded []byte, rawSize int, ok bool) {
	var buf bytes.Buffer
	for _, entry := range entries {
		row := logFileEntry{
			Timestamp: entry.Timestamp.UTC(),
			Stream:    entry.Stream,
			Data:      base64.StdEncoding.EncodeToString(entry.Data),
		}
		data, err := json.Marshal(row)
		if err != nil {
			continue
		}
		buf.Write(data)
		buf.WriteByte('\n')
		rawSize += len(entry.Data)
	}
	if buf.Len() == 0 {
		return nil, 0, false
	}
	return encoder.EncodeAll(buf.Bytes(), nil), rawSize, true
}

// AppendLogEntries writes entries to an exec's transcript as one chunk, at
// once: for what the agent itself sends a rex run, which is little and
// seldom, beside the chunks its launcher writes. A transcript is read in
// time order whoever wrote each chunk (ReadExecLog).
func AppendLogEntries(ctx context.Context, sink LogSink, execID string, entries []LogEntry) error {
	if sink == nil || len(entries) == 0 {
		return nil
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(logEncoderWindow))
	if err != nil {
		return err
	}
	defer func() { _ = encoder.Close() }()
	encoded, rawSize, ok := encodeLogChunk(encoder, entries)
	if !ok {
		return nil
	}
	return sink.AppendExecLogChunk(ctx, execID, entries[0].Timestamp, zstdCodec, encoded, rawSize)
}

// ReadExecLog returns an exec's full transcript, decompressing and
// concatenating every chunk a LogSink holds for it, oldest first.
func ReadExecLog(ctx context.Context, sink LogSink, execID string) ([]LogEntry, error) {
	if sink == nil || strings.TrimSpace(execID) == "" {
		return nil, nil
	}
	chunks, err := sink.ListExecLogChunks(ctx, execID)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return nil, nil
	}
	// One decoder reused across every chunk (DecodeAll is safe to call
	// repeatedly on one instance), rather than paying setup cost per chunk.
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	var out []LogEntry
	for _, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := decodeLogChunk(decoder, chunk)
		if err != nil {
			return nil, fmt.Errorf("read exec log %s: %w", execID, err)
		}
		out = append(out, entries...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Timestamp.Before(out[j].Timestamp)
	})
	return out, nil
}

func decodeLogChunk(decoder *zstd.Decoder, chunk LogChunk) ([]LogEntry, error) {
	if chunk.Codec != zstdCodec {
		return nil, fmt.Errorf("unsupported log chunk codec %q", chunk.Codec)
	}
	raw, err := decoder.DecodeAll(chunk.Data, nil)
	if err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	var out []LogEntry
	for scanner.Scan() {
		var row logFileEntry
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return nil, err
		}
		data, err := base64.StdEncoding.DecodeString(row.Data)
		if err != nil {
			return nil, err
		}
		out = append(out, LogEntry{
			Timestamp: row.Timestamp.UTC(),
			Stream:    row.Stream,
			Data:      data,
		})
	}
	return out, scanner.Err()
}
