package oomwatch

import (
	"errors"
	"strconv"
	"strings"
	"syscall"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// kmsgRecord is one record read from /dev/kmsg: its syslog facility, and its
// message. A read of the device returns exactly one record,
// "prio,seq,usec,flags;message" followed by continuation lines (" KEY=value"),
// which are dropped.
//
// The facility is what tells the kernel's own lines from a process's: the
// kernel logs with facility 0, and a write to /dev/kmsg from userspace is
// given LOG_USER when it names none (devkmsg_write). In a container the log
// is the pool VM's, and another box's root can write to it, so only a
// facility-0 record is taken.
type kmsgRecord struct {
	Facility int
	Message  string
}

func (r kmsgRecord) fromKernel() bool {
	return r.Facility == 0
}

func parseKmsgRecord(raw string) (kmsgRecord, bool) {
	header, message, ok := strings.Cut(raw, ";")
	if !ok {
		return kmsgRecord{}, false
	}
	prio, _, ok := strings.Cut(header, ",")
	if !ok {
		return kmsgRecord{}, false
	}
	value, err := strconv.Atoi(prio)
	if err != nil || value < 0 {
		return kmsgRecord{}, false
	}
	message, _, _ = strings.Cut(message, "\n")
	return kmsgRecord{Facility: value >> 3, Message: message}, true
}

// oomKillLine is what the kernel's "oom-kill:" summary line says of one kill:
//
//	oom-kill:constraint=CONSTRAINT_NONE,nodemask=(null),cpuset=/,mems_allowed=0,global_oom,task_memcg=/system.slice/discobox-exec-x.service,task=python3,pid=13736,uid=1000
//
// The fields before task_memcg vary by kernel and by constraint (oom_memcg=,
// the group whose limit was reached, is there for CONSTRAINT_MEMCG);
// mems_allowed is a list that can hold commas. So the constraint and
// oom_memcg are read from the front and the rest from the back: the command
// name (the process's comm, which its owner chooses) is the only field left
// between task= and pid=.
type oomKillLine struct {
	Constraint string
	OOMMemcg   string
	TaskMemcg  string
	Command    string
	PID        int64
}

const (
	constraintNone  = "CONSTRAINT_NONE"
	constraintMemcg = "CONSTRAINT_MEMCG"
)

func parseOOMKillLine(message string) (oomKillLine, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(message), "oom-kill:")
	if !ok {
		return oomKillLine{}, false
	}
	var line oomKillLine
	if value, ok := strings.CutPrefix(rest, "constraint="); ok {
		line.Constraint, _, _ = strings.Cut(value, ",")
	}
	memcgAt := strings.Index(rest, "task_memcg=")
	if memcgAt < 0 {
		return oomKillLine{}, false
	}
	if oomAt := strings.Index(rest[:memcgAt], "oom_memcg="); oomAt >= 0 {
		line.OOMMemcg, _, _ = strings.Cut(rest[oomAt+len("oom_memcg="):memcgAt], ",")
	}
	tail := rest[memcgAt+len("task_memcg="):]
	if uidAt := strings.LastIndex(tail, ",uid="); uidAt >= 0 {
		tail = tail[:uidAt]
	}
	pidAt := strings.LastIndex(tail, ",pid=")
	if pidAt < 0 {
		return oomKillLine{}, false
	}
	pid, err := strconv.ParseInt(tail[pidAt+len(",pid="):], 10, 64)
	if err != nil {
		return oomKillLine{}, false
	}
	line.PID = pid
	tail = tail[:pidAt]
	memcg, command, ok := strings.Cut(tail, ",task=")
	if !ok {
		return oomKillLine{}, false
	}
	line.TaskMemcg, line.Command = memcg, command
	return line, true
}

// execUnitOf is the exec unit a kill's group is, when it is one: the group
// "<box root>/system.slice/discobox-exec-<id>[-gN].service". The kernel writes
// the path from its own root, so in a container it carries the container's
// own prefix before the box's groups; that prefix is returned as the box's
// root, in the kernel's terms.
func execUnitOf(memcg string) (unit, boxRoot string, ok bool) {
	slash := strings.LastIndex(memcg, "/")
	unit = memcg[slash+1:]
	if slash < 0 || !execs.IsExecUnit(unit) {
		return "", "", false
	}
	boxRoot, ok = strings.CutSuffix(memcg[:slash], "/"+execs.UnitSlice)
	if !ok {
		return "", "", false
	}
	return unit, boxRoot, true
}

func isEPIPE(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}
