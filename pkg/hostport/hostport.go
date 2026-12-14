// Package hostport reads a port the one way every side compares it: as the
// number Go dials. It is standard library only, so pkg/agentcreds, and the
// in-sandbox discobox-access client built on it, can read a port as the
// proxy does without linking what hostscope maps hosts with.
package hostport

import "strconv"

// Port is a port read as the number it dials, written the one way: decimal
// with no leading zero. Go's dialer reads `0443` and `00443` as 443, so a rule
// that compared the string would read them as another port and be stepped
// around (#2470). ok is false for anything but decimal digits, leading zeros
// allowed, naming 0–65535: an empty port, a sign or an underscore included,
// which ParseUint with its base given refuses.
func Port(port string) (canonical string, ok bool) {
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}
