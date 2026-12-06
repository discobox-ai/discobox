package hostmemory

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const meminfoFormat = `MemTotal:       %d kB
MemFree:          102400 kB
MemAvailable:   %d kB
Buffers:           10240 kB
SwapTotal:       8388608 kB
SwapFree:        %d kB
`

func meminfo(totalKiB, availableKiB, swapFreeKiB uint64) []byte {
	return fmt.Appendf(nil, meminfoFormat, totalKiB, availableKiB, swapFreeKiB)
}

// Linux is critical at 5% available or at 10% full stall, and swap in use
// alone never makes it so.
func TestJudgeLinux(t *testing.T) {
	const total = 32 * 1024 * 1024 // 32 GiB in kB
	psi := func(full string) []byte {
		return []byte("some avg10=40.00 avg60=1.00 avg300=0.10 total=1\nfull avg10=" + full + " avg60=0.50 avg300=0.05 total=1\n")
	}
	for _, tc := range []struct {
		name         string
		meminfo      []byte
		psi          []byte
		critical     bool
		reasonPieces []string
	}{
		{"plenty", meminfo(total, total/2, 8388608), psi("0.00"), false, []string{"16.0 GiB of 32.0 GiB available"}},
		{"swap in use alone", meminfo(total, total/2, 1024), psi("0.00"), false, []string{"swap 8.0 GiB used"}},
		{"at 5% available", meminfo(total, total/20, 8388608), nil, true, []string{"1.6 GiB of 32.0 GiB available"}},
		{"just over 5% available", meminfo(total, total/20+1024, 8388608), nil, false, nil},
		{"stalled", meminfo(total, total/2, 4194304), psi("12.50"), true, []string{"tasks stalled on memory 12% of the last 10 s", "swap 4.0 GiB used"}},
		{"stalled under the bar", meminfo(total, total/2, 8388608), psi("9.99"), false, nil},
		{"some stall is not full stall", meminfo(total, total/2, 8388608), psi("0.00"), false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdict, ok := judgeLinux(tc.meminfo, tc.psi)
			if !ok {
				t.Fatal("judgeLinux could not read the figures")
			}
			if verdict.Critical != tc.critical {
				t.Errorf("critical = %v, want %v (%s)", verdict.Critical, tc.critical, verdict.Reason)
			}
			for _, piece := range tc.reasonPieces {
				if !strings.Contains(verdict.Reason, piece) {
					t.Errorf("reason %q does not say %q", verdict.Reason, piece)
				}
			}
		})
	}
	if _, ok := judgeLinux([]byte("MemTotal: 100 kB\n"), nil); ok {
		t.Error("a meminfo with no MemAvailable was read")
	}
}

func TestJudgeDarwinTakesTheKernelsCriticalLevel(t *testing.T) {
	for level, critical := range map[uint32]bool{1: false, 2: false, 4: true} {
		if got := judgeDarwin(level, 0).Critical; got != critical {
			t.Errorf("level %d critical = %v, want %v", level, got, critical)
		}
	}
	if reason := judgeDarwin(4, 3*gib).Reason; reason != "macOS reports critical memory pressure; swap 3.0 GiB used" {
		t.Errorf("reason = %q", reason)
	}
}

func TestJudgeWindowsReadsPhysicalMemoryAndCommit(t *testing.T) {
	const total = 32 * gib
	for _, tc := range []struct {
		name                        string
		availPhys, availCommit, lim uint64
		critical                    bool
	}{
		{"plenty", 16 * gib, 30 * gib, 48 * gib, false},
		{"physical at 5%", total / 20, 30 * gib, 48 * gib, true},
		{"commit at 5%", 16 * gib, 48 * gib / 20, 48 * gib, true},
	} {
		verdict, ok := judgeWindows(tc.availPhys, total, tc.availCommit, tc.lim)
		if !ok || verdict.Critical != tc.critical {
			t.Errorf("%s: critical = %v (ok %v), want %v: %s", tc.name, verdict.Critical, ok, tc.critical, verdict.Reason)
		}
	}
}

// One critical reading raises the warning; it stays until ClearAfter has
// passed with none, and keeps the time it was raised.
func TestTrackerHoldsTheWarningAMinutePastTheLastCriticalReading(t *testing.T) {
	var tr tracker
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	critical := Verdict{Critical: true, Reason: "low"}
	fine := Verdict{Reason: "fine"}

	if p, changed := tr.observe(at(0), fine, true); p != nil || changed {
		t.Fatalf("a fine reading raised %v (changed %v)", p, changed)
	}
	if p, changed := tr.observe(at(10), critical, true); p == nil || !changed || !p.Since.Equal(at(10)) {
		t.Fatalf("a critical reading gave %+v (changed %v)", p, changed)
	}
	if p, changed := tr.observe(at(20), Verdict{Critical: true, Reason: "lower"}, true); changed || p.Reason != "lower" || !p.Since.Equal(at(10)) {
		t.Fatalf("a second critical reading gave %+v (changed %v)", p, changed)
	}
	if p, changed := tr.observe(at(79), fine, true); p == nil || changed || p.Reason != "lower" {
		t.Fatalf("59 s after the last critical reading: %+v (changed %v)", p, changed)
	}
	if p, changed := tr.observe(at(80), fine, true); p != nil || !changed {
		t.Fatalf("60 s after the last critical reading: %+v (changed %v)", p, changed)
	}
	// An unreadable machine lets a raised warning clear on time too.
	tr.observe(at(100), critical, true)
	if p, changed := tr.observe(at(160), Verdict{}, false); p != nil || !changed {
		t.Fatalf("an unreadable machine kept %+v (changed %v)", p, changed)
	}
}

// watch reports after its first reading, again after a report that failed,
// on each change, and every ReportEvery with no change.
func TestWatchReportsFirstOnChangeAndToCatchUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type reading struct {
		verdict Verdict
		after   time.Duration
	}
	readings := []reading{
		{Verdict{}, 0},           // first: reported, and fails
		{Verdict{}, time.Second}, // owed: reported
		{Verdict{}, time.Second}, // nothing new
		{Verdict{Critical: true, Reason: "low"}, time.Second},    // raised
		{Verdict{Critical: true, Reason: "lower"}, time.Second},  // same warning
		{Verdict{Critical: true, Reason: "lowest"}, ReportEvery}, // a minute on
	}
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	step := 0
	read := func() (Verdict, bool) {
		if step == len(readings) {
			cancel()
			return Verdict{Critical: true, Reason: "lowest"}, true
		}
		now = now.Add(readings[step].after)
		step++
		return readings[step-1].verdict, true
	}
	var reports []string
	watch(ctx, read, func() time.Time { return now }, time.Millisecond, func(_ context.Context, p *Pressure) error {
		if len(reports) == 0 {
			reports = append(reports, "failed")
			return errors.New("store down")
		}
		if p == nil {
			reports = append(reports, "none")
		} else {
			reports = append(reports, p.Reason)
		}
		return nil
	})
	if got, want := strings.Join(reports, " "), "failed none low lowest"; got != want {
		t.Fatalf("reports = %q, want %q", got, want)
	}
}

// Every reason is whole figures joined by ReasonSeparator, as the API
// promises: a client that drops figures from the end to fit never draws half
// of one (ADR 26-12-02-595 §2).
func TestReasonsAreWholeFiguresJoinedBySeparator(t *testing.T) {
	linux, _ := judgeLinux(meminfo(32*1024*1024, 1024*1024, 1024), []byte("full avg10=50.00 avg60=0 avg300=0 total=0\n"))
	windows, _ := judgeWindows(1*gib, 32*gib, 1*gib, 48*gib)
	for name, tc := range map[string]struct {
		reason  string
		figures []string
	}{
		"linux":   {linux.Reason, []string{"1.0 GiB of 32.0 GiB available", "tasks stalled on memory 50% of the last 10 s", "swap 8.0 GiB used"}},
		"darwin":  {judgeDarwin(4, 3*gib).Reason, []string{"macOS reports critical memory pressure", "swap 3.0 GiB used"}},
		"windows": {windows.Reason, []string{"1.0 GiB of 32.0 GiB available", "commit 47.0 GiB of 48.0 GiB in use"}},
	} {
		if got := strings.Split(tc.reason, ReasonSeparator); !slices.Equal(got, tc.figures) {
			t.Errorf("%s reason splits into %q, want %q", name, got, tc.figures)
		}
	}
}
