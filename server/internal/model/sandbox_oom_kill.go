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
// agent last reported it (ADR 26-12-01-242 §3). It is the server's reading of
// the agent's status, never stored on its own: a new boot's first status,
// which has none, clears it.
type SandboxOOMKill struct {
	At         time.Time `json:"at"`
	Count      int64     `json:"count"`
	Command    string    `json:"command,omitempty"`
	PID        int64     `json:"pid,omitempty"`
	TerminalID string    `json:"terminalId,omitempty"`
	Limit      string    `json:"limit,omitempty" enum:"box,host"`
	LimitBytes int64     `json:"limitBytes,omitempty"`
}

// LastOOMKill reads the last out-of-memory kill from the sandbox's agent
// status. The size of the box's own limit is the agent's when it gave one (a
// machine's memory, or the cap it set on the box's workload, ADR 26-12-12-200
// §5), and otherwise the size the box was made with, which a container's
// agent does not know. Nil when the agent reported none, as an agent that
// predates the report does.
func (s *Sandbox) LastOOMKill() *SandboxOOMKill {
	if len(s.AgentStatus) == 0 {
		return nil
	}
	var status struct {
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
	if json.Unmarshal(s.AgentStatus, &status) != nil || status.OOMKills == nil || status.OOMKills.Last == nil || status.OOMKills.Count <= 0 {
		return nil
	}
	last := status.OOMKills.Last
	kill := &SandboxOOMKill{
		At:         last.At.UTC(),
		Count:      status.OOMKills.Count,
		Command:    last.Command,
		PID:        last.PID,
		TerminalID: last.TerminalID,
	}
	switch last.Limit {
	case SandboxOOMKillLimitBox:
		// A container's own limit is the size the box was made with, which
		// its agent does not know and so does not give; a machine's memory
		// and the workload's cap are the agent's to say.
		kill.Limit = SandboxOOMKillLimitBox
		kill.LimitBytes = last.LimitBytes
		if kill.LimitBytes == 0 {
			kill.LimitBytes = s.MemoryBytes
		}
	case SandboxOOMKillLimitHost:
		kill.Limit = SandboxOOMKillLimitHost
		kill.LimitBytes = last.LimitBytes
	}
	return kill
}
