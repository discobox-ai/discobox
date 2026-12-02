package server

import (
	"testing"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/oomwatch"
)

// The status reports kills only once there has been one, and names the exec
// a kill was in as its terminal only when it is a terminal: a one-shot command
// is not one.
func TestSandboxAgentOOMKills(t *testing.T) {
	if _, ok := sandboxAgentOOMKills(oomwatch.Kills{}, nil); ok {
		t.Fatal("reported kills while there have been none")
	}
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	terminals := []execs.Exec{
		{ID: "ex_term", Metadata: map[string]string{"harnessId": "shell"}},
		{ID: "ex_oneshot"},
	}
	got, ok := sandboxAgentOOMKills(oomwatch.Kills{Count: 2, Last: &oomwatch.Kill{
		At: at, Command: "node", PID: 9, ExecID: "ex_term", Limit: oomwatch.LimitHost, LimitBytes: 3 << 30,
	}}, terminals)
	want := sandboxapi.SandboxAgentOOMKills{Count: 2, Last: sandboxapi.SandboxAgentOOMKill{
		At:         at,
		Command:    sandboxapi.NewOptString("node"),
		Pid:        sandboxapi.NewOptInt64(9),
		TerminalId: sandboxapi.NewOptString("ex_term"),
		Limit:      sandboxapi.NewOptSandboxAgentOOMKillLimit(sandboxapi.SandboxAgentOOMKillLimitHost),
		LimitBytes: sandboxapi.NewOptInt64(3 << 30),
	}}
	if !ok || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, ok, want)
	}
	got, _ = sandboxAgentOOMKills(oomwatch.Kills{Count: 1, Last: &oomwatch.Kill{At: at, ExecID: "ex_oneshot"}}, terminals)
	if got.Last.TerminalId.Set {
		t.Fatalf("a one-shot command was reported as a terminal: %+v", got.Last)
	}
}
