// Package oomwatch records the kernel's out-of-memory kills in this sandbox
// (ADR 26-12-01-242 §2). The sandbox agent is the one component present in
// every runtime a box runs in — a container on the host's Docker, a container
// in a pool VM, a machine of its own — so it, not the pool agent, detects them.
//
//   - That a kill happened, and how many: the sum of oom_kill in memory.events
//     over the top-level groups under the box's cgroup root. The counter is
//     hierarchical, so the sum covers every process in the box.
//   - Which terminal it was in: the exec unit whose own oom_kill rose. Each
//     unit's memory.events is watched, because a unit that ends is collected
//     and its counter goes with it.
//   - The process's name and pid, and the limit that applied: the kernel log's
//     "oom-kill:" line for the kill, read as it is logged. In a container the
//     log is the pool VM's: it holds other boxes' kills, and another box's
//     root can write to it. So only the kernel's own records are read, and
//     only a line naming an exec unit of this box whose counter rose with it
//     is taken; a box never reports a line it did not attribute to itself.
//
// What it recorded lives under /run, so a restart of the agent keeps it and a
// new boot of the box starts with none: a kill is a fact about a run of the
// box.
package oomwatch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/resources"
	"github.com/discobox-ai/discobox/sandbox-agent/statuswait"
)

// Limit says which memory ran out: the box's own, or the memory where the box
// runs (a pool VM's, or a Docker host's), which other boxes share.
type Limit string

const (
	LimitBox  Limit = "box"
	LimitHost Limit = "host"
)

// Kill is one out-of-memory kill. Every field but At is there only where it
// could be attributed.
type Kill struct {
	At      time.Time `json:"at"`
	Command string    `json:"command,omitempty"`
	// PID is the process's ID as the kernel numbers it: in a container, its
	// PID in the pool VM or on the host, not in the box.
	PID int64 `json:"pid,omitempty"`
	// ExecID is the exec whose unit the process was in.
	ExecID string `json:"execId,omitempty"`
	Limit  Limit  `json:"limit,omitempty"`
	// LimitBytes is the size of the memory that ran out, where the agent
	// knows it: MemTotal where the box runs. A container's own limit is the
	// server's to fill, from the size the box was made with.
	LimitBytes int64 `json:"limitBytes,omitempty"`
}

// Kills is what the sandbox agent reports: how many kills this boot, and the
// last one.
type Kills struct {
	Count int64 `json:"count"`
	Last  *Kill `json:"last,omitempty"`
}

const (
	// DefaultStatePath is under /run, which a new boot of the box empties.
	DefaultStatePath = "/run/discobox/oom-kills.json"

	// rescanInterval is how often the cgroup tree is listed again for the
	// groups to watch, and every counter read whatever the watch said: a
	// unit started since, and a missed notification, are caught by it.
	rescanInterval = 5 * time.Second
	// matchWindow is how far apart a counter's rise and the kernel log's line
	// for it may be read and still be taken as the same kill. The kernel
	// writes both within the one kill; they reach the agent by different
	// paths, and a unit's counter can be read before the box-wide sum moves.
	matchWindow = 10 * time.Second
	// kmsgRetryFirst and kmsgRetryLongest bound the wait before the kernel log is
	// opened again after a failure.
	kmsgRetryFirst   = time.Second
	kmsgRetryLongest = time.Minute
)

// Config says where the watcher reads. Its zero value reads the real paths.
type Config struct {
	CgroupRoot string
	KmsgPath   string
	ProcRoot   string
	StatePath  string
	// ContainerFile is systemd's marker of running in a container.
	ContainerFile string
	Logger        *slog.Logger
	Now           func() time.Time
}

func (c Config) normalized() Config {
	if c.CgroupRoot == "" {
		c.CgroupRoot = "/sys/fs/cgroup"
	}
	if c.KmsgPath == "" {
		c.KmsgPath = "/dev/kmsg"
	}
	if c.ProcRoot == "" {
		c.ProcRoot = "/proc"
	}
	if c.StatePath == "" {
		c.StatePath = DefaultStatePath
	}
	if c.ContainerFile == "" {
		c.ContainerFile = resources.SystemdContainerFile
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// state is what is kept across a restart of the agent within a boot: the
// record, and the counters it was taken from.
type state struct {
	Kills
	// Groups is each top-level group's last oom_kill, by name; Units each
	// exec unit's. Only a non-zero count is kept: a group read for the first
	// time is counted from zero.
	Groups map[string]int64 `json:"groups,omitempty"`
	Units  map[string]int64 `json:"units,omitempty"`
}

// sighting is something read at a time: a kernel log line, or the exec unit
// whose counter rose. claimed is a unit's rise already given to a kill, which
// names no other: one rise is one kill.
type sighting[T any] struct {
	value   T
	at      time.Time
	claimed bool
}

// Watcher records the box's out-of-memory kills. A nil Watcher records none.
type Watcher struct {
	cfg Config
	// machine is a box that is a whole machine, whose kernel and its log are
	// its own.
	machine bool
	// boxRoot is the box's cgroup root as this process sees the tree: the
	// cgroup root itself, unless the box shares its host's cgroup namespace.
	boxRoot  string
	memTotal int64

	mu sync.Mutex
	st state
	// line is the last kernel log line not yet matched to a kill; unitRose
	// the exec unit whose counter last rose, and when.
	line     *sighting[oomKillLine]
	unitRose *sighting[string]
	changes  statuswait.Signal
}

// newWatcher reads what an earlier run of the agent in this boot recorded.
func newWatcher(cfg Config) *Watcher {
	cfg = cfg.normalized()
	w := &Watcher{
		cfg:      cfg,
		machine:  resources.IsMachine(cfg.CgroupRoot, cfg.ContainerFile),
		boxRoot:  boxCgroupRoot(cfg.CgroupRoot, cfg.ProcRoot),
		memTotal: memTotalBytes(cfg.ProcRoot),
	}
	if data, err := os.ReadFile(cfg.StatePath); err == nil {
		if err := json.Unmarshal(data, &w.st); err != nil {
			cfg.Logger.Warn("read out-of-memory kill record", "path", cfg.StatePath, "error", err)
			w.st = state{}
		}
	}
	return w
}

// Kills is the record as it stands.
func (w *Watcher) Kills() Kills {
	if w == nil {
		return Kills{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := Kills{Count: w.st.Count}
	if w.st.Last != nil {
		last := *w.st.Last
		out.Last = &last
	}
	return out
}

// Changes moves whenever a kill is recorded, or a recorded one learns its
// process. A nil watcher has none.
func (w *Watcher) Changes() *statuswait.Signal {
	if w == nil {
		return nil
	}
	return &w.changes
}

// Run watches until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	if w == nil {
		return
	}
	// A notification only says to read the counters again, so any number of
	// them waiting is one.
	poke := make(chan struct{}, 1)
	notify, err := fsnotify.NewWatcher()
	if err != nil {
		w.cfg.Logger.Warn("watch out-of-memory kills: falling back to the rescan", "error", err)
	} else {
		defer notify.Close()
		go forwardNotifications(ctx, notify, poke)
	}
	lines := make(chan kmsgRecord, 16)
	go w.readKmsg(ctx, lines)

	watched := map[string]bool{}
	w.rescan(notify, watched)
	ticker := time.NewTicker(rescanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.rescan(notify, watched)
		case <-poke:
			w.check()
		case record := <-lines:
			w.takeLine(record)
		}
	}
}

// forwardNotifications drains the watch's events and errors, each a reason to
// read the counters again: an error is an inotify queue overflow or the like,
// after which a change may have gone unsaid. It never calls Add or Remove,
// which on some platforms wait on the reader of these channels.
func forwardNotifications(ctx context.Context, notify *fsnotify.Watcher, poke chan<- struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-notify.Events:
			if !ok {
				return
			}
		case _, ok := <-notify.Errors:
			if !ok {
				return
			}
		}
		select {
		case poke <- struct{}{}:
		default:
		}
	}
}

// rescan lists the groups to watch, adds a watch for each new one, and reads
// every counter.
func (w *Watcher) rescan(notify *fsnotify.Watcher, watched map[string]bool) {
	if notify != nil {
		groups, units := w.listGroups()
		seen := map[string]bool{}
		for _, group := range append(groups, units...) {
			file := filepath.Join(group, "memory.events")
			seen[file] = true
			if watched[file] {
				continue
			}
			// cgroup v2 signals a change to memory.events as a modification
			// of the file.
			if err := notify.Add(file); err == nil {
				watched[file] = true
			}
		}
		// A removed group's watch went with it; only the bookkeeping is left.
		for file := range watched {
			if !seen[file] {
				delete(watched, file)
			}
		}
	}
	w.check()
}

// listGroups is the top-level groups under the box's cgroup root, and the
// exec units, each as its directory.
func (w *Watcher) listGroups() (groups, units []string) {
	entries, _ := os.ReadDir(w.boxRoot)
	for _, entry := range entries {
		if entry.IsDir() {
			groups = append(groups, filepath.Join(w.boxRoot, entry.Name()))
		}
	}
	slice := filepath.Join(w.boxRoot, execs.UnitSlice)
	entries, _ = os.ReadDir(slice)
	for _, entry := range entries {
		if entry.IsDir() && execs.IsExecUnit(entry.Name()) {
			units = append(units, filepath.Join(slice, entry.Name()))
		}
	}
	return groups, units
}

// check reads every counter and records a kill for each rise of the box-wide
// sum.
func (w *Watcher) check() {
	groups, units := w.listGroups()
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.cfg.Now().UTC()

	rise := int64(0)
	current := map[string]int64{}
	for _, group := range groups {
		name := filepath.Base(group)
		count, err := readOOMKill(group)
		if errors.Is(err, fs.ErrNotExist) {
			// Removed since it was listed: forgotten, as a group that is gone.
			continue
		}
		if err != nil {
			// A read that failed says nothing of a group still there: it
			// keeps its count, or its next read would count every kill it
			// has had again.
			if last := w.st.Groups[name]; last > 0 {
				current[name] = last
			}
			continue
		}
		// A group removed and made again starts from zero; one that is gone
		// is forgotten, so its next instance does too.
		if last := w.st.Groups[name]; count > last {
			rise += count - last
		} else if count < last {
			rise += count
		}
		if count > 0 {
			current[name] = count
		}
	}
	w.st.Groups = current

	unitsMoved := false
	for _, group := range units {
		count, err := readOOMKill(group)
		if err != nil {
			continue
		}
		name := filepath.Base(group)
		if count > w.st.Units[name] {
			if w.st.Units == nil {
				w.st.Units = map[string]int64{}
			}
			w.st.Units[name] = count
			w.unitRose = &sighting[string]{value: name, at: now}
			unitsMoved = true
		}
	}

	changed := false
	if rise > 0 {
		w.st.Count += rise
		w.st.Last = &Kill{At: now}
		changed = true
		w.cfg.Logger.Warn("out-of-memory kill in the sandbox", "count", w.st.Count)
	}
	// The unit's counter can be read before the sum moves, or after: either
	// way it names the terminal of the kill it came with, and only that one.
	if last := w.st.Last; last != nil && last.ExecID == "" && w.unitRose != nil && !w.unitRose.claimed && within(last.At, w.unitRose.at) {
		last.ExecID = execs.ExecIDFromUnit(w.unitRose.value)
		w.unitRose.claimed = true
		changed = true
	}
	if w.matchLineLocked(now) {
		changed = true
	}
	if changed || unitsMoved {
		w.saveLocked()
	}
	if changed {
		w.changes.Changed()
	}
}

// takeLine keeps a kernel log line that may name a kill in this box, and
// matches it to one.
func (w *Watcher) takeLine(record kmsgRecord) {
	if !record.fromKernel() {
		return
	}
	parsed, ok := parseOOMKillLine(record.Message)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.cfg.Now().UTC()
	w.line = &sighting[oomKillLine]{value: parsed, at: now}
	if w.matchLineLocked(now) {
		w.saveLocked()
		w.changes.Changed()
	}
}

// matchLineLocked names the last kill from the kernel log's line for it, when
// it has one this box can claim: a line read close to the kill, and, in a
// container, naming the exec unit whose own counter rose with it, a rise not
// given to another kill. A machine's
// kernel is its own, so any line read with a kill is the kill's. A line that
// matches no kill within the window is dropped.
func (w *Watcher) matchLineLocked(now time.Time) bool {
	line := w.line
	if line == nil {
		return false
	}
	last := w.st.Last
	if last == nil || last.Command != "" || !within(last.At, line.at) {
		if now.Sub(line.at) > matchWindow {
			w.line = nil
		}
		return false
	}
	unit, boxRoot, inUnit := execUnitOf(line.value.TaskMemcg)
	if !w.machine && !w.unitRoseFor(last, unit, inUnit, line.at) {
		if now.Sub(line.at) > matchWindow {
			w.line = nil
		}
		return false
	}
	w.line = nil
	last.Command, last.PID = line.value.Command, line.value.PID
	if inUnit {
		last.ExecID = execs.ExecIDFromUnit(unit)
		if w.unitRose != nil && w.unitRose.value == unit {
			w.unitRose.claimed = true
		}
	}
	last.Limit, last.LimitBytes = w.limitOf(line.value, boxRoot, inUnit)
	w.cfg.Logger.Warn("out-of-memory kill in the sandbox", "command", last.Command, "pid", last.PID, "execId", last.ExecID, "limit", last.Limit)
	return true
}

// unitRoseFor is whether the last unit rise is the one a container's line
// for the kill last needs: the line's own unit, read close to it, and not
// given to another kill.
func (w *Watcher) unitRoseFor(last *Kill, unit string, inUnit bool, at time.Time) bool {
	rose := w.unitRose
	if !inUnit || rose == nil || rose.value != unit || !within(rose.at, at) {
		return false
	}
	return !rose.claimed || last.ExecID == execs.ExecIDFromUnit(unit)
}

// limitOf is which memory ran out. Running out where the box runs is, for a
// machine, the box's own memory, and for a container the host's, which other
// boxes share. A group's limit is the box's only when the group is the box's
// own root, the container: a machine has no limit of its own beyond its
// memory, and a group inside the box (a container run in it with a limit of
// its own) is neither.
func (w *Watcher) limitOf(line oomKillLine, boxRoot string, inUnit bool) (Limit, int64) {
	switch line.Constraint {
	case constraintNone:
		if w.machine {
			return LimitBox, w.memTotal
		}
		return LimitHost, w.memTotal
	case constraintMemcg:
		if !w.machine && inUnit && boxRoot != "" && line.OOMMemcg == boxRoot {
			return LimitBox, 0
		}
	}
	return "", 0
}

func within(a, b time.Time) bool {
	d := a.Sub(b)
	return d <= matchWindow && d >= -matchWindow
}

func (w *Watcher) saveLocked() {
	data, err := json.Marshal(w.st)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(w.cfg.StatePath), 0o755); err != nil {
		w.cfg.Logger.Warn("save out-of-memory kill record", "error", err)
		return
	}
	tmp := w.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		w.cfg.Logger.Warn("save out-of-memory kill record", "error", err)
		return
	}
	if err := os.Rename(tmp, w.cfg.StatePath); err != nil {
		w.cfg.Logger.Warn("save out-of-memory kill record", "error", err)
	}
}

// readKmsg sends the kernel log's records logged from now on, until ctx ends.
// What was logged before the agent started is not read: it may be another
// boot's, and the log's timestamps are on a clock no file of the box's own
// boot can be compared with. A kill from then is still counted, unnamed. A
// box that cannot read the log names no kill.
func (w *Watcher) readKmsg(ctx context.Context, out chan<- kmsgRecord) {
	// A box without a log (a Windows guest, a container not given
	// /dev/kmsg) never has one: it says so once and does not look again.
	// Any other failure to open or read the log is retried for as long as
	// the agent runs, so a kill after it is named once the log reads again,
	// and is said once for each new error, not on each retry.
	logged := ""
	delay := kmsgRetryFirst
	for {
		read, err := w.readKmsgOnce(ctx, out)
		if ctx.Err() != nil {
			return
		}
		if !read && errors.Is(err, fs.ErrNotExist) {
			w.cfg.Logger.Info("out-of-memory kills will not name their process: no kernel log", "path", w.cfg.KmsgPath)
			return
		}
		if read {
			logged, delay = "", kmsgRetryFirst
		}
		if err.Error() != logged {
			logged = err.Error()
			w.cfg.Logger.Warn("out-of-memory kills will not name their process until the kernel log reads again", "path", w.cfg.KmsgPath, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, kmsgRetryLongest)
	}
}

// readKmsgOnce reads the kernel log from its end until a read fails, and
// says whether it read a record before it did.
func (w *Watcher) readKmsgOnce(ctx context.Context, out chan<- kmsgRecord) (read bool, err error) {
	file, err := os.Open(w.cfg.KmsgPath)
	if err != nil {
		return false, err
	}
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer func() {
		if stop() {
			_ = file.Close()
		}
	}()
	// The log is read from now: a record from before has a timestamp on a
	// clock a suspended box cannot compare with its kills.
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		return false, err
	}
	// Each read of /dev/kmsg returns one record, and fails with EINVAL on a
	// buffer too small for it.
	buf := make([]byte, 8192)
	for {
		n, err := file.Read(buf)
		if err != nil {
			// EPIPE: records were overwritten before they were read; the
			// next read carries on from the oldest still held.
			if isEPIPE(err) {
				continue
			}
			return read, err
		}
		read = true
		record, ok := parseKmsgRecord(string(buf[:n]))
		if !ok {
			continue
		}
		select {
		case out <- record:
		case <-ctx.Done():
			return read, ctx.Err()
		}
	}
}

func readOOMKill(group string) (int64, error) {
	data, err := os.ReadFile(filepath.Join(group, "memory.events"))
	if err != nil {
		return 0, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), " ")
		if !ok || key != "oom_kill" {
			continue
		}
		return strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	}
	return 0, errNoOOMKillCount
}

var errNoOOMKillCount = errors.New("memory.events has no oom_kill count")

// boxCgroupRoot is the box's root in the cgroup tree as mounted at
// cgroupRoot: the group of the box's init (PID 1), above its own init.scope.
// In a box with a cgroup namespace of its own that is the mount's root; one
// that shares its host's sees the host's whole tree, and its own groups are
// under its init's.
func boxCgroupRoot(cgroupRoot, procRoot string) string {
	data, err := os.ReadFile(filepath.Join(procRoot, "1", "cgroup"))
	if err != nil {
		return cgroupRoot
	}
	for _, line := range strings.Split(string(data), "\n") {
		group, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		group = path.Clean("/" + strings.TrimSpace(group))
		if path.Base(group) == "init.scope" {
			group = path.Dir(group)
		}
		return filepath.Join(cgroupRoot, filepath.FromSlash(group))
	}
	return cgroupRoot
}

// memTotalBytes is the memory where the box runs, /proc/meminfo's MemTotal.
func memTotalBytes(procRoot string) int64 {
	data, err := os.ReadFile(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		value, ok := strings.CutPrefix(line, "MemTotal:")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			return 0
		}
		kib, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0
		}
		return kib * 1024
	}
	return 0
}
