package execs

// NewUnitManager is the unit manager a Manager supervises its execs with
// when it was given none: systemd, which a Linux sandbox's PID 1 is.
func NewUnitManager(string) UnitManager {
	return NewSystemdRunner()
}
