package filelock

import (
	"bytes"
	"os"
	"strconv"
)

// processStart reports whether pid is running and, when it can tell, when it
// started: the starttime field of /proc/<pid>/stat, in clock ticks since boot,
// which a reused pid does not share.
func processStart(pid int) (string, bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", processRunning(pid)
	}
	// The command name is in parentheses and may hold spaces or parentheses
	// of its own; the fields after the last ')' start at field 3 (state), so
	// starttime, field 22, is the 20th of them.
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return "", processRunning(pid)
	}
	fields := bytes.Fields(data[end+1:])
	if len(fields) < 20 {
		return "", processRunning(pid)
	}
	return string(fields[19]), true
}
