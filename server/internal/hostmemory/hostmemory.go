// Package hostmemory reads the memory of the machine the server runs on: how
// much it has, which sizes a local pool VM (server/providers/vmsize), and
// whether it is critically short, which a pool whose VM runs on that machine
// carries as a warning (ADR 26-12-02-595).
//
// A local pool VM (vz, libkrun, wslc) shares the machine with the server, and
// its guest can stall when the machine runs out of memory. The pool agent runs
// inside the guest and sees only the guest's memory, so the server is the one
// that can say so.
package hostmemory

import (
	"context"
	"fmt"
	"time"
)

// Verdict is one reading of the machine's memory.
type Verdict struct {
	// Critical is the OS's figures saying memory is nearly gone, by that OS's
	// own measure (judgeLinux, judgeDarwin, judgeWindows).
	Critical bool
	// Reason is the figures, for a person: what is available, and swap in use
	// where the OS says. Each figure is whole and they are joined by
	// ReasonSeparator, which the API promises: a client short of room drops
	// whole figures from the end rather than cutting one (the console's
	// machine row).
	Reason string
}

// Pressure is a machine that is critically short of memory.
type Pressure struct {
	// Reason is the latest critical reading's figures.
	Reason string
	// Since is when the warning was raised: the first critical reading since
	// the last one cleared.
	Since time.Time
}

const (
	// SampleEvery is how often Watch reads the machine.
	SampleEvery = 10 * time.Second
	// ClearAfter is how long a raised warning outlasts its last critical
	// reading, so a machine hovering at the threshold shows one steady
	// warning rather than one that comes and goes on every listing.
	ClearAfter = time.Minute
	// ReportEvery is how often Watch reports with no change, so a reader that
	// missed one (a pool created since) catches up, and the figures stay
	// current.
	ReportEvery = time.Minute
)

// tracker turns readings into a warning that is raised by one critical
// reading and cleared ClearAfter after the last.
type tracker struct {
	raised       *Pressure
	lastCritical time.Time
}

// observe takes a reading made at now, and returns the warning that stands
// after it and whether that differs from the one before: raised, or cleared.
// A reading that failed (ok false) is no evidence either way, but lets a
// raised warning clear on time, so a machine whose figures stop being
// readable does not keep a warning forever.
func (t *tracker) observe(now time.Time, verdict Verdict, ok bool) (*Pressure, bool) {
	if ok && verdict.Critical {
		t.lastCritical = now
		if t.raised == nil {
			t.raised = &Pressure{Reason: verdict.Reason, Since: now}
			return t.current(), true
		}
		t.raised.Reason = verdict.Reason
		return t.current(), false
	}
	if t.raised != nil && now.Sub(t.lastCritical) >= ClearAfter {
		t.raised = nil
		return nil, true
	}
	return t.current(), false
}

// current is a copy of the raised warning, so a reader never sees it change
// under it.
func (t *tracker) current() *Pressure {
	if t.raised == nil {
		return nil
	}
	pressure := *t.raised
	return &pressure
}

// Watch reads the machine every SampleEvery until ctx ends, and calls report
// with the warning that stands, nil when none: after the first reading, on
// every change, and every ReportEvery besides. A report that fails is tried
// again at the next reading.
func Watch(ctx context.Context, report func(context.Context, *Pressure) error) {
	watch(ctx, read, time.Now, SampleEvery, report)
}

// watch is Watch with its reading, clock and pace given. read reads the
// machine now, and false where this OS's figures cannot be read: a machine
// that cannot say is never critical.
func watch(ctx context.Context, read func() (Verdict, bool), now func() time.Time, every time.Duration, report func(context.Context, *Pressure) error) {
	var (
		t          tracker
		reportedAt time.Time
		owed       = true
	)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		verdict, ok := read()
		at := now()
		pressure, changed := t.observe(at, verdict, ok)
		if changed || owed || at.Sub(reportedAt) >= ReportEvery {
			if err := report(ctx, pressure); err == nil {
				reportedAt, owed = at, false
			} else {
				owed = true
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// TotalBytes is the machine's physical memory, and false where it cannot be
// read.
func TotalBytes() (uint64, bool) {
	return totalBytes()
}

// ReasonSeparator joins the figures of a Verdict's Reason.
const ReasonSeparator = "; "

const (
	kib = 1024
	mib = 1024 * kib
	gib = 1024 * mib
)

// bytesText is a size the way the reason prints it: GiB to one decimal from
// 1 GiB, MiB below.
func bytesText(n uint64) string {
	if n >= gib {
		return fmt.Sprintf("%.1f GiB", float64(n)/gib)
	}
	return fmt.Sprintf("%d MiB", n/mib)
}

// atMostPercent reports part ≤ percent% of whole, in integers: part and whole
// are byte counts, well short of overflowing when multiplied by 100.
func atMostPercent(part, whole, percent uint64) bool {
	return part*100 <= whole*percent
}
