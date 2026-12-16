// Package workload caps a box's workload below its memory and keeps a reserve
// for the sandbox agent (ADR 26-12-12-200).
//
//   - The workload is systemd's system.slice: exec units, rex's run scopes,
//     Docker's containers, nix builds and feature services already run there.
//     Its MemoryMax is the box's memory less a reserve, and it has no swap, so
//     a process that outgrows the box is killed at the cap rather than the
//     whole guest thrashing on reclaim (§1).
//   - The agent's control path runs outside it, in discobox.slice: the agent,
//     dbus and journald, and discobox-terminals.slice, nested in it, for what
//     serves the box's terminals (rex-server) under one limit of its own
//     (§§2, 6). The units say so; this package sets the limits at runtime.
//   - The agent sets its own oom_score_adj to -1000 as it starts (Protect).
//     What it starts that runs the box's code is put back in the workload,
//     in a scope of its own (Start), and every child of the agent has the
//     agent's -1000 taken off it (Unprotect).
//
// Each is done only by an agent running in its own slice: anywhere else (a
// test, an agent whose unit is from before) the children are where they would
// be put, and capping a workload the agent is itself in would cap the agent.
package workload

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/sandbox-agent/boxcgroup"
)

const (
	// Slice is the box's workload, which the cap is on.
	Slice = "system.slice"
	// AgentSlice holds the agent's control path, outside the cap. Its name
	// has no dash: systemd nests a slice under the name before its last
	// dash, and a group's memory.min is limited by every ancestor's.
	AgentSlice = agentlayer.AgentSliceUnit
	// TerminalsSlice holds what serves the box's terminals, nested in
	// AgentSlice by its name, under one limit.
	TerminalsSlice = "discobox-terminals.slice"
)

const (
	mib = int64(1) << 20
	gib = int64(1) << 30

	// minReserve is the least the agent's slice, init and the kernel keep
	// outside the cap; also the least a cap may be.
	minReserve = 512 * mib
	// maxReserve is the most: past 16 GiB a box's reserve stops growing.
	maxReserve = 2 * gib
)

// Limits are what the agent sets for a box of Memory bytes. A zero Cap is a
// box too small for one, which gets neither limit.
type Limits struct {
	Memory  int64
	Reserve int64
	// Cap is system.slice's MemoryMax.
	Cap int64
	// Terminals is TerminalsSlice's MemoryMax: half the reserve.
	Terminals int64
}

// Plan is the limits for a box of memory bytes (§3): a reserve of an eighth
// of it, at least 512 MiB and at most 2 GiB, and a cap of the rest. A box
// whose cap would be 512 MiB or less gets none.
func Plan(memory int64) Limits {
	reserve := min(max(minReserve, memory/8), maxReserve)
	limits := Limits{Memory: memory, Reserve: reserve}
	if memory-reserve > minReserve {
		limits.Cap = memory - reserve
		limits.Terminals = reserve / 2
	}
	return limits
}

// BoxMemory is the memory the box can use (§4): a machine's kernel's
// MemTotal, which is the size the box was made with; a container's own limit,
// its cgroup root's memory.max; and for a container with none, MemTotal where
// it runs. Zero is unknown.
func BoxMemory(cgroupRoot, procRoot, containerFile string) int64 {
	total := boxcgroup.MemTotalBytes(procRoot)
	if boxcgroup.IsMachine(cgroupRoot, containerFile) {
		return total
	}
	root := boxcgroup.BoxCgroupRoot(cgroupRoot, procRoot)
	limit, ok := readBytes(filepath.Join(root, "memory.max"))
	if !ok || limit <= 0 || (total > 0 && limit >= total) {
		return total
	}
	return limit
}

// agentGroup is the agent's own unit's group, read from /proc/self/cgroup's
// text, when it runs in AgentSlice; false anywhere else.
func agentGroup(selfCgroup string) (string, bool) {
	for _, line := range strings.Split(selfCgroup, "\n") {
		group, ok := strings.CutPrefix(strings.TrimSpace(line), "0::")
		if !ok {
			continue
		}
		if strings.HasSuffix(group, "/"+AgentSlice+"/"+agentlayer.AgentServiceUnit) {
			return group, true
		}
		return "", false
	}
	return "", false
}

// parsePIDs reads a cgroup.procs file's text.
func parsePIDs(text string) []int {
	var pids []int
	for _, field := range strings.Fields(text) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

func readBytes(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}
