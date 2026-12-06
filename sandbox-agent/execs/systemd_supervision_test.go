//go:build linux

package execs

import (
	"os"
	"testing"
)

// The same contract the Supervisor passes, against the sandbox's own systemd.
// Starting a transient unit needs root as well as the bus, so it runs where
// the agent itself would — in a sandbox, as root — and skips elsewhere.
func TestSystemdRunnerPassesTheUnitManagerContract(t *testing.T) {
	requireSystemBus(t)
	if os.Geteuid() != 0 {
		t.Skip("starting a transient unit needs root")
	}
	testUnitManagerContract(t, func(t *testing.T, _ string) UnitManager {
		runner := NewSystemdRunner()
		t.Cleanup(runner.Close)
		return runner
	})
}

// A process that left the command's session on purpose — what `discobox exec
// <box> -- sh -c 'setsid nohup server &'` starts — still ends with the exec
// (#1579): the unit's control group holds it whatever session it is in. An
// exec meant to keep a server up is one whose command is the server, started
// with `discobox exec -d`.
func TestSystemdRunnerEndsADetachedProcessWithItsExec(t *testing.T) {
	requireSystemBus(t)
	if os.Geteuid() != 0 {
		t.Skip("starting a transient unit needs root")
	}
	agent := startContractAgent(t, func(t *testing.T, _ string) UnitManager {
		runner := NewSystemdRunner()
		t.Cleanup(runner.Close)
		return runner
	}, contractRuntimeDir(t), newContractAudit())
	unit, pid := leaveRunning(t, agent, `setsid nohup sh -c 'echo $$ > %q; exec sleep 600' </dev/null >/dev/null 2>&1 &`)
	waitForUnitToEnd(t, agent, unit, pid)
}
