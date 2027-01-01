package model_test

import (
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// The last kill is read from the agent's status as reported; the size of a
// box's own limit is the agent's when it gives one (a machine's memory, the
// workload's cap) and otherwise the size it was made with, which only the
// server knows; a host limit's size is the agent's.
func TestLastOOMKill(t *testing.T) {
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		status      string
		memoryBytes int64
		want        *model.SandboxOOMKill
	}{
		"no status":           {"", 0, nil},
		"an older agent":      {`{"sessions":[]}`, 0, nil},
		"malformed":           {`{"oomKills":"x"}`, 0, nil},
		"none counted":        {`{"oomKills":{"count":0,"last":{"at":"2026-12-02T10:00:00Z"}}}`, 0, nil},
		"unattributed":        {`{"oomKills":{"count":1,"last":{"at":"2026-12-02T10:00:00Z"}}}`, 1 << 30, &model.SandboxOOMKill{At: at, Count: 1}},
		"the box's limit":     {`{"oomKills":{"count":3,"last":{"at":"2026-12-02T10:00:00Z","command":"node","pid":7,"terminalId":"ex_1","limit":"box"}}}`, 1 << 30, &model.SandboxOOMKill{At: at, Count: 3, Command: "node", PID: 7, TerminalID: "ex_1", Limit: "box", LimitBytes: 1 << 30}},
		"a box of no size":    {`{"oomKills":{"count":1,"last":{"at":"2026-12-02T10:00:00Z","limit":"box"}}}`, 0, &model.SandboxOOMKill{At: at, Count: 1, Limit: "box"}},
		"a machine's memory":  {`{"oomKills":{"count":1,"last":{"at":"2026-12-02T10:00:00Z","limit":"box","limitBytes":4294967296}}}`, 0, &model.SandboxOOMKill{At: at, Count: 1, Limit: "box", LimitBytes: 4294967296}},
		"a machine of a size": {`{"oomKills":{"count":1,"last":{"at":"2026-12-02T10:00:00Z","limit":"box","limitBytes":8371011584}}}`, 8 << 30, &model.SandboxOOMKill{At: at, Count: 1, Limit: "box", LimitBytes: 8371011584}},
		"the workload's cap":  {`{"oomKills":{"count":1,"last":{"at":"2026-12-02T10:00:00Z","command":"python3","limit":"box","limitBytes":1610612736}}}`, 2 << 30, &model.SandboxOOMKill{At: at, Count: 1, Command: "python3", Limit: "box", LimitBytes: 1610612736}},
		"the host's memory":   {`{"oomKills":{"count":1,"last":{"at":"2026-12-02T10:00:00Z","limit":"host","limitBytes":3221225472}}}`, 1 << 30, &model.SandboxOOMKill{At: at, Count: 1, Limit: "host", LimitBytes: 3221225472}},
		"an unknown limit":    {`{"oomKills":{"count":1,"last":{"at":"2026-12-02T10:00:00Z","limit":"cpuset","limitBytes":5}}}`, 0, &model.SandboxOOMKill{At: at, Count: 1}},
	} {
		sb := model.Sandbox{AgentFacts: model.SandboxAgentFactsOf([]byte(tc.status), false)}
		sb.MemoryBytes = tc.memoryBytes
		got := sb.LastOOMKill()
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}
