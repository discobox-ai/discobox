// Package goroutinedump writes the process's goroutine stacks to a directory
// while something is stalled, so that what every goroutine was doing then can
// be read afterwards.
package goroutinedump

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"sync/atomic"
	"time"
)

// Writer writes dumps into Dir, at most once every Every, keeping the newest
// Keep of them.
type Writer struct {
	Dir   string
	Every time.Duration
	Keep  int

	// last is when the last dump was taken, in Unix nanoseconds.
	last atomic.Int64
}

// Dump writes a dump headed by why, and returns its path. It returns no path
// and no error when one was taken less than Every ago. A nil Writer writes
// nothing.
func (w *Writer) Dump(why string) (string, error) {
	if w == nil {
		return "", nil
	}
	now := time.Now()
	last := w.last.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < w.Every {
		return "", nil
	}
	if !w.last.CompareAndSwap(last, now.UnixNano()) {
		return "", nil
	}
	path, err := w.write(now, why)
	if err != nil {
		return "", err
	}
	w.prune()
	return path, nil
}

func (w *Writer) write(now time.Time, why string) (string, error) {
	if err := os.MkdirAll(w.Dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(w.Dir, "goroutines-"+now.UTC().Format("20060102T150405.000Z")+".txt")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintf(f, "%s at %s.\n\n", why, now.UTC().Format(time.RFC3339Nano))
	if err == nil {
		err = pprof.Lookup("goroutine").WriteTo(f, 2)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return path, err
}

// prune removes all but the newest Keep dumps. Their names sort by time.
func (w *Writer) prune() {
	paths, err := filepath.Glob(filepath.Join(w.Dir, "goroutines-*.txt"))
	if err != nil || len(paths) <= w.Keep {
		return
	}
	slices.Sort(paths)
	for _, path := range paths[:len(paths)-w.Keep] {
		_ = os.Remove(path)
	}
}
