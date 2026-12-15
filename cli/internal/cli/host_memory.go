package cli

import (
	"fmt"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
)

// hostMemoryWarnings is a line for each pool among sandboxes' whose VM runs on
// a machine the server reads as critically short of memory (ADR
// 26-12-02-595 §3), once per pool, in the order the pools first appear. The
// reason is the server's sentence of the machine's figures. serverOf names
// each sandbox's server when the listing spans more than one, as the SERVER
// column does, and is nil when it does not; two servers' pools can share a
// name ("default"), so the warning then says which server's it is.
func hostMemoryWarnings(sandboxes []apimodel.Sandbox, serverOf map[string]string) []string {
	seen := map[string]bool{}
	var lines []string
	for _, sandbox := range sandboxes {
		pool, ok := sandbox.Pool.Get()
		server := serverOf[sandbox.ID]
		if !ok || seen[server+"\x00"+pool.ID] {
			continue
		}
		seen[server+"\x00"+pool.ID] = true
		pressure, ok := pool.HostMemoryPressure.Get()
		if !ok {
			continue
		}
		name := fmt.Sprintf("%q", terminalSafe(pool.Name))
		if server != "" {
			name += fmt.Sprintf(" on server %q", terminalSafe(server))
		}
		lines = append(lines, fmt.Sprintf(
			"warning: the machine running pool %s has been short of memory since %s: %s. Free some memory, or the pool's discoboxes may stall and its VM restart.",
			name, hostMemorySince(pressure.Since, time.Now()), terminalSafe(pressure.Reason)))
	}
	return lines
}

// hostMemoryReason is what the console's machine row says of the first pool
// among pools whose machine is short of memory, "" when none is: every local
// pool VM runs on the same machine, so one says it for all.
func hostMemoryReason(pools []apimodel.Pool) string {
	for _, pool := range pools {
		if pressure, ok := pool.HostMemoryPressure.Get(); ok {
			return terminalSafe(pressure.Reason)
		}
	}
	return ""
}

// hostMemorySince is a time of day, or a date and time once it is not today.
func hostMemorySince(since, now time.Time) string {
	since = since.In(now.Location())
	if y, m, d := since.Date(); y == now.Year() && m == now.Month() && d == now.Day() {
		return since.Format("15:04")
	}
	return since.Format("Jan 2 15:04")
}
