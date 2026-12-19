package database

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

// Goroutine dumps on a stalled statement. When every query slows together
// (#2640), the slow-statement log says only that they were slow; a dump
// taken while one is still running says what every goroutine was doing then.
const (
	// stallAfter is how long a statement runs before a dump is taken.
	stallAfter = time.Second
	// stallDumpEvery is the least time between two dumps, so a stall that
	// slows hundreds of statements takes one.
	stallDumpEvery = time.Minute
	// stallDumpsKept is how many dumps the directory keeps, newest first.
	stallDumpsKept = 20
)

// stallDumpKey is where a statement keeps its stall timer, in its own
// instance settings.
const stallDumpKey = "discobox:stall_dump"

// stallDumps writes a goroutine dump into dir when a statement has run for
// after, at most once every every.
type stallDumps struct {
	dir   string
	after time.Duration
	every time.Duration
	keep  int
	logf  func(format string, args ...any)

	// last is when the last dump was taken, in Unix nanoseconds.
	last atomic.Int64
}

// watch registers the callbacks that time every statement db runs: a timer
// starts before GORM's first callback and stops after its last, so the time
// counted includes a wait for the connection.
func (d *stallDumps) watch(db *gorm.DB) error {
	start := func(tx *gorm.DB) {
		tx.InstanceSet(stallDumpKey, time.AfterFunc(d.after, d.dump))
	}
	stop := func(tx *gorm.DB) {
		value, _ := tx.InstanceGet(stallDumpKey)
		if timer, ok := value.(*time.Timer); ok {
			timer.Stop()
		}
	}
	const startName, stopName = "discobox:stall_dump_start", "discobox:stall_dump_stop"
	callbacks := db.Callback()
	return errors.Join(
		callbacks.Create().Before("*").Register(startName, start),
		callbacks.Create().After("*").Register(stopName, stop),
		callbacks.Query().Before("*").Register(startName, start),
		callbacks.Query().After("*").Register(stopName, stop),
		callbacks.Update().Before("*").Register(startName, start),
		callbacks.Update().After("*").Register(stopName, stop),
		callbacks.Delete().Before("*").Register(startName, start),
		callbacks.Delete().After("*").Register(stopName, stop),
		callbacks.Row().Before("*").Register(startName, start),
		callbacks.Row().After("*").Register(stopName, stop),
		callbacks.Raw().Before("*").Register(startName, start),
		callbacks.Raw().After("*").Register(stopName, stop),
	)
}

// dump writes a goroutine dump unless one was taken less than every ago. It
// runs on the timer's goroutine, while the statement is still running.
func (d *stallDumps) dump() {
	now := time.Now()
	last := d.last.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < d.every {
		return
	}
	if !d.last.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	path, err := d.write(now)
	if err != nil {
		d.logf("database: a statement has run for %s; write a goroutine dump: %v", d.after, err)
		return
	}
	d.logf("database: a statement has run for %s; wrote a goroutine dump to %s", d.after, path)
	d.prune()
}

func (d *stallDumps) write(now time.Time) (string, error) {
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(d.dir, "goroutines-"+now.UTC().Format("20060102T150405.000Z")+".txt")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintf(f, "A database statement had run for %s at %s.\n\n", d.after, now.UTC().Format(time.RFC3339Nano))
	if err == nil {
		err = pprof.Lookup("goroutine").WriteTo(f, 2)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return path, err
}

// prune removes all but the newest keep dumps. Their names sort by time.
func (d *stallDumps) prune() {
	paths, err := filepath.Glob(filepath.Join(d.dir, "goroutines-*.txt"))
	if err != nil || len(paths) <= d.keep {
		return
	}
	slices.Sort(paths)
	for _, path := range paths[:len(paths)-d.keep] {
		_ = os.Remove(path)
	}
}
