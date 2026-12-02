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
// its handle (Name), else its ID. A sandbox event names the box by it (ADR
// 26-12-01-572 §1), and DisplayName is it followed by the msg, so the event
// and the listing cannot call the same box two things. A given name is what a
// person or the agent chose to call the box, which outranks what the harness
// happened to write.
func (s *Sandbox) ListedName() string {
	title, _ := s.primaryTerminalTitleAndMsg()
	return sandboxmeta.Name(s.GivenName(), title, s.handleOrID())
}

// DisplayName is the name a listing shows for the sandbox: its ListedName,
// followed, while the sandbox is running and its program has one, by the msg
// that program last reported over OSC 7501, as "name: msg" (sandboxmeta.Title;
// ADR 26-10-31-618). The name says what the box is or is about, and the msg
// what it is doing now.
//
// It is computed on the server, next to the display state it sits beside on
// the wire, so every client names a sandbox the same way rather than each
// rediscovering the rule.
func (s *Sandbox) DisplayName() string {
	title, msg := s.primaryTerminalTitleAndMsg()
	if s.RuntimeState != SandboxRuntimeStateRunning {
		// A stopped sandbox's row keeps the last status its agent posted,
		// and nothing is doing what that msg says in a box that is off.
		msg = ""
	}
	return sandboxmeta.Title(s.GivenName(), title, s.handleOrID(), msg)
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
