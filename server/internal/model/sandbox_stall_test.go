package model

import "testing"

// The stall the reconciler recorded is shown only while the row itself says
// it is current, whoever wrote the row since: its own generation, no failure
// settled, and the generation unconverged or a rebuild of a box that does not
// run. A teardown error comes before it, and a stalled power operation the
// pool reports after every other message (ADR 26-12-12-853 §§4–5).
func TestRuntimeMessageServesAStallOnlyWhileTheRowSaysItIsCurrent(t *testing.T) {
	stall, teardown, failure := "create stalled", "teardown not answered", "create failed"
	sandbox := func(generation, observed int64, runtime string) *Sandbox {
		sb := &Sandbox{ResourceLifecycle: ResourceLifecycle{DesiredState: DesiredStatePresent, State: SandboxStateReady, Generation: generation, ObservedGeneration: observed}}
		sb.RuntimeState = runtime
		sb.StallGeneration, sb.StallError = generation, &stall
		return sb
	}
	message := func(sb *Sandbox) string {
		if got := sb.RuntimeMessage(); got != nil {
			return *got
		}
		return ""
	}

	if got := message(sandbox(2, 1, SandboxRuntimeStateRunning)); got != stall {
		t.Fatalf("an unconverged create's stall: %q", got)
	}
	if got := message(sandbox(2, 2, SandboxRuntimeStateStopped)); got != stall {
		t.Fatalf("a rebuild's stall on a box that does not run: %q", got)
	}
	if got := message(sandbox(2, 2, SandboxRuntimeStateRunning)); got != "" {
		t.Fatalf("a converged, running box served the stall %q", got)
	}
	older := sandbox(2, 1, SandboxRuntimeStateStopped)
	older.StallGeneration = 1
	if got := message(older); got != "" {
		t.Fatalf("an earlier generation's stall was served: %q", got)
	}
	settled := sandbox(2, 2, SandboxRuntimeStateStopped)
	settled.ErrorMessage = &failure
	if got := message(settled); got != failure {
		t.Fatalf("a settled failure's row served %q", got)
	}
	tearingDown := sandbox(2, 1, SandboxRuntimeStateStopped)
	tearingDown.TeardownErrorGeneration, tearingDown.TeardownError = 2, &teardown
	if got := message(tearingDown); got != teardown {
		t.Fatalf("with a teardown error: %q, want it first", got)
	}

	reported := sandbox(2, 2, SandboxRuntimeStateRunning)
	reported.PowerOperation = &SandboxPowerOperation{Kind: "start", Outcome: PowerOperationStalled, Message: "apply wrote nothing"}
	if got := message(reported); got != "apply wrote nothing" {
		t.Fatalf("a stalled power operation's message: %q", got)
	}
	reported.ErrorMessage = &failure
	if got := message(reported); got != failure {
		t.Fatalf("a stalled power operation came before a failure: %q", got)
	}
	running := sandbox(2, 2, SandboxRuntimeStateRunning)
	running.PowerOperation = &SandboxPowerOperation{Kind: "start", Outcome: PowerOperationRunning}
	if got := message(running); got != "" {
		t.Fatalf("an operation in flight served %q", got)
	}
}
