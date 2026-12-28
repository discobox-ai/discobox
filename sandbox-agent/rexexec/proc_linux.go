package rexexec

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// parentPID is a process's parent, or 0.
func parentPID(pid int) int {
	fields := procStat(pid)
	if len(fields) < 2 {
		return 0
	}
	parent, _ := strconv.Atoi(fields[1])
	return parent
}

// pids are the processes /proc lists.
func pids() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	out := make([]int, 0, len(entries))
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil {
			out = append(out, pid)
		}
	}
	return out
}

// processUser is who a process runs as: its real user and group, and its
// supplementary groups.
func processUser(pid int) (uid, gid uint32, groups []uint32, err error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, 0, nil, err
	}
	ids := func(fields []string) ([]uint32, error) {
		out := make([]uint32, 0, len(fields))
		for _, field := range fields {
			id, err := strconv.ParseUint(field, 10, 32)
			if err != nil {
				return nil, err
			}
			out = append(out, uint32(id))
		}
		return out, nil
	}
	found := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		name, rest, _ := strings.Cut(line, ":")
		if name != "Uid" && name != "Gid" && name != "Groups" {
			continue
		}
		values, err := ids(strings.Fields(rest))
		if err != nil || (name != "Groups" && len(values) == 0) {
			return 0, 0, nil, fmt.Errorf("read %s of pid %d: %q", name, pid, rest)
		}
		switch name {
		case "Uid":
			uid = values[0]
		case "Gid":
			gid = values[0]
		default:
			groups = values
		}
		found++
	}
	if found != 3 {
		return 0, 0, nil, fmt.Errorf("pid %d says nothing of who it runs as", pid)
	}
	return uid, gid, groups, nil
}

// SignalUnit signals every process in unit's control group but this one,
// each confirmed in it as it is signaled.
func SignalUnit(unit string, sig syscall.Signal) {
	in := inUnitGroup(unit)
	for _, pid := range pids() {
		if pid != os.Getpid() {
			signalChecked(pid, in, sig)
		}
	}
}

// killChecked kills pid if ours says so of the process.
func killChecked(pid int, ours func(int) bool) { signalChecked(pid, ours, syscall.SIGKILL) }

// signalChecked signals pid if ours says so of the process the handle names,
// so a reused PID is not another's process signaled.
func signalChecked(pid int, ours func(int) bool, sig syscall.Signal) {
	handle, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return
	}
	defer func() { _ = unix.Close(handle) }()
	if !ours(pid) {
		return
	}
	if err := unix.PidfdSendSignal(handle, sig, nil, 0); err != nil {
		slog.Debug("signal a process", "pid", pid, "error", err)
	}
}

// killTree kills pid, its descendants and its session, of those in rex's
// group.
func (r *Runtime) killTree(root int) {
	if root <= 1 {
		return
	}
	all := pids()
	in := map[int]bool{root: true}
	for grew := true; grew; {
		grew = false
		for _, pid := range all {
			if in[pid] {
				continue
			}
			fields := procStat(pid)
			if len(fields) < 4 {
				continue
			}
			parent, _ := strconv.Atoi(fields[1])
			session, _ := strconv.Atoi(fields[3])
			if in[parent] || session == root {
				in[pid], grew = true, true
			}
		}
	}
	for pid := range in {
		killChecked(pid, r.cfg.InRexGroup)
	}
}

// killStrays kills every process left in rex's group but rex-server.
func (r *Runtime) killStrays(main int) {
	if main <= 1 {
		return
	}
	for _, pid := range pids() {
		if pid != main && pid != os.Getpid() {
			killChecked(pid, r.cfg.InRexGroup)
		}
	}
}

// groupInUnit reports whether a process group has a member in unit's control
// group: what the agent confirms before it signals one.
func groupInUnit(inUnit func(int, string) bool, group int, unit string) bool {
	if group <= 1 {
		return false
	}
	if processGroup(group) == group {
		return inUnit(group, unit)
	}
	for _, pid := range pids() {
		if processGroup(pid) == group && inUnit(pid, unit) {
			return true
		}
	}
	return false
}
