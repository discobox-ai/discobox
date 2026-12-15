package provision

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// maxReadLine bounds a line read back: a log written before lines were
// stamped, and so before they were cut, may hold one of any length.
const maxReadLine = 64 << 10

// readChunk is how much of a log is read at a time.
const readChunk = 64 << 10

// maxFollowRead bounds what one Next reads of one item's log: a follower
// that fell behind catches up a bounded piece at a time, the rest left for
// the polls after it.
const maxFollowRead = 1 << 20

// LogReader reads features' logs, the way the agent serves them (ADR
// 26-11-25-752 §4): each item's older log and then its current one, every
// item's lines merged in time order, the run's alone when Run is set, every
// line redacted (§5). Read reads what is there; Next, afterwards, what has
// been written since. What it holds is bounded by the tail asked for and by
// a chunk per item, never by the size of a log.
type LogReader struct {
	// Dir is the logs' directory, LogDir on a box.
	Dir string
	// Items are the features read, in the order ties between them keep.
	Items []string
	// Run, when set, is the only run whose lines are read.
	Run int

	cursors []*logCursor
	chunk   []byte
}

// logCursor is where the reader is in one item's log: the file it holds
// open, what it has read of it, and what it holds of a line not yet ended.
type logCursor struct {
	item    string
	path    string
	file    *os.File
	info    fs.FileInfo
	pending []byte
	// since, when set, is the earliest run whose lines are read: an item
	// added to a follow reads its log from the start, which until the run
	// rotates it is the run before's.
	since int
}

// Read sends the last tail lines of what the items' logs hold, merged, and
// leaves the reader at the end of each current log for Next. With tail 0 it
// sends every line, merging the logs as it reads them rather than reading
// them first.
func (r *LogReader) Read(tail int, send func(provisionspec.LogRecord) error) error {
	r.Close()
	if tail == 0 {
		return r.readAll(send)
	}
	byItem := make([][]provisionspec.LogRecord, len(r.Items))
	for i, item := range r.Items {
		path := filepath.Join(r.Dir, item+".log")
		keep := func(record provisionspec.LogRecord) {
			byItem[i] = append(byItem[i], record)
			if len(byItem[i]) > 2*tail {
				byItem[i] = append(byItem[i][:0], byItem[i][len(byItem[i])-tail:]...)
			}
		}
		if err := r.readOlder(item, OlderLog(path), tail, keep); err != nil {
			return err
		}
		cursor := &logCursor{item: item, path: path}
		r.cursors = append(r.cursors, cursor)
		if err := cursor.open(); err != nil {
			return err
		}
		if cursor.file != nil {
			if err := tailFrom(cursor.file, cursor.info.Size(), r.window(tail, maxLogLine)); err != nil {
				return err
			}
			if _, err := r.drain(cursor, false, keep, 0); err != nil {
				return err
			}
		}
		if len(byItem[i]) > tail {
			byItem[i] = byItem[i][len(byItem[i])-tail:]
		}
	}
	merged := mergeRecords(byItem)
	if len(merged) > tail {
		merged = merged[len(merged)-tail:]
	}
	for _, record := range merged {
		if err := send(record); err != nil {
			return err
		}
	}
	return nil
}

// logSource is one item's logs as readAll reads them: the parts left to
// read, its older log and then its current one, and the records read from
// them and not yet sent.
type logSource struct {
	parts  []logPart
	queued []provisionspec.LogRecord
}

// logPart is one log of an item; final is one nothing more is written to.
type logPart struct {
	cursor *logCursor
	final  bool
}

// readAll sends every line of the items' logs, merged in time order by
// mergeRecords' rule (earliestHead), holding at most a chunk's lines per
// item.
func (r *LogReader) readAll(send func(provisionspec.LogRecord) error) error {
	// Filled as the logs are opened, so a log that fails to open leaves no
	// unfilled entry for the cleanup to read.
	sources := make([]*logSource, 0, len(r.Items))
	defer func() {
		for _, source := range sources {
			for _, part := range source.parts {
				if part.final {
					part.cursor.closeFile()
				}
			}
		}
	}()
	for _, item := range r.Items {
		path := filepath.Join(r.Dir, item+".log")
		source := &logSource{}
		sources = append(sources, source)
		older := &logCursor{item: item, path: OlderLog(path)}
		if err := older.open(); err != nil {
			return err
		}
		if older.file != nil {
			source.parts = append(source.parts, logPart{cursor: older, final: true})
		}
		cursor := &logCursor{item: item, path: path}
		r.cursors = append(r.cursors, cursor)
		if err := cursor.open(); err != nil {
			return err
		}
		if cursor.file != nil {
			source.parts = append(source.parts, logPart{cursor: cursor})
		}
	}
	for {
		for _, source := range sources {
			if err := r.fill(source); err != nil {
				return err
			}
		}
		next := earliestHead(len(sources), func(i int) (provisionspec.LogRecord, bool) {
			if len(sources[i].queued) == 0 {
				return provisionspec.LogRecord{}, false
			}
			return sources[i].queued[0], true
		})
		if next < 0 {
			return nil
		}
		record := sources[next].queued[0]
		sources[next].queued = sources[next].queued[1:]
		if err := send(record); err != nil {
			return err
		}
	}
}

// fill reads an item's logs on until it has a record to send or none are
// left.
func (r *LogReader) fill(source *logSource) error {
	for len(source.queued) == 0 && len(source.parts) > 0 {
		part := source.parts[0]
		ended, err := r.drain(part.cursor, part.final, func(record provisionspec.LogRecord) {
			source.queued = append(source.queued, record)
		}, readChunk)
		if err != nil {
			return err
		}
		if ended {
			if part.final {
				part.cursor.closeFile()
			}
			source.parts = source.parts[1:]
		}
	}
	return nil
}

// Add reads item too, from the start of its current log, its lines of run
// and the runs after it: a feature the box came to provision after the
// reader started, every line of whose run is new to the follow.
func (r *LogReader) Add(item string, run int) {
	r.Items = append(r.Items, item)
	r.cursors = append(r.cursors, &logCursor{item: item, path: filepath.Join(r.Dir, item+".log"), since: run})
}

// Next is the lines written to the items' logs since Read or the last Next,
// merged, at most maxFollowRead bytes of each item's log: what is past it is
// the next call's. A log the next run started anew is read from its start,
// once what was left of the one before has been.
func (r *LogReader) Next() ([]provisionspec.LogRecord, error) {
	byItem := make([][]provisionspec.LogRecord, len(r.cursors))
	for i, cursor := range r.cursors {
		keep := func(record provisionspec.LogRecord) { byItem[i] = append(byItem[i], record) }
		info, err := os.Stat(cursor.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			info = nil
		case err != nil:
			return nil, err
		}
		rotated := cursor.file != nil && (info == nil || !os.SameFile(info, cursor.info))
		if cursor.file != nil {
			ended, err := r.drain(cursor, rotated, keep, maxFollowRead)
			if err != nil {
				return nil, err
			}
			if !ended {
				continue
			}
		}
		if info != nil && (cursor.file == nil || rotated) {
			cursor.closeFile()
			if err := cursor.open(); err != nil {
				return nil, err
			}
			if cursor.file != nil {
				if _, err := r.drain(cursor, false, keep, maxFollowRead); err != nil {
					return nil, err
				}
			}
		}
	}
	return mergeRecords(byItem), nil
}

// Close lets go of the logs.
func (r *LogReader) Close() {
	for _, cursor := range r.cursors {
		cursor.closeFile()
	}
	r.cursors = nil
}

func (c *logCursor) open() error {
	file, err := os.Open(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	c.file, c.info, c.pending = file, info, nil
	return nil
}

func (c *logCursor) closeFile() {
	if c.file != nil {
		c.file.Close()
	}
	c.file, c.info, c.pending = nil, nil, nil
}

// window is how much of a log's end holds its last tail lines, each at most
// line long behind its prefix; -1, the whole log, for every line, or for one
// run's lines, which can be anywhere in it.
func (r *LogReader) window(tail, line int) int64 {
	if tail <= 0 || r.Run != 0 {
		return -1
	}
	return int64(tail) * int64(line+128)
}

// tailFrom moves file, of size, to where the last window bytes start, past
// the line it lands in, so reading a log's tail reads that much of it and
// not the whole: a run's log is not bounded until the next run rotates it,
// and a log written before lines were stamped never was. A window of -1 is
// the whole file.
func tailFrom(file *os.File, size, window int64) error {
	if window < 0 || size <= window {
		return nil
	}
	// From the byte before the window, which says whether the window starts
	// a line, to the end of the line it lands in.
	from := size - window - 1
	head := make([]byte, maxReadLine+1)
	n, err := file.ReadAt(head, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	start := from + 1
	if end := bytes.IndexByte(head[:n], '\n'); end >= 0 {
		start = from + int64(end) + 1
	}
	_, err = file.Seek(start, io.SeekStart)
	return err
}

// drain reads what the cursor's file holds past where it was, each ended
// line a record, a chunk at a time, until the file's end, or, with a budget,
// once it has read that many bytes; it reports whether it reached the end.
// final is a file nothing more will be written to: at its end, what it
// holds of a line not ended is a line too.
func (r *LogReader) drain(cursor *logCursor, final bool, keep func(provisionspec.LogRecord), budget int64) (bool, error) {
	if r.chunk == nil {
		r.chunk = make([]byte, readChunk)
	}
	var read int64
	for budget <= 0 || read < budget {
		n, err := cursor.file.Read(r.chunk)
		read += int64(n)
		// Lines are read out of the chunk itself; only a line it began and
		// did not end is copied, to be read with the next.
		data := r.chunk[:n]
		if len(cursor.pending) > 0 {
			data = append(cursor.pending, data...)
		}
		for {
			end := bytes.IndexByte(data, '\n')
			if end < 0 {
				break
			}
			r.emit(cursor, string(data[:end]), keep)
			data = data[end+1:]
		}
		// A line held past what a line read back may be is cut there, so
		// what is held stays bounded.
		if len(data) > maxReadLine {
			r.emit(cursor, string(data[:maxReadLine]), keep)
			data = nil
		}
		cursor.pending = append(cursor.pending[:0], data...)
		if errors.Is(err, io.EOF) || n == 0 && err == nil {
			if final && len(cursor.pending) > 0 {
				r.emit(cursor, string(cursor.pending), keep)
				cursor.pending = nil
			}
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// readOlder reads an item's older log, the last tail lines' worth of it.
func (r *LogReader) readOlder(item, path string, tail int, keep func(provisionspec.LogRecord)) error {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	// A log written before lines were stamped holds lines as long as a
	// line read back may be.
	if err := tailFrom(file, info.Size(), r.window(tail, maxReadLine)); err != nil {
		return err
	}
	_, err = r.drain(&logCursor{item: item, file: file}, true, keep, 0)
	return err
}

// emit makes a line of cursor's log a record, if the reader's run, and the
// cursor's earliest, select it.
func (r *LogReader) emit(cursor *logCursor, line string, keep func(provisionspec.LogRecord)) {
	if len(line) > maxReadLine {
		line = line[:maxReadLine]
	}
	record := provisionspec.LogRecord{Item: cursor.item}
	parsed, ok := parseLogLine(line)
	if ok {
		record.Time, record.Run, record.Step, record.Stream, record.Text = parsed.time, parsed.run, parsed.step, streamOf(parsed.mark), parsed.text
	} else {
		record.Text = line
	}
	if r.Run != 0 && record.Run != r.Run || record.Run < cursor.since {
		return
	}
	record.Text = RedactLine(record.Text)
	keep(record)
}

func streamOf(mark byte) provisionspec.LogStream {
	switch mark {
	case markStdout:
		return provisionspec.LogStdout
	case markStderr:
		return provisionspec.LogStderr
	}
	return provisionspec.LogAgent
}

// mergeRecords merges each item's records, each list in its own order, by
// time: of the heads of the lists, the earliest goes first, and of heads
// whose times tie, the earlier item's. A line with no time is earliest.
func mergeRecords(byItem [][]provisionspec.LogRecord) []provisionspec.LogRecord {
	total := 0
	for _, records := range byItem {
		total += len(records)
	}
	merged := make([]provisionspec.LogRecord, 0, total)
	heads := make([]int, len(byItem))
	for {
		next := earliestHead(len(byItem), func(i int) (provisionspec.LogRecord, bool) {
			if heads[i] == len(byItem[i]) {
				return provisionspec.LogRecord{}, false
			}
			return byItem[i][heads[i]], true
		})
		if next < 0 {
			return merged
		}
		merged = append(merged, byItem[next][heads[next]])
		heads[next]++
	}
}

// earliestHead is the merge's one rule: of n items' next records (head says
// each, and whether it has one), the item whose is earliest, the earlier
// item when times tie; -1 when none has one.
func earliestHead(n int, head func(int) (provisionspec.LogRecord, bool)) int {
	next := -1
	var earliest provisionspec.LogRecord
	for i := range n {
		record, ok := head(i)
		if ok && (next < 0 || record.Time.Before(earliest.Time)) {
			next, earliest = i, record
		}
	}
	return next
}
