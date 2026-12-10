package boot

import (
	"bytes"
	"log/slog"
	"os"
	"strings"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
)

// The files a machine's name is in: its /etc/hostname, read by its init at
// every boot, its /etc/hosts, and the running kernel's own name (writing it is
// sethostname). Tests point them elsewhere.
var (
	hostnamePath       = "/etc/hostname"
	hostsPath          = "/etc/hosts"
	kernelHostnamePath = "/proc/sys/kernel/hostname"
)

// nameMachine names a machine for its sandbox (sandboxconfig.Hostname), as
// Docker names a container sandbox, at every wiring of the machine: at boot,
// at the agent's start, and in place at each placement (provisionMachine). A
// container runtime mounts its own /etc/hostname over its image's and resolves
// the name in its /etc/hosts; a machine boots its base's files as they are,
// which name whatever built the base (Debian's, "debuerreotype") and leave the
// machine unable to resolve its own name, as every sudo then says (#1599).
//
// /etc/hostname is written whole where it differs. /etc/hosts keeps every
// line but the machine's own name's (machineHosts): a machine made from
// another's snapshot carries the other's name line, which is replaced, not
// added to, so it never resolves both. The running kernel is named too where
// it has another name, since a machine is not restarted onto its first
// placement (ADR 26-11-23-458 §1) and its init read the base's /etc/hostname
// at boot.
//
// Every failure here is only logged: a machine under the wrong name still
// works, while a failed wiring powers it off at every boot (REVIEW.md). The
// agent names its own machine, so a sandbox pinned to an agent from before
// this keeps its base's name until it is moved onto a newer one.
func nameMachine(logger *slog.Logger, sandboxID string) {
	name := sandboxconfig.Hostname(sandboxID)
	if name == "" {
		return
	}
	if err := writeChanged(hostnamePath, []byte(name+"\n")); err != nil {
		logger.Warn("name the machine; it keeps its base's name", "hostname", name, "error", err)
	}
	current, err := os.ReadFile(hostsPath)
	if err != nil && !os.IsNotExist(err) {
		logger.Warn("resolve the machine's name; its /etc/hosts could not be read", "hostname", name, "error", err)
	} else if err := writeChanged(hostsPath, []byte(machineHosts(string(current), name))); err != nil {
		logger.Warn("resolve the machine's name", "hostname", name, "error", err)
	}
	if current, err := os.ReadFile(kernelHostnamePath); err == nil && strings.TrimSpace(string(current)) == name {
		return
	}
	// The kernel's file always exists, so the mode is never used.
	if err := os.WriteFile(kernelHostnamePath, []byte(name), 0o600); err != nil {
		logger.Warn("name the running machine; it takes its name at its next boot", "hostname", name, "error", err)
	}
}

// writeChanged writes data to path whole (fsdurable.WriteFile), unless path
// already holds it.
func writeChanged(path string, data []byte) error {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) {
		return nil
	}
	return fsdurable.WriteFile(path, data, 0o644)
}

// machineNameAddress is where Debian and Ubuntu resolve the name of a machine
// with no fixed address (vm-image/assemble-guest-image names the pool guest
// alike).
const machineNameAddress = "127.0.1.1"

// machineHosts is hosts, a machine's /etc/hosts, resolving hostname: every
// line at machineNameAddress, whatever name it holds, is replaced by one
// naming hostname, in the first one's place, or after the first 127.0.0.1
// line, or first. Every other line is kept as it is. An empty hosts gets
// localhost's lines too.
func machineHosts(hosts, hostname string) string {
	own := machineNameAddress + "\t" + hostname
	if hosts == "" {
		return "127.0.0.1\tlocalhost\n" + own + "\n" +
			"::1\tlocalhost ip6-localhost ip6-loopback\n"
	}
	lines := strings.SplitAfter(hosts, "\n")
	if !strings.HasSuffix(hosts, "\n") {
		lines[len(lines)-1] += "\n"
	} else {
		lines = lines[:len(lines)-1]
	}
	out := make([]string, 0, len(lines)+1)
	at := -1
	for _, line := range lines {
		fields := strings.Fields(line)
		switch {
		case len(fields) > 0 && fields[0] == machineNameAddress:
			if at < 0 {
				at = len(out)
				out = append(out, own+"\n")
			}
		default:
			out = append(out, line)
			if at < 0 && len(fields) > 0 && fields[0] == "127.0.0.1" {
				at = len(out)
				out = append(out, own+"\n")
			}
		}
	}
	if at < 0 {
		out = append([]string{own + "\n"}, out...)
	}
	return strings.Join(out, "")
}
