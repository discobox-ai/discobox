package model

import (
	"encoding/json"
	"time"
)

// Out-of-memory kill limits (SandboxOOMKill.Limit): the box's own memory
// size, or the memory where it runs, which a pool's boxes share.
const (
	SandboxOOMKillLimitBox  = "box"
	SandboxOOMKillLimitHost = "host"
)

// SandboxOOMKill is the last out-of-memory kill in a sandbox, as its sandbox
// agent last reported it (ADR 26-12-01-242 §3). It is stored as one of the
// sandbox's agent facts, and a new boot's first status, which has none,
// clears it.
type SandboxOOMKill struct {
	At         time.Time `json:"at"`
	Count      int64     `json:"count"`
	Command    string    `json:"command,omitempty"`
	PID        int64     `json:"pid,omitempty"`
	TerminalID string    `json:"terminalId,omitempty"`
	Limit      string    `json:"limit,omitempty" enum:"box,host"`
	LimitBytes int64     `json:"limitBytes,omitempty"`
}

// reportedOOMKill reads the last out-of-memory kill from an agent status, with
// the limit as the agent gave it. Nil when the agent reported none, as an
// agent that predates the report does.
func reportedOOMKill(status []byte) *SandboxOOMKill {
	var document struct {
		OOMKills *struct {
			Count int64 `json:"count"`
			Last  *struct {
				At         time.Time `json:"at"`
				Command    string    `json:"command"`
				PID        int64     `json:"pid"`
				TerminalID string    `json:"terminalId"`
				Limit      string    `json:"limit"`
				LimitBytes int64     `json:"limitBytes"`
			} `json:"last"`
		} `json:"oomKills"`
	}
	if json.Unmarshal(status, &document) != nil || document.OOMKills == nil || document.OOMKills.Last == nil || document.OOMKills.Count <= 0 {
		return nil
	}
	last := document.OOMKills.Last
	at, ok := ReportedTime(last.At)
	if !ok {
		return nil
	}
	kill := &SandboxOOMKill{
		At:         at,
		Count:      document.OOMKills.Count,
		Command:    last.Command,
		PID:        last.PID,
		TerminalID: last.TerminalID,
	}
	if last.Limit == SandboxOOMKillLimitBox || last.Limit == SandboxOOMKillLimitHost {
		kill.Limit, kill.LimitBytes = last.Limit, last.LimitBytes
	}
	return kill
}

// LastOOMKill is the last out-of-memory kill the sandbox's agent reported. The
// size of the box's own limit is the agent's when it gave one (a machine's
// memory, or the cap it set on the box's workload, ADR 26-12-12-200 §5), and
// otherwise the size the box was made with, which a container's agent does
// not know.
func (s *Sandbox) LastOOMKill() *SandboxOOMKill {
	if s.AgentFacts == nil || s.AgentFacts.OOMKill == nil {
		return nil
	}
	kill := *s.AgentFacts.OOMKill
	if kill.Limit == SandboxOOMKillLimitBox && kill.LimitBytes == 0 {
		kill.LimitBytes = s.MemoryBytes
	}
	return &kill
}
