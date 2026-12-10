package sandboxconfig

import (
	"strings"

	"github.com/discobox-ai/x/id"
)

// Hostname is what `hostname` reports inside a sandbox: the sandbox ID spelled
// with a hyphen (id.Hostname, "sbx-<random>"), so a shell prompt names the
// sandbox a user can address instead of a random container ID. The CLI and
// the SSH ingress read that spelling back as the ID (id.Canonical). The
// underscore is not legal in a hostname. The result is reduced to a legal RFC
// 1123 label; an ID that survives nothing usable returns "", which leaves the
// name the sandbox would otherwise have.
//
// The pool gives it to a container sandbox's runtime (Docker's hostname); a
// machine sandbox's agent names its own machine with it, since no runtime
// does that for a machine.
func Hostname(sandboxID string) string {
	host := strings.ToLower(strings.TrimSpace(id.Hostname(sandboxID)))
	host = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, host)
	if len(host) > 63 {
		host = host[:63]
	}
	return strings.Trim(host, "-")
}
