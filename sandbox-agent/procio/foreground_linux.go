package procio

import (
	"os"
	"strconv"
	"strings"
)

// foregroundGroupOf is the foreground group of the terminal pid's program runs
// on, from the program's own stat (tpgid): zero when it cannot be read.
func foregroundGroupOf(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// Past the command's name, which may hold spaces and parentheses: state,
	// ppid, pgrp, session, tty_nr, tpgid.
	stat := string(data)
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) < 6 {
		return 0
	}
	group, _ := strconv.Atoi(fields[5])
	return max(group, 0)
}
