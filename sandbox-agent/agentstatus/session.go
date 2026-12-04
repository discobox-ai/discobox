package agentstatus

import (
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

// ComputeSessionStatus reports one SessionStatus per terminal session.
//
// all is the manager's whole listing, and not all of it is a session: it
// filters to terminal-mode execs (every terminal carries a harnessId — shell
// is a harness too, ADR 0032). One-shot commands are not sessions and never
// appear; a terminal that has ended still does, with its exited or failed
// exec status, for as long as its record exists — deletion is what removes it.
// A terminal revives in place under its own exec id (ADR 0038), so the list
// holds one entry per terminal identity, showing its current run's status; an
// ended entry means "not running, revivable by attach", not a dead sibling.
//
// What a session is *doing* — working, idle, blocked on a person — is what
// its program says over OSC 7501 (ADR 26-10-16-424 §3). It is never derived
// from hooks or screens: deriving it once meant reading each terminal's
// recorded harness hooks into a state machine per harness, and a program that
// knows what it is doing does not need this package to guess. A session whose
// program reports nothing carries no status.
//
// The one thing joined to it is the box's own word on why it stopped: the
// primary session of a box whose tags (read from its meta file, the box given
// its waiting tag at taggedAt) say it is waiting, and whose program has ended
// its turn, is blocked on what the tag names (sandboxmeta.AgentStatus, ADR
// 26-12-04-064).
// This is the one place that join is made for what the box reports; every
// reader downstream takes it as posted.
func ComputeSessionStatus(all []execs.Exec, tags map[string]string, taggedAt time.Time) []SessionStatus {
	var out []SessionStatus
	for _, exec := range all {
		if terminal.HarnessID(exec) == "" {
			continue
		}
		session := sessionStatusForExec(exec)
		if session.Primary && session.ProgramStatus != nil {
			status := sandboxmeta.AgentStatus(*session.ProgramStatus, tags, taggedAt)
			session.ProgramStatus = &status
		}
		out = append(out, session)
	}
	return out
}

func sessionStatusForExec(exec execs.Exec) SessionStatus {
	return SessionStatus{
		TerminalID:     exec.ID,
		HarnessID:      terminal.HarnessID(exec),
		Primary:        terminal.IsPrimary(exec),
		Title:          exec.Title,
		LastAccessedAt: exec.LastAccessedAt,
		AttacherCount:  exec.AttacherCount,
		ExecStatus:     string(exec.Status),
		StartedAt:      exec.StartedAt,
		ProgramStatus:  exec.ProgramStatus,
	}
}
