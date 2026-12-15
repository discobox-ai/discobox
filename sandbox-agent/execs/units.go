package execs

import "strings"

// unitType is the suffix systemd gives every exec unit. Unit names are stored
// and passed around without it, whatever the unit manager — nextUnitGeneration
// parses a bare name, and a stored name with the suffix would make every
// relaunch collide on generation 2 — so SystemdRunner appends it at the D-Bus
// boundary, and unitBaseName strips it off everything coming back, including
// records an earlier runner stored with it.
const unitType = ".service"

// unitBaseName is the name stored on an Exec: without its type, a shim
// run's service's or a rex run's scope's (scopeType).
func unitBaseName(name string) string {
	name = strings.TrimSpace(name)
	if base, ok := strings.CutSuffix(name, scopeType); ok {
		return base
	}
	return strings.TrimSuffix(name, unitType)
}
