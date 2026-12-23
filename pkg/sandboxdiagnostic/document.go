// Package sandboxdiagnostic is the diagnostic snapshot a pool agent takes when
// a power operation on a sandbox fails or stalls (ADR 26-12-12-243): its
// document, the size of each section, its ID, and the problem types the
// server refuses one with. The pool agent writes the document and the server
// stores it; `SandboxDiagnostic` in server.yaml is the same shape on the wire.
package sandboxdiagnostic

import "time"

// Outcomes a snapshot is taken of (ADR 26-12-12-853 §1).
const (
	OutcomeFailed  = "failed"
	OutcomeStalled = "stalled"
)

// The windows that bound a step (ADR 26-12-12-853 §2).
const (
	WindowSilence = "silence"
	WindowFixed   = "fixed"
)

// Problem types of the server's final refusals of a snapshot. The pool drops
// a snapshot refused with one, and asks again after any other answer.
const (
	// ErrorTypeNotHosted refuses a snapshot of a sandbox the pool does not
	// host: it was deleted, or moved to another pool.
	ErrorTypeNotHosted = "https://discobox.ai/errors/sandbox-diagnostic-not-hosted"
	// ErrorTypeInvalid refuses one whose fields do not name a snapshot.
	ErrorTypeInvalid = "https://discobox.ai/errors/sandbox-diagnostic-invalid"
	// ErrorTypeTooLarge refuses one over MaxDocumentBytes.
	ErrorTypeTooLarge = "https://discobox.ai/errors/sandbox-diagnostic-too-large"
)

// Document is one snapshot. Every section but Operation is optional.
type Document struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandboxId"`
	At        time.Time `json:"at"`
	// First marks the first snapshot of a run of failures and stalls.
	First bool `json:"first"`
	// ServerVersion is the server's to set, on receipt.
	ServerVersion string    `json:"serverVersion,omitempty"`
	Operation     Operation `json:"operation"`
	Steps         *Steps    `json:"steps,omitempty"`
	Pool          *Pool     `json:"pool,omitempty"`
	Provider      *Provider `json:"provider,omitempty"`
	Guest         *Guest    `json:"guest,omitempty"`
}

// Status is what every section says of its own capture.
type Status struct {
	// Error is why the section, or part of it, could not be captured.
	Error string `json:"error,omitempty"`
	// Truncated is whether text was dropped to keep the section in its size.
	Truncated bool `json:"truncated,omitempty"`
}

// Operation is the power operation that failed or stalled.
type Operation struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Trigger     string    `json:"trigger,omitempty"`
	Began       time.Time `json:"began"`
	Ended       time.Time `json:"ended"`
	Outcome     string    `json:"outcome"`
	Step        string    `json:"step,omitempty"`
	Message     string    `json:"message,omitempty"`
	ProblemType string    `json:"problemType,omitempty"`
	Status
}

// Steps are the steps the operation went through.
type Steps struct {
	Steps []Step `json:"steps,omitempty"`
	Status
}

// Step is one step of an operation. Ended is nil for the one it was on.
type Step struct {
	Name           string     `json:"name"`
	Began          time.Time  `json:"began"`
	Ended          *time.Time `json:"ended,omitempty"`
	Window         string     `json:"window,omitempty"`
	WindowSeconds  int64      `json:"windowSeconds,omitempty"`
	CeilingSeconds int64      `json:"ceilingSeconds,omitempty"`
	Signals        []Signal   `json:"signals,omitempty"`
}

// Signal is a progress signal a step was watched by.
type Signal struct {
	Name    string     `json:"name"`
	Value   string     `json:"value,omitempty"`
	MovedAt *time.Time `json:"movedAt,omitempty"`
}

// Pool is what the pool knew of the sandbox when the operation ended.
type Pool struct {
	PowerLock           *PowerLock      `json:"powerLock,omitempty"`
	AbandonedCalls      []AbandonedCall `json:"abandonedCalls,omitempty"`
	GuestRepairNeeded   *bool           `json:"guestRepairNeeded,omitempty"`
	RootLost            *bool           `json:"rootLost,omitempty"`
	Started             *bool           `json:"started,omitempty"`
	StartedReason       string          `json:"startedReason,omitempty"`
	Frozen              *bool           `json:"frozen,omitempty"`
	Layer               string          `json:"layer,omitempty"`
	Pins                []string        `json:"pins,omitempty"`
	PoolAgentVersion    string          `json:"poolAgentVersion,omitempty"`
	SandboxAgentVersion string          `json:"sandboxAgentVersion,omitempty"`
	Status
}

// PowerLock is the sandbox's power lock when the operation ended.
type PowerLock struct {
	// Held is whether the operation held it while the snapshot was taken.
	Held        bool       `json:"held"`
	Holder      string     `json:"holder,omitempty"`
	OperationID string     `json:"operationId,omitempty"`
	Began       *time.Time `json:"began,omitempty"`
	Waiting     int64      `json:"waiting,omitempty"`
}

// AbandonedCall is a provider call the pool stopped waiting for
// (ADR 26-12-02-430).
type AbandonedCall struct {
	Operation string     `json:"operation"`
	Began     *time.Time `json:"began,omitempty"`
}

// Provider is the sandbox's provider's own view of it.
type Provider struct {
	ID         string     `json:"id,omitempty"`
	Name       string     `json:"name,omitempty"`
	State      string     `json:"status,omitempty"`
	ExitReason string     `json:"exitReason,omitempty"`
	ExitCode   *int64     `json:"exitCode,omitempty"`
	OOMKilled  *bool      `json:"oomKilled,omitempty"`
	Failure    string     `json:"failure,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	LogTail    string     `json:"logTail,omitempty"`
	Status
}

// Guest is what the sandbox's own system answered.
type Guest struct {
	SystemState string `json:"systemState,omitempty"`
	Jobs        string `json:"jobs,omitempty"`
	FailedUnits string `json:"failedUnits,omitempty"`
	Journal     string `json:"journal,omitempty"`
	Status
}
