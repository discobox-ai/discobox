package model

import "time"

// ReportedTime is a time that came from a sandbox, in UTC, and whether it can
// be used. A sandbox can send a time that decodes and then does not encode: in
// UTC, 9999-12-31T23:59:59-01:00 is in the year 10000, which JSON refuses. Such
// a time stored with a sandbox would fail every later read or write that
// encodes it, and with it the reports of the pool's other sandboxes.
func ReportedTime(at time.Time) (time.Time, bool) {
	at = at.UTC()
	return at, at.Year() >= 1 && at.Year() <= 9999
}
