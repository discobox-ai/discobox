package model

import (
	"encoding/json"
	"strings"

	"github.com/discobox-ai/discobox/pkg/programstatus"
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
	title, _ := s.primaryTerminalTitleAndMsg()
	return sandboxmeta.Name(s.GivenName(), title, s.handleOrID())
}

// DisplayName is the API's displayName: ListedName followed by Activity
// while there is one, as "name: msg" (sandboxmeta.Title; ADR 26-10-31-618).
// It is kept in the API for readers of that joined form (ADR 26-11-19-075
// §5). No discobox CLI reads it: one from before the name and the activity
// were separate fields decodes strictly and refuses those two first.
func (s *Sandbox) DisplayName() string {
	title, _ := s.primaryTerminalTitleAndMsg()
	return sandboxmeta.Title(s.GivenName(), title, s.handleOrID(), s.runningMsg())
}

// Activity is what the sandbox's program is doing now: the msg its primary
// terminal's program last reported over OSC 7501, made displayable
// (sandboxmeta.Activity; ADR 26-11-19-075 §3). It is empty unless the sandbox
// is running and its program has one, and it is served beside ListedName,
// never in it, so the name holds still while the program works.
func (s *Sandbox) Activity() string {
	return sandboxmeta.Activity(s.runningMsg())
}

// runningMsg is the msg the primary terminal's program last reported, while
// the sandbox runs. A stopped sandbox's row keeps the last status its agent
// posted, and nothing is doing what that msg says in a box that is off.
func (s *Sandbox) runningMsg() string {
	if s.RuntimeState != SandboxRuntimeStateRunning {
		return ""
	}
	_, msg := s.primaryTerminalTitleAndMsg()
	return msg
}

// GivenName is the name the sandbox's meta holds, as the row last recorded
// it: empty when nobody has named the sandbox.
func (s *Sandbox) GivenName() string {
	if s.MetaName == nil {
		return ""
	}
	return strings.TrimSpace(*s.MetaName)
}

// handleOrID is what a sandbox with neither a given name nor a window title is
// called: its handle, else its ID.
func (s *Sandbox) handleOrID() string {
	if handle := strings.TrimSpace(s.Name); handle != "" {
		return handle
	}
	return s.ID
}

// primaryTerminalTitleAndMsg is what the sandbox's primary terminal last said
// of itself (programstatus.PrimaryTitleAndMsg), as sandbox-agent reported it
// with the rest of its status (ADR 0030, ADR 26-10-16-424) — already on the
// sandbox row, so naming a sandbox wakes nothing.
func (s *Sandbox) primaryTerminalTitleAndMsg() (title, msg string) {
	if len(s.AgentStatus) == 0 {
		return "", ""
	}
	// Decoded through a local struct rather than the generated schema type:
	// the column is whatever sandbox-agent last wrote, and rows written by an
	// older or newer agent carry fields this server does not know. The
	// generated type forbids those (additionalProperties: false), so decoding
	// through it would fail the whole payload over a field nothing here reads
	// — and a stopped sandbox's row is never rewritten, so that loss would be
	// permanent.
	var status struct {
		Sessions json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal(s.AgentStatus, &status); err != nil {
		return "", ""
	}
	return programstatus.PrimaryTitleAndMsg(status.Sessions)
}
