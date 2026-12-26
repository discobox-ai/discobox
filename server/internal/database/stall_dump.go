package database

import (
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/goroutinedump"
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

// stallDumps writes a goroutine dump when a statement has run for after.
type stallDumps struct {
	writer *goroutinedump.Writer
	after  time.Duration
	logf   func(format string, args ...any)
}

func newStallDumps(dir string) *stallDumps {
	return &stallDumps{
		writer: &goroutinedump.Writer{Dir: dir, Every: stallDumpEvery, Keep: stallDumpsKept},
		after:  stallAfter,
		logf:   log.Printf,
	}
}

// watch starts a timer on every statement db runs (aroundStatements).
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
	return aroundStatements(db, "discobox:stall_dump",
		func(string) func(*gorm.DB) { return start },
		func(string) func(*gorm.DB) { return stop })
}

// dump writes a goroutine dump unless one was taken lately. It runs on the
// timer's goroutine, while the statement is still running.
func (d *stallDumps) dump() {
	path, err := d.writer.Dump(fmt.Sprintf("A database statement had run for %s", d.after))
	switch {
	case err != nil:
		d.logf("database: a statement has run for %s; write a goroutine dump: %v", d.after, err)
	case path != "":
		d.logf("database: a statement has run for %s; wrote a goroutine dump to %s", d.after, path)
	}
}
