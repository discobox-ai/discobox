package oomwatch

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

func TestParseOOMKillLine(t *testing.T) {
	for name, tc := range map[string]struct {
		message string
		want    oomKillLine
	}{
		"global": {
			"oom-kill:constraint=CONSTRAINT_NONE,nodemask=(null),cpuset=/,mems_allowed=0,global_oom,task_memcg=/system.slice/discobox-exec-ex_a.service,task=python3,pid=13736,uid=1000",
			oomKillLine{Constraint: constraintNone, TaskMemcg: "/system.slice/discobox-exec-ex_a.service", Command: "python3", PID: 13736},
		},
		"a group's limit, a list of nodes and a comma in the command": {
			"oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,2,oom_memcg=/docker/abc,task_memcg=/docker/abc/system.slice/discobox-exec-ex_b-g2.service,task=a,b,pid=7,uid=0",
			oomKillLine{Constraint: constraintMemcg, OOMMemcg: "/docker/abc", TaskMemcg: "/docker/abc/system.slice/discobox-exec-ex_b-g2.service", Command: "a,b", PID: 7},
		},
	} {
		got, ok := parseOOMKillLine(tc.message)
		if !ok || got != tc.want {
			t.Errorf("%s: got %+v, %v; want %+v", name, got, ok, tc.want)
		}
	}
	for _, message := range []string{
		"Out of memory: Killed process 13736 (python3) total-vm:82032kB",
		"oom-kill:constraint=CONSTRAINT_NONE,task=python3",
	} {
		if got, ok := parseOOMKillLine(message); ok {
			t.Errorf("%q parsed as %+v", message, got)
		}
	}
}

// A record's facility tells the kernel's lines from a process's: one written
// to /dev/kmsg from userspace is never facility 0.
func TestParseKmsgRecord(t *testing.T) {
	got, ok := parseKmsgRecord("6,1234,5000000,-;oom-kill:constraint=CONSTRAINT_NONE\n SUBSYSTEM=x\n")
	if !ok || !got.fromKernel() || got.Message != "oom-kill:constraint=CONSTRAINT_NONE" {
		t.Fatalf("got %+v, %v", got, ok)
	}
	got, ok = parseKmsgRecord("14,1235,5000001,-;oom-kill:forged")
	if !ok || got.fromKernel() {
		t.Fatalf("a LOG_USER record read as the kernel's: %+v, %v", got, ok)
	}
}

func TestExecUnitOf(t *testing.T) {
	unit, root, ok := execUnitOf("/docker/c1/system.slice/discobox-exec-ex_a-g2.service")
	if !ok || unit != "discobox-exec-ex_a-g2.service" || root != "/docker/c1" {
		t.Fatalf("got %q %q %v", unit, root, ok)
	}
	// A run under rex is adopted into a scope of the same name.
	unit, root, ok = execUnitOf("/docker/c1/system.slice/discobox-exec-ex_a-g2.scope")
	if !ok || unit != "discobox-exec-ex_a-g2.scope" || root != "/docker/c1" {
		t.Fatalf("scope: got %q %q %v", unit, root, ok)
	}
	if id := execs.ExecIDFromUnit(unit); id != "ex_a" {
		t.Fatalf("scope's exec: got %q", id)
	}
	for _, memcg := range []string{"/docker/c1/system.slice/dockerd.service", "/docker/c1/user.slice/discobox-exec-ex_a.service", "discobox-exec-ex_a.service"} {
		if _, _, ok := execUnitOf(memcg); ok {
			t.Errorf("%q read as an exec unit", memcg)
		}
	}
}

// fakeBox is a box's cgroup tree and /proc on disk.
type fakeBox struct {
	t      *testing.T
	root   string
	cgroup string
	proc   string
	now    time.Time
	// cap is the workload cap the agent set; zero is none.
	cap int64
}

func newFakeBox(t *testing.T, machine bool) *fakeBox {
	t.Helper()
	root := t.TempDir()
	box := &fakeBox{t: t, root: root, cgroup: filepath.Join(root, "cgroup"), proc: filepath.Join(root, "proc"), now: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)}
	box.write(filepath.Join(box.cgroup, "cgroup.controllers"), "memory\n")
	box.setCount("init.scope", 0)
	box.setCount("system.slice", 0)
	box.write(filepath.Join(box.proc, "meminfo"), "MemTotal:        3145728 kB\nMemFree: 1 kB\n")
	box.write(filepath.Join(box.proc, "1", "cgroup"), "0::/init.scope\n")
	if !machine {
		box.write(filepath.Join(root, "container"), "docker\n")
	}
	return box
}

func (b *fakeBox) write(path, content string) {
	b.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func (b *fakeBox) setCount(group string, count int) {
	b.write(filepath.Join(b.cgroup, group, "memory.events"), fmt.Sprintf("low 0\nhigh 0\nmax 3\noom 1\noom_kill %d\noom_group_kill 0\n", count))
}

func (b *fakeBox) watcher() *Watcher {
	return newWatcher(Config{
		CgroupRoot:    b.cgroup,
		ProcRoot:      b.proc,
		StatePath:     filepath.Join(b.root, "run", "oom-kills.json"),
		ContainerFile: filepath.Join(b.root, "container"),
		WorkloadCap:   b.cap,
		Now:           func() time.Time { return b.now },
	})
}

const unitA = "discobox-exec-ex_a.service"

func oomLine(constraint, oomMemcg, memcg, task string, pid int) kmsgRecord {
	oom := ""
	if oomMemcg != "" {
		oom = "oom_memcg=" + oomMemcg + ","
	}
	return kmsgRecord{Message: fmt.Sprintf("oom-kill:constraint=%s,nodemask=(null),cpuset=/,mems_allowed=0,%stask_memcg=%s,task=%s,pid=%d,uid=1000", constraint, oom, memcg, task, pid)}
}

// A kill in a run under rex is put in its exec the same way: its program is
// adopted into a scope named as a shim's service would be.
func TestWatcherRecordsAKillInARexScope(t *testing.T) {
	const scope = "discobox-exec-ex_r-g3.scope"
	box := newFakeBox(t, false)
	box.setCount("system.slice/"+scope, 0)
	w := box.watcher()
	w.check()
	box.now = box.now.Add(time.Second)
	w.takeLine(oomLine(constraintNone, "", "/docker/c1/system.slice/"+scope, "python3", 77))
	box.setCount("system.slice/"+scope, 1)
	box.setCount("system.slice", 1)
	w.check()
	got := w.Kills()
	if got.Count != 1 || got.Last == nil || got.Last.ExecID != "ex_r" || got.Last.PID != 77 {
		t.Fatalf("kills = %+v", got)
	}
}

// A kill in a terminal's unit is counted from the box-wide sum, put in that
// terminal by its unit's counter, and named by the kernel log's line for it,
// in whichever order the three are read.
func TestWatcherRecordsAKillInATerminal(t *testing.T) {
	line := oomLine(constraintNone, "", "/docker/c1/system.slice/"+unitA, "python3", 4242)
	for name, steps := range map[string][]string{
		"line, then both counters": {"line", "unit+sum"},
		"both counters, then line": {"unit+sum", "line"},
		"unit, line, then sum":     {"unit", "line", "sum"},
		"unit, sum, then line":     {"unit", "sum", "line"},
	} {
		box := newFakeBox(t, false)
		box.setCount("system.slice/"+unitA, 0)
		w := box.watcher()
		w.check()
		version := w.Changes().Version()
		for _, step := range steps {
			box.now = box.now.Add(time.Second)
			switch step {
			case "line":
				w.takeLine(line)
			case "unit+sum":
				box.setCount("system.slice/"+unitA, 1)
				box.setCount("system.slice", 1)
				w.check()
			case "unit":
				box.setCount("system.slice/"+unitA, 1)
				w.check()
			case "sum":
				box.setCount("system.slice", 1)
				w.check()
			}
		}
		got := w.Kills()
		if got.Count != 1 || got.Last == nil {
			t.Fatalf("%s: kills = %+v", name, got)
		}
		want := Kill{At: got.Last.At, Command: "python3", PID: 4242, ExecID: "ex_a", Limit: LimitHost, LimitBytes: 3145728 * 1024}
		if *got.Last != want {
			t.Errorf("%s: last = %+v, want %+v", name, *got.Last, want)
		}
		if w.Changes().Version() == version {
			t.Errorf("%s: a kill did not move the change signal", name)
		}
	}
}

// In a container the kernel log is the pool VM's, and another box's root can
// write to it: a record not from the kernel, a line for another box's unit or
// for no exec unit, and a line naming this box's unit when that unit's own
// counter did not rise, never name this box's kill.
func TestWatcherAttributesOnlyItsOwnLinesInAContainer(t *testing.T) {
	forged := oomLine(constraintNone, "", "/docker/c1/system.slice/"+unitA, "forged", 1)
	forged.Facility = 1
	for name, line := range map[string]kmsgRecord{
		"written from userspace":         forged,
		"another box's unit":             oomLine(constraintNone, "", "/docker/other/system.slice/discobox-exec-ex_other.service", "node", 1),
		"no exec unit":                   oomLine(constraintNone, "", "/docker/c1/system.slice/dockerd.service", "dockerd", 2),
		"this box's unit, which did not": oomLine(constraintNone, "", "/docker/other/system.slice/"+unitA, "impostor", 3),
	} {
		box := newFakeBox(t, false)
		box.setCount("system.slice/"+unitA, 0)
		w := box.watcher()
		w.check()
		w.takeLine(line)
		box.setCount("system.slice", 1)
		w.check()
		got := w.Kills()
		if got.Count != 1 || got.Last == nil {
			t.Fatalf("%s: kills = %+v", name, got)
		}
		if last := *got.Last; last.Command != "" || last.PID != 0 || last.Limit != "" {
			t.Errorf("%s: a kill this box cannot attribute was named: %+v", name, last)
		}
	}
}

// A unit's rise names one kill: a second kill soon after, outside any
// terminal, is not put in the first one's terminal, neither by the rise nor
// by a line naming that unit again.
func TestWatcherGivesAUnitsRiseToOneKill(t *testing.T) {
	for _, machine := range []bool{false, true} {
		box := newFakeBox(t, machine)
		box.setCount("system.slice/"+unitA, 0)
		w := box.watcher()
		w.check()

		box.now = box.now.Add(time.Second)
		box.setCount("system.slice/"+unitA, 1)
		box.setCount("system.slice", 1)
		w.check()
		w.takeLine(oomLine(constraintNone, "", "/docker/c1/system.slice/"+unitA, "python3", 4242))
		if last := w.Kills().Last; last == nil || last.ExecID != "ex_a" || last.Command != "python3" {
			t.Fatalf("machine=%v: first kill = %+v", machine, last)
		}

		box.now = box.now.Add(2 * time.Second)
		box.setCount("init.scope", 1)
		w.check()
		got := w.Kills()
		if got.Count != 2 || got.Last == nil {
			t.Fatalf("machine=%v: kills = %+v", machine, got)
		}
		if got.Last.ExecID != "" {
			t.Errorf("machine=%v: the second kill took the first one's terminal: %+v", machine, *got.Last)
		}
		if !machine {
			w.takeLine(oomLine(constraintNone, "", "/docker/c1/system.slice/"+unitA, "replayed", 5))
			if last := w.Kills().Last; last.Command != "" || last.ExecID != "" {
				t.Errorf("a line naming the claimed unit again named the second kill: %+v", *last)
			}
		}
	}
}

// The limit: running out where a container runs is the host's memory; a
// container's own limit is the box's; a limit on a group inside it is
// neither. A machine running out of memory is the box running out of its
// own, and a group's limit in it is not the box's. The workload's cap,
// system.slice's limit, is the box's, of the cap's size (ADR 26-12-12-200 §5).
func TestWatcherWordsTheLimit(t *testing.T) {
	const host = 3145728 * 1024
	const workloadCap = 2 << 30
	for name, tc := range map[string]struct {
		machine bool
		cap     int64
		line    kmsgRecord
		want    Limit
		bytes   int64
	}{
		"machine, the workload's cap":              {true, workloadCap, oomLine(constraintMemcg, "/system.slice", "/system.slice/"+unitA, "p", 1), LimitBox, workloadCap},
		"machine, the cap, a process in no exec":   {true, workloadCap, oomLine(constraintMemcg, "/system.slice", "/system.slice/docker-x.scope", "p", 1), LimitBox, workloadCap},
		"machine, the cap, none set":               {true, 0, oomLine(constraintMemcg, "/system.slice", "/system.slice/"+unitA, "p", 1), "", 0},
		"machine, a limit in the cap's slice":      {true, workloadCap, oomLine(constraintMemcg, "/system.slice/docker-x.scope", "/system.slice/docker-x.scope", "p", 1), "", 0},
		"container, the workload's cap":            {false, workloadCap, oomLine(constraintMemcg, "/docker/c1/system.slice", "/docker/c1/system.slice/"+unitA, "p", 1), LimitBox, workloadCap},
		"container, another box's system.slice":    {false, workloadCap, oomLine(constraintMemcg, "/docker/c2/system.slice", "/docker/c1/system.slice/"+unitA, "p", 1), "", 0},
		"container, its own limit, with a cap set": {false, workloadCap, oomLine(constraintMemcg, "/docker/c1", "/docker/c1/system.slice/"+unitA, "p", 1), LimitBox, 0},
		"container, host memory":                   {false, 0, oomLine(constraintNone, "", "/docker/c1/system.slice/"+unitA, "p", 1), LimitHost, host},
		"container, its own limit":                 {false, 0, oomLine(constraintMemcg, "/docker/c1", "/docker/c1/system.slice/"+unitA, "p", 1), LimitBox, 0},
		"container, a limit in it":                 {false, 0, oomLine(constraintMemcg, "/docker/c1/system.slice/"+unitA, "/docker/c1/system.slice/"+unitA, "p", 1), "", 0},
		"machine, its memory":                      {true, 0, oomLine(constraintNone, "", "/system.slice/"+unitA, "p", 1), LimitBox, host},
		"machine, a limit in it":                   {true, 0, oomLine(constraintMemcg, "/system.slice/docker-x.scope", "/system.slice/docker-x.scope", "p", 1), "", 0},
	} {
		box := newFakeBox(t, tc.machine)
		box.cap = tc.cap
		box.setCount("system.slice/"+unitA, 0)
		w := box.watcher()
		w.check()
		box.setCount("system.slice/"+unitA, 1)
		box.setCount("system.slice", 1)
		w.check()
		w.takeLine(tc.line)
		got := w.Kills().Last
		if got == nil || got.Command != "p" || got.Limit != tc.want || got.LimitBytes != tc.bytes {
			t.Errorf("%s: last = %+v, want limit %q of %d", name, got, tc.want, tc.bytes)
		}
	}
}

// A line read long after the kill is not the kill's.
func TestWatcherDropsALineFarFromTheKill(t *testing.T) {
	box := newFakeBox(t, true)
	w := box.watcher()
	w.check()
	w.takeLine(oomLine(constraintNone, "", "/user.slice/session-1.scope", "old", 1))
	box.now = box.now.Add(time.Minute)
	box.setCount("init.scope", 1)
	w.check()
	if last := w.Kills().Last; last == nil || last.Command != "" {
		t.Fatalf("last = %+v, want an unnamed kill", last)
	}
}

// A restart of the agent within a boot keeps the record and its counters: the
// kill it already counted is not counted again.
func TestWatcherKeepsItsRecordAcrossARestart(t *testing.T) {
	box := newFakeBox(t, false)
	box.setCount("system.slice/"+unitA, 0)
	w := box.watcher()
	w.check()
	box.setCount("system.slice/"+unitA, 1)
	box.setCount("system.slice", 1)
	w.check()
	w.takeLine(oomLine(constraintNone, "", "/docker/c1/system.slice/"+unitA, "python3", 1))

	again := box.watcher()
	again.check()
	got := again.Kills()
	if got.Count != 1 || got.Last == nil || got.Last.Command != "python3" || got.Last.ExecID != "ex_a" {
		t.Fatalf("after a restart: %+v, last %+v", got, got.Last)
	}
}

// A group that is removed and made again counts from zero, and one that is
// gone takes nothing from the count.
func TestWatcherCountsAGroupMadeAgainFromZero(t *testing.T) {
	box := newFakeBox(t, false)
	box.setCount("user.slice", 3)
	w := box.watcher()
	w.check()
	if got := w.Kills().Count; got != 3 {
		t.Fatalf("count = %d, want the 3 the box had before the agent read it", got)
	}
	if err := os.RemoveAll(filepath.Join(box.cgroup, "user.slice")); err != nil {
		t.Fatal(err)
	}
	w.check()
	box.setCount("user.slice", 1)
	w.check()
	if got := w.Kills().Count; got != 4 {
		t.Fatalf("count = %d, want 4", got)
	}
}

// A box sharing its host's cgroup namespace sees the host's whole tree: only
// the groups under its own init's are its own, and a kill elsewhere on the
// host is not counted.
func TestWatcherCountsOnlyTheBoxsOwnGroups(t *testing.T) {
	box := newFakeBox(t, false)
	box.write(filepath.Join(box.proc, "1", "cgroup"), "0::/system.slice/docker-c1.scope/init.scope\n")
	box.setCount("system.slice/docker-c1.scope/system.slice", 0)
	w := box.watcher()
	w.check()
	box.setCount("user.slice", 5)
	box.setCount("system.slice", 2)
	w.check()
	if got := w.Kills().Count; got != 0 {
		t.Fatalf("count = %d, want the host's kills left out", got)
	}
	box.setCount("system.slice/docker-c1.scope/system.slice", 1)
	w.check()
	if got := w.Kills().Count; got != 1 {
		t.Fatalf("count = %d, want the box's one kill", got)
	}
}

func TestNilWatcherRecordsNothing(t *testing.T) {
	var w *Watcher
	if got := w.Kills(); got.Count != 0 || got.Last != nil || w.Changes() != nil {
		t.Fatalf("nil watcher: %+v", got)
	}
}

// A read of a group's counter that fails keeps the group's count: the next
// read counts only the kills since, not every kill the group has had.
func TestWatcherKeepsAGroupsCountThroughAFailedRead(t *testing.T) {
	box := newFakeBox(t, false)
	box.setCount("user.slice", 2)
	w := box.watcher()
	w.check()
	box.write(filepath.Join(box.cgroup, "user.slice", "memory.events"), "")
	w.check()
	box.setCount("user.slice", 2)
	w.check()
	if got := w.Kills().Count; got != 2 {
		t.Fatalf("count = %d after a failed read, want the 2 already counted", got)
	}
	box.setCount("user.slice", 3)
	w.check()
	if got := w.Kills().Count; got != 3 {
		t.Fatalf("count = %d, want 3", got)
	}
}

// lockedBuffer is a log the reader writes from its own goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The kernel log reader does not stop at a failure: it opens the log again,
// and says each new error once.
func TestReadKmsgRetriesAFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kmsg")
	// A directory opens, and fails to read.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	var log lockedBuffer
	w := newWatcher(Config{KmsgPath: path, StatePath: filepath.Join(t.TempDir(), "state.json"), Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.readKmsg(ctx, make(chan kmsgRecord))
		close(done)
	}()
	waitFor(t, &log, "level=WARN")
	// The log changes under it; reading a plain file from its end meets
	// its end, a new error, which shows the reader tried again.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, &log, "EOF")
	cancel()
	<-done
	// Each error once: the directory's, then the file's end.
	if n := strings.Count(log.String(), "level=WARN"); n != 2 {
		t.Errorf("%d warnings, want one for each error:\n%s", n, log.String())
	}
}

// A box with no kernel log says so once, at Info, and stops looking.
func TestReadKmsgStopsWithoutALog(t *testing.T) {
	var log lockedBuffer
	w := newWatcher(Config{KmsgPath: filepath.Join(t.TempDir(), "kmsg"), StatePath: filepath.Join(t.TempDir(), "state.json"), Logger: slog.New(slog.NewTextHandler(&log, nil))})
	done := make(chan struct{})
	go func() {
		w.readKmsg(context.Background(), make(chan kmsgRecord))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader kept looking for a kernel log the box does not have")
	}
	if out := log.String(); strings.Count(out, "no kernel log") != 1 || !strings.Contains(out, "level=INFO") || strings.Contains(out, "level=WARN") {
		t.Errorf("log = %q, want one Info line", out)
	}
}

func waitFor(t *testing.T, log *lockedBuffer, text string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(log.String(), text) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in the log:\n%s", text, log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
