package model

import "time"

// Outcomes a pool reports a power operation with (ADR 26-12-12-853 §5): one in
// flight, or one whose outcome it lost sight of. A succeeded or failed
// operation leaves no record. The set is closed: a new value is accepted by
// the server one release before pool agents send it.
const (
	PowerOperationRunning = "running"
	PowerOperationStalled = "stalled"
)

// SandboxPowerOperation is the power operation a sandbox's pool reports in
// flight on it, or stalled (ADR 26-12-12-853 §5): a create, start, restart,
// ensure-running, resume or stop. It is the pool agent's own record, not an
// observation of the machine, and it changes no state: a stall's message is
// shown (Sandbox.RuntimeMessage), and settles nothing.
//
// Kind and Step are the pool's words. The server stores and shows them, and
// never branches on them, so a new step or kind needs no staging.
type SandboxPowerOperation struct {
	Kind string `json:"kind"`
	Step string `json:"step,omitempty"`
	// BeganAt is when the operation began, and LastMovedAt when its signals
	// last moved, both on the pool's clock.
	BeganAt     time.Time `json:"beganAt"`
	LastMovedAt time.Time `json:"lastMovedAt"`
	Outcome     string    `json:"outcome"`
	// Message is why the pool stopped waiting on the step, set only for a
	// stalled outcome.
	Message string `json:"message,omitempty"`
}

// SandboxEventPowerOperation is what a sandbox event reports of its power
// operation: its kind, outcome and message only, so a change of step or of the
// time its signals last moved makes no event (ADR 26-12-12-853 §5).
type SandboxEventPowerOperation struct {
	Kind    string `json:"kind"`
	Outcome string `json:"outcome" enum:"running,stalled"`
	Message string `json:"message,omitempty"`
}

// pastArchiveIntent is a sandbox no pool reports on any more: archived, or
// asked to be, or deleted (store/REVIEW.md).
func (s *Sandbox) pastArchiveIntent() bool {
	return s.DesiredState == DesiredStateArchived || s.State == SandboxStateArchived || s.State == SandboxStateDeleted
}

// CurrentPowerOperation is the power operation the sandbox's pool reports, or
// nil past the archive intent, from which on no pool reports on it.
func (s *Sandbox) CurrentPowerOperation() *SandboxPowerOperation {
	if s.PowerOperation == nil || s.pastArchiveIntent() {
		return nil
	}
	return s.PowerOperation
}

// stalledPowerOperationMessage is the message of a power operation the pool
// reports stalled, or nil.
func (s *Sandbox) stalledPowerOperationMessage() *string {
	operation := s.CurrentPowerOperation()
	if operation == nil || operation.Outcome != PowerOperationStalled || operation.Message == "" {
		return nil
	}
	message := operation.Message
	return &message
}
