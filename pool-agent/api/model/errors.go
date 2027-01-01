package model

// ErrorTypeSandboxArchived is the RFC 7807 `type` a pool agent sets on the 409
// it returns for an archived sandbox.
//
// A conflict is not one condition on this API: "the sandbox already exists" and
// "the sandbox is archived" are both 409, and they call for opposite responses
// -- the first means the caller's create already happened, the second means
// nothing will run until someone unarchives it. The status alone cannot tell
// them apart, and the human-readable detail is not a contract, so the type is
// what the control plane matches on (ADR 0022 §5).
const ErrorTypeSandboxArchived = "https://discobox.ai/errors/sandbox-archived"

// ErrorTypeSandboxImageUnavailable is the RFC 7807 `type` a pool agent sets on
// the 422 it returns when it cannot obtain the image a sandbox is pinned to: the
// pinned image is not on the pool and its reference no longer names it, or the
// registry has no image by that reference.
//
// The control plane records it as the reason a sandbox failed, which is what
// lets a client say so plainly and offer the upgrade that re-pins the sandbox to
// its harness's current image. Retrying does not help; new intent does. It is
// deliberately not a 409, which an older control plane reads as "already
// exists" and settles as a healthy sandbox.
const ErrorTypeSandboxImageUnavailable = "https://discobox.ai/errors/sandbox-image-unavailable"

// SandboxNotRunningHeader marks the 409 a pool agent answers a read of a
// sandbox that is not running with, and names the state it found: `stopped`,
// `suspended` (a frozen container, or a machine its provider paused), or
// `starting` for one whose boot outlasted the request.
//
// It is this API's `type` for the routes that have no problem document to
// put one in. The sandbox-directed routes are proxied onward, and what they
// refuse with is plain text, because it is relayed to a person — by git, by
// the CLI — as it stands. So the condition travels beside the text instead of
// in it. The control plane replaces the refusal of a list, a screen or the
// status with its own when it sees this header (ADR 26-12-31-025 §6).
const SandboxNotRunningHeader = "X-Discobox-Sandbox-Not-Running"

// PoolAgentHeader is on every response a pool agent's own listener writes,
// whatever its status. A response through an edge in front of the listener
// that lacks it was written by the edge: the control plane reads a 401
// without it as the edge refusing the credential it sent, and asks its
// driver for another (ADR 26-11-16-619 §2), where a 401 with it is the
// agent's own refusal, or a sandbox's proxied through it.
const PoolAgentHeader = "X-Discobox-Pool-Agent"

// ErrorTypeSandboxNoContainer is the RFC 7807 `type` a pool agent sets on the
// 409 it returns for a sandbox whose tree it holds and that has no container:
// one being rebuilt, or one whose container was lost and that needs repair.
//
// It is a third meaning of 409, and like archived it calls for a response that
// "already exists" does not: nothing is running, and repair is what gives the
// sandbox a container again.
const ErrorTypeSandboxNoContainer = "https://discobox.ai/errors/sandbox-no-container"

// ErrorTypeSandboxPowerDownRefused is the RFC 7807 `type` a pool agent sets on
// the 409 it returns for a power-down the sandbox did not confirm, or for a
// sandbox that was not running to confirm it (ADR 26-10-16-337 §5). Nothing was
// changed, and the control plane treats it as an instruction with nothing to
// do rather than as a failure.
const ErrorTypeSandboxPowerDownRefused = "https://discobox.ai/errors/sandbox-power-down-refused"

// ErrorTypeCallBudgetSpent is the RFC 7807 `type` a pool agent sets on the 503
// it returns for a call it stopped serving because the control plane's budget
// for it ran out (callbudget, ADR 26-12-05-248 §3). The agent ends it just
// before the server's own deadline, so the server reads it as that deadline:
// the pool did not answer the call in time, which each caller retries or
// reports as "try again shortly", never as the call failing.
const ErrorTypeCallBudgetSpent = "https://discobox.ai/errors/call-budget-spent"

// ErrorTypeSandboxNotRunning is the RFC 7807 `type` a pool agent sets on the
// 409 it returns for an instruction that needs the sandbox running and found it
// not: a suspend of a stopped sandbox (ADR 26-10-16-420 §3). Nothing was
// changed.
const ErrorTypeSandboxNotRunning = "https://discobox.ai/errors/sandbox-not-running"

// ErrorTypeHarnessChangeRefused identifies a stopped-only spec precondition failure.
const ErrorTypeHarnessChangeRefused = "https://discobox.ai/errors/harness-change-refused"

// ErrorTypeSandboxStartNotAuthorized identifies a fenced start refused at execution.
const ErrorTypeSandboxStartNotAuthorized = "https://discobox.ai/errors/sandbox-start-not-authorized"

// ErrorTypeSandboxSnapshotPending is the RFC 7807 `type` a pool agent sets on
// the 425 it returns for a create it did not make because the box's own
// egress restricts it and its plan's snapshot is not built yet. The detail
// says why it waits. Nothing was changed: the control plane does not settle a
// failure and asks the create again, on an interval, until the snapshot is
// published or the pool says the box starts from the base after all. It is
// deliberately not a 409, which an older control plane reads as "already
// exists" and settles as a healthy sandbox.
const ErrorTypeSandboxSnapshotPending = "https://discobox.ai/errors/sandbox-snapshot-pending"

// ErrorTypeOperationStalled is the RFC 7807 `type` a pool agent sets on the
// 503 it returns for a power operation whose outcome it does not know: a step
// whose bound ran out, a provider or guest that did not answer, a stop it
// could not confirm (ADR 26-12-12-853 §1). The pool answered, so it is not the
// pool unreachable. Nor is it a failure: the box may come up, or go down,
// after all. The control plane records it apart from a failure, settles
// nothing on it, and asks again.
const ErrorTypeOperationStalled = "https://discobox.ai/errors/operation-stalled"

// ErrorTypeOperationRunning is the RFC 7807 `type` a pool agent sets on the 503
// it returns for a start, restart or ensure-running whose call budget ran out
// after the agent accepted the operation (ADR 26-12-12-825 §3). The operation
// goes on on the pool: the control plane asks again, and the retry joins it or
// reads its outcome. It is not call-budget-spent, which is a call that gave up
// before it was accepted, and not a pool unreachable.
const ErrorTypeOperationRunning = "https://discobox.ai/errors/operation-running"

// ErrorTypeBehindOperation is the RFC 7807 `type` a pool agent sets on the 503
// it returns for a stop, archive or removal whose call budget ran out while an
// accepted operation held the sandbox's power lock (ADR 26-12-12-825 §3). The
// call did nothing. The detail names the operation.
const ErrorTypeBehindOperation = "https://discobox.ai/errors/behind-operation"

// ErrorTypeSandboxRootLost is the RFC 7807 `type` a pool agent sets on the 500
// it returns for a start refused, or failed, because the sandbox's machine
// boots without the service its create set up on its disk to run its init:
// its provider may have lost the disk, or something in the box removed the
// service (#2613). The detail says so. A repair starts the same disk, so the
// control plane adds no repair advice to it. It stays a 500, which an older
// control plane reads as any other failed start.
const ErrorTypeSandboxRootLost = "https://discobox.ai/errors/sandbox-root-lost"
