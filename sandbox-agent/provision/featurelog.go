package provision

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// A feature's log is stamped line by line (ADR 26-11-25-752 §1): every line
// the agent writes to <feature>.log has a prefix of its own, written before
// the line's text, so a script cannot write a line that reads as another
// step's, another run's, or as one of the agent's own:
//
//	2026-11-25T10:04:31.123Z 2 cli | added 3 packages in 41s
//
// the time the agent read the line (UTC, to the millisecond), the run (§2),
// the step ("-" for none), and the stream: "|" stdout, "!" stderr, "#" the
// agent's own line.
const (
	logTimeLayout = "2006-01-02T15:04:05.000Z"
	markStdout    = '|'
	markStderr    = '!'
	markAgent     = '#'
	// noStep is the step of a line no step wrote: the run's marker, a
	// restart after a feature's steps.
	noStep = "-"
)

var (
	// maxLogLine is where a line too long is cut, and its rest written as a
	// line of its own with the same prefix.
	maxLogLine = 4 << 10
	// partialWait is how long a stream's partial line (a progress meter's
	// \r, a prompt) waits for the rest before it is written as it is.
	partialWait = time.Second
	// maxLogSize is how large a feature's log may grow before the next run
	// starts a new one, keeping this one as the older (§3).
	maxLogSize int64 = 4 << 20
	// drainWait is how long a finished command's output is waited for once
	// it has exited: a daemon it started may hold its stdout open for good.
	drainWait = time.Second
)

// OlderLog is where a feature's log before the current one is kept (ADR
// 26-11-25-752 §3, as amended): <feature>.log.1.
func OlderLog(path string) string { return path + ".1" }

// Output is where a step writes: its commands' stdout and stderr, kept
// apart, and the agent's own lines about it (ADR 26-11-25-752 §1).
type Output struct {
	Stdout, Stderr, Notes io.Writer
}

// outputTo is an Output writing everything to w, unstamped: stderr when
// there is no log directory, and a buffer a command's output is read from.
func outputTo(w io.Writer) Output { return Output{Stdout: w, Stderr: w, Notes: w} }

// featureLog is one feature's log for one run.
type featureLog struct {
	mu     sync.Mutex
	file   *os.File
	closed bool
	now    func() time.Time
	run    int
	// marker is the run's "#" line, written before the feature's first line
	// in the run (§2); empty writes none.
	marker                string
	step                  string
	stdout, stderr, notes *stampStream
}

// openFeatureLog opens the log at path for a run. With rotate, a log grown
// past maxLogSize, or one written before lines were stamped, is kept as the
// older log first, replacing any older one (§3): only ever between runs, so
// a run's output is never split across the two.
func openFeatureLog(path string, run int, marker string, rotate bool, now func() time.Time) (*featureLog, error) {
	if rotate && lastRun(path) == run {
		// The run has written here already: a boot's provisioning going on
		// in the run its wiring opened.
		rotate, marker = false, ""
	}
	if rotate {
		if err := rotateLog(path); err != nil {
			return nil, err
		}
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	log := &featureLog{file: file, now: now, run: run, marker: marker, step: noStep}
	log.stdout = &stampStream{log: log, mark: markStdout}
	log.stderr = &stampStream{log: log, mark: markStderr}
	log.notes = &stampStream{log: log, mark: markAgent}
	return log, nil
}

func rotateLog(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Size() <= maxLogSize && stampedLog(path) {
		return nil
	}
	return os.Rename(path, OlderLog(path))
}

// lastRun is the run of the log's last line, 0 for none.
func lastRun(path string) int {
	file, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0
	}
	window := int64(maxLogLine + 128)
	if err := tailFrom(file, info.Size(), window); err != nil {
		return 0
	}
	data, err := io.ReadAll(io.LimitReader(file, window))
	if err != nil {
		return 0
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	parsed, ok := parseLogLine(lines[len(lines)-1])
	if !ok {
		return 0
	}
	return parsed.run
}

// stampedLog reports whether the log at path starts with a stamped line, or
// is empty: one that does not was written before lines were stamped.
func stampedLog(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	line, err := bufio.NewReaderSize(file, maxLogLine+128).ReadSlice('\n')
	if len(line) == 0 && errors.Is(err, io.EOF) {
		return true
	}
	_, ok := parseLogLine(strings.TrimSuffix(string(line), "\n"))
	return ok
}

// output is the Output the feature's steps write to.
func (l *featureLog) output() Output {
	return Output{Stdout: l.stdout, Stderr: l.stderr, Notes: l.notes}
}

// setStep names the step the lines that follow belong to; empty is none.
// What a stream holds of a line is written first, as the step's.
func (l *featureLog) setStep(step string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flushLocked()
	if step == "" {
		step = noStep
	}
	l.step = step
}

// close writes what the streams hold and closes the file. A daemon a step
// started may write on after it: that is dropped.
func (l *featureLog) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.flushLocked()
	l.closed = true
	return l.file.Close()
}

func (l *featureLog) flushLocked() {
	for _, stream := range []*stampStream{l.stdout, l.stderr, l.notes} {
		stream.flushLocked()
	}
}

// writeLocked writes one line behind its prefix, and the run's marker
// before the first. A write that fails is dropped: a full disk must not fail
// the step whose output it is, as it did not when the step wrote the file.
func (l *featureLog) writeLocked(mark byte, step string, text []byte) {
	if l.closed {
		return
	}
	if l.marker != "" {
		marker := l.marker
		l.marker = ""
		l.writeLocked(markAgent, noStep, []byte(marker))
	}
	var line bytes.Buffer
	line.WriteString(l.now().UTC().Format(logTimeLayout))
	line.WriteByte(' ')
	line.WriteString(strconv.Itoa(l.run))
	line.WriteByte(' ')
	line.WriteString(step)
	line.WriteByte(' ')
	line.WriteByte(mark)
	line.WriteByte(' ')
	line.Write(text)
	line.WriteByte('\n')
	_, _ = l.file.Write(line.Bytes())
}

// stampStream splits what one stream writes into lines and writes each to
// the log behind its prefix. A partial line is written once it is
// maxLogLine long, or once nothing more has come for partialWait.
type stampStream struct {
	log     *featureLog
	mark    byte
	partial []byte
	timer   *time.Timer
	// step, when pinned, is the step every line is written as: a command's
	// own stream, which a process it left behind may write to after its
	// step has ended (commandOutput). Otherwise the log's current step.
	step   string
	pinned bool
}

// stepLocked is the step the stream's next line is written as.
func (s *stampStream) stepLocked() string {
	if s.pinned {
		return s.step
	}
	return s.log.step
}

func (s *stampStream) Write(p []byte) (int, error) {
	l := s.log
	l.mu.Lock()
	defer l.mu.Unlock()
	s.partial = append(s.partial, p...)
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			break
		}
		line := s.partial[:i]
		for len(line) > maxLogLine {
			cut := lineCut(line)
			l.writeLocked(s.mark, s.stepLocked(), line[:cut])
			line = line[cut:]
		}
		l.writeLocked(s.mark, s.stepLocked(), line)
		s.partial = s.partial[i+1:]
	}
	for len(s.partial) >= maxLogLine {
		cut := lineCut(s.partial)
		l.writeLocked(s.mark, s.stepLocked(), s.partial[:cut])
		s.partial = s.partial[cut:]
	}
	if len(s.partial) == 0 {
		s.partial = nil
		return len(p), nil
	}
	s.partial = append([]byte(nil), s.partial...)
	if s.timer == nil {
		s.timer = time.AfterFunc(partialWait, s.idle)
	} else {
		s.timer.Reset(partialWait)
	}
	return len(p), nil
}

// lineCut is how much of line is written as one line: all of it up to
// maxLogLine. Past that it is cut after the last space in its second half,
// so a URL, whose credentials are redacted a served line at a time, keeps to
// one piece where it fits in one; failing a space, at maxLogLine, moved back
// to the start of a UTF-8 character.
func lineCut(line []byte) int {
	if len(line) <= maxLogLine {
		return len(line)
	}
	half := maxLogLine / 2
	if i := bytes.LastIndexByte(line[half:maxLogLine], ' '); i >= 0 {
		return half + i + 1
	}
	cut := maxLogLine
	for back := 0; back < utf8.UTFMax-1 && cut > 1 && !utf8.RuneStart(line[cut]); back++ {
		cut--
	}
	return cut
}

// idle writes a partial line nothing more has come for.
func (s *stampStream) idle() {
	s.log.mu.Lock()
	defer s.log.mu.Unlock()
	s.flushLocked()
}

// flush writes what the stream holds of a line: its command has ended.
func (s *stampStream) flush() {
	s.log.mu.Lock()
	defer s.log.mu.Unlock()
	s.flushLocked()
}

func (s *stampStream) flushLocked() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if len(s.partial) > 0 {
		s.log.writeLocked(s.mark, s.stepLocked(), s.partial)
		s.partial = nil
	}
}

// commandOutput sets where a command writes. A stamped stream is fed from a
// pipe of the agent's own, read until whatever holds it open closes it: a
// daemon a script started keeps its stdout, and is not blocked for writing to
// it once the script has exited, nor does it hold the step up. The returned
// wait, after the command has exited, waits drainWait at most for what it
// wrote. What such a daemon writes after that is written as the step that
// started it, never as whichever step runs then, while the feature's log is
// open, and dropped after. The pipe's reader is the agent: a daemon still
// writing to it when the agent exits is sent SIGPIPE, so a step that starts
// one sends its output elsewhere (REVIEW.md).
func commandOutput(cmd *exec.Cmd, out Output) (wait func(), err error) {
	var opened []*os.File
	var done []chan struct{}
	var streams []*stampStream
	attach := func(w io.Writer) (io.Writer, error) {
		stream, ok := w.(*stampStream)
		if !ok {
			return w, nil
		}
		reader, writer, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		stream.log.mu.Lock()
		stream = &stampStream{log: stream.log, mark: stream.mark, step: stream.stepLocked(), pinned: true}
		stream.log.mu.Unlock()
		opened = append(opened, writer)
		streams = append(streams, stream)
		finished := make(chan struct{})
		done = append(done, finished)
		go func() {
			defer close(finished)
			defer reader.Close()
			_, _ = io.Copy(stream, reader)
		}()
		return writer, nil
	}
	var stdout, stderr io.Writer
	if stdout, err = attach(out.Stdout); err == nil {
		stderr, err = attach(out.Stderr)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return func() {
		for _, writer := range opened {
			_ = writer.Close()
		}
		deadline := time.NewTimer(drainWait)
		defer deadline.Stop()
		for i, finished := range done {
			select {
			case <-finished:
				// What it wrote last without a newline is its own line,
				// before whatever the agent says of the step next.
				streams[i].flush()
			case <-deadline.C:
				return
			}
		}
	}, err
}

// parsedLine is one line of a feature's log, read back.
type parsedLine struct {
	time   time.Time
	run    int
	step   string
	mark   byte
	text   string
	parsed bool
}

// parseLogLine reads a stamped line's prefix, reporting false for a line
// that has none.
func parseLogLine(line string) (parsedLine, bool) {
	stamp, rest, ok := strings.Cut(line, " ")
	if !ok || len(stamp) != len(logTimeLayout) {
		return parsedLine{}, false
	}
	at, err := time.Parse(logTimeLayout, stamp)
	if err != nil {
		return parsedLine{}, false
	}
	runText, rest, ok := strings.Cut(rest, " ")
	if !ok {
		return parsedLine{}, false
	}
	run, err := strconv.Atoi(runText)
	if err != nil || run < 0 {
		return parsedLine{}, false
	}
	step, rest, ok := strings.Cut(rest, " ")
	if !ok || step == "" || len(rest) < 2 || rest[1] != ' ' {
		return parsedLine{}, false
	}
	mark := rest[0]
	if mark != markStdout && mark != markStderr && mark != markAgent {
		return parsedLine{}, false
	}
	if step == noStep {
		step = ""
	}
	return parsedLine{time: at, run: run, step: step, mark: mark, text: rest[2:], parsed: true}, true
}
