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

// LogReader reads features' logs, the way the agent serves them (ADR
// 26-11-25-752 §4): each item's older log and then its current one, every
// item's lines merged in time order, the run's alone when Run is set, every
// line redacted (§5). Read reads what is there; Next, afterwards, what has
// been written since.
type LogReader struct {
	// Dir is the logs' directory, LogDir on a box.
	Dir string
	// Items are the features read, in the order ties between them keep.
	Items []string
	// Run, when set, is the only run whose lines are read.
	Run int

	cursors []*logCursor
}

// logCursor is where the reader is in one item's current log: the file it
// holds open, what it has read of it, and what it holds of a line not yet
// ended.
type logCursor struct {
	item    string
	path    string
	file    *os.File
	info    fs.FileInfo
	pending []byte
}

// Read is the last tail lines of what the items' logs hold, every line when
// tail is 0, and leaves the reader at the end of each current log for Next.
func (r *LogReader) Read(tail int) ([]provisionspec.LogRecord, error) {
	r.Close()
	byItem := make([][]provisionspec.LogRecord, len(r.Items))
	for i, item := range r.Items {
		path := filepath.Join(r.Dir, item+".log")
		keep := func(record provisionspec.LogRecord) {
			byItem[i] = append(byItem[i], record)
			if tail > 0 && len(byItem[i]) > 2*tail {
				byItem[i] = append(byItem[i][:0], byItem[i][len(byItem[i])-tail:]...)
			}
		}
		if err := r.readOlder(item, OlderLog(path), tail, keep); err != nil {
			return nil, err
		}
		cursor := &logCursor{item: item, path: path}
		r.cursors = append(r.cursors, cursor)
		if err := cursor.open(); err != nil {
			return nil, err
		}
		if cursor.file != nil {
			if err := tailFrom(cursor.file, cursor.info.Size(), r.window(tail, maxLogLine)); err != nil {
				return nil, err
			}
			if err := r.drain(cursor, false, keep); err != nil {
				return nil, err
			}
		}
		if tail > 0 && len(byItem[i]) > tail {
			byItem[i] = byItem[i][len(byItem[i])-tail:]
		}
	}
	merged := mergeRecords(byItem)
	if tail > 0 && len(merged) > tail {
		merged = merged[len(merged)-tail:]
	}
	return merged, nil
}

// Next is the lines written to the items' logs since Read or the last Next,
// merged. A log the next run started anew is read from its start, once what
// was left of the one before has been.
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
		if cursor.file != nil {
			if err := r.drain(cursor, info == nil || !os.SameFile(info, cursor.info), keep); err != nil {
				return nil, err
			}
		}
		if info != nil && (cursor.file == nil || !os.SameFile(info, cursor.info)) {
			cursor.closeFile()
			if err := cursor.open(); err != nil {
				return nil, err
			}
			if cursor.file != nil {
				if err := r.drain(cursor, false, keep); err != nil {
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
// line a record, a chunk at a time. final is a file nothing more will be
// written to: what it holds of a line not ended is a line too.
func (r *LogReader) drain(cursor *logCursor, final bool, keep func(provisionspec.LogRecord)) error {
	chunk := make([]byte, 64<<10)
	for {
		n, err := cursor.file.Read(chunk)
		data := append(cursor.pending, chunk[:n]...)
		for {
			end := bytes.IndexByte(data, '\n')
			if end < 0 {
				break
			}
			r.emit(cursor.item, string(data[:end]), keep)
			data = data[end+1:]
		}
		// A line held past what a line read back may be is cut there, so
		// what is held stays bounded.
		if len(data) > maxReadLine {
			r.emit(cursor.item, string(data[:maxReadLine]), keep)
			data = nil
		}
		cursor.pending = append(cursor.pending[:0:0], data...)
		if errors.Is(err, io.EOF) || n == 0 && err == nil {
			break
		}
		if err != nil {
			return err
		}
	}
	if final && len(cursor.pending) > 0 {
		r.emit(cursor.item, string(cursor.pending), keep)
		cursor.pending = nil
	}
	return nil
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
	return r.drain(&logCursor{item: item, file: file}, true, keep)
}

// emit makes a line a record, if the reader's run selects it.
func (r *LogReader) emit(item, line string, keep func(provisionspec.LogRecord)) {
	if len(line) > maxReadLine {
		line = line[:maxReadLine]
	}
	record := provisionspec.LogRecord{Item: item}
	parsed, ok := parseLogLine(line)
	if ok {
		record.Time, record.Run, record.Step, record.Stream, record.Text = parsed.time, parsed.run, parsed.step, streamOf(parsed.mark), parsed.text
	} else {
		record.Text = line
	}
	if r.Run != 0 && record.Run != r.Run {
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
	for len(merged) < total {
		next := -1
		for i, records := range byItem {
			if heads[i] == len(records) {
				continue
			}
			if next < 0 || records[heads[i]].Time.Before(byItem[next][heads[next]].Time) {
				next = i
			}
		}
		merged = append(merged, byItem[next][heads[next]])
		heads[next]++
	}
	return merged
}
