package model

import (
	"strings"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
)

// ListedName is what the sandbox is called, without what its program is
// doing (sandboxmeta.Name): the name in its meta when one is set (ADR
// 26-10-12-026 §3), else the window title its primary terminal last set, else
// its handle (Name), else its ID, a name or title spelled as an ID passed over
// (sandboxmeta.IsIDReference). It is the API's Sandbox.name (ADR
// 26-11-19-075 §2) and a sandbox event's name (ADR 26-12-01-572 §1), so the
// event and the listing cannot call the same box two things. A given name is what a
// person or the agent chose to call the box, which outranks what the harness
// happened to write.
func (s *Sandbox) ListedName() string {
	return sandboxmeta.Name(s.GivenName(), s.terminalTitle(), s.handleOrID())
}

// DisplayName is the API's displayName: ListedName followed by Activity
// while there is one, as "name: msg" (sandboxmeta.Title; ADR 26-10-31-618).
// It is kept in the API for readers of that joined form (ADR 26-11-19-075
// §5). No discobox CLI reads it: one from before the name and the activity
// were separate fields decodes strictly and refuses those two first.
func (s *Sandbox) DisplayName(report SandboxAgentReport) string {
	return sandboxmeta.Title(s.GivenName(), s.terminalTitle(), s.handleOrID(), s.runningMsg(report))
}

// Activity is what the sandbox's program is doing now: the msg its primary
// terminal's program last reported over OSC 7501, made displayable
// (sandboxmeta.Activity; ADR 26-11-19-075 §3). It is empty unless the sandbox
// is running and its program has one, and it is served beside ListedName,
// never in it, so the name holds still while the program works.
func (s *Sandbox) Activity(report SandboxAgentReport) string {
	return sandboxmeta.Activity(s.runningMsg(report))
}

// runningMsg is the msg the primary terminal's program last reported, while
// the sandbox runs. A stopped sandbox keeps the last status its agent posted, and nothing is doing what that msg says in a box that is off.
func (s *Sandbox) runningMsg(report SandboxAgentReport) string {
	if s.RuntimeState != SandboxRuntimeStateRunning {
		return ""
	}
	return report.Activity()
}

// GivenName is the name the sandbox's meta holds, as the row last recorded
// it: empty when nobody has named the sandbox.
func (s *Sandbox) GivenName() string {
	if s.MetaName == nil {
		return ""
	}
	return strings.TrimSpace(*s.MetaName)
}

// Named reports whether the sandbox has a name ListedName shows: a given name
// not spelled as an ID (sandboxmeta.IsIDReference). Only a sandbox without one
// keeps its primary terminal's window title (SandboxAgentFactsOf), so a name
// recorded as an ID, which is never shown, leaves it the title to be listed by.
func (s *Sandbox) Named() bool {
	name := s.GivenName()
	return name != "" && !sandboxmeta.IsIDReference(name)
}

// handleOrID is what a sandbox with neither a given name nor a window title is
// called: its handle, else its ID.
func (s *Sandbox) handleOrID() string {
	if handle := strings.TrimSpace(s.Name); handle != "" {
		return handle
	}
	return s.ID
}

// terminalTitle is the window title the sandbox's primary terminal last set,
// kept on the row while the sandbox has no name that is shown (Named).
func (s *Sandbox) terminalTitle() string {
	if s.AgentFacts == nil {
		return ""
	}
	return s.AgentFacts.Title
}
