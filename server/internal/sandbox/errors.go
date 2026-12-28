// Package sandbox defines the runtime provider boundary for managed sandboxes.
package sandbox

import (
	"errors"
	"fmt"
)

var (
	// ErrStartNotAuthorized means execution rejected a stale or unverifiable explicit start.
	ErrStartNotAuthorized = errors.New("explicit start is no longer authorized")
	// ErrNotFound indicates the runtime sandbox does not exist.
	ErrNotFound = errors.New("sandbox not found")

	// ErrAlreadyExists indicates a runtime sandbox already exists.
	ErrAlreadyExists = errors.New("sandbox already exists")

	// ErrArchived indicates the sandbox exists as retained data with no
	// runtime, and will not get one until it is unarchived (ADR 0022 §5).
	//
	// It is distinct from ErrAlreadyExists even though the pool agent reports
	// both as 409: a create that answers "already exists" has succeeded as far
	// as the caller is concerned, while one that answers "archived" has done
	// nothing and will keep doing nothing. Collapsing the two let a refused
	// create settle as a converged, healthy sandbox with no container.
	ErrArchived = errors.New("sandbox is archived; unarchive it to use it")

	// ErrNoContainer indicates the pool holds the sandbox's data and has no
	// container for it: one being rebuilt, or one whose container was lost and
	// that nothing is rebuilding. It is distinct from ErrNotFound because the
	// sandbox is not missing, and from ErrAlreadyExists although the pool agent
	// reports it as 409 too: nothing is running, and repair is what gives the
	// sandbox a container again.
	ErrNoContainer = errors.New("sandbox has no container on its pool: it is being rebuilt, or it needs repair")

	// ErrPowerDownRefused indicates a power-down the sandbox did not confirm,
	// or one for a sandbox that was not running to confirm it
	// (ADR 26-10-16-337 §5). Nothing changed: it is the instruction having
	// nothing to do, not a failure.
	ErrPowerDownRefused = errors.New("the sandbox does not confirm the power-down")

	// ErrNotRunning indicates the runtime sandbox is not running.
	ErrNotRunning = errors.New("sandbox not running")
	// ErrHarnessChangeRefused is the pool refusing a stopped-only harness change.
	ErrHarnessChangeRefused = errors.New("harness change refused")

	// ErrAlreadyRunning indicates the runtime sandbox is already running.
	ErrAlreadyRunning = errors.New("sandbox already running")

	// ErrPoolNotReachable indicates the pool hosting a sandbox is not taking
	// traffic yet: its host is being replaced or restarted, or its agent has not
	// passed its healthcheck. It is a condition, not an answer. The pool agent
	// comes up and reports ready on its own, so a caller that can wait (the
	// attach wait, ADR 0039) waits it out, and the wrapping error carries the
	// reason for when the wait runs out.
	ErrPoolNotReachable       = errors.New("pool agent is not reachable")
	ErrPoolProtocolTransition = errors.New("pool agent create protocol is transitioning")

	// ErrPoolOperationStalled is the pool answering that it lost sight of a
	// power operation and does not know how it ended: a step whose bound ran
	// out, a provider or guest that did not answer, a stop it could not
	// confirm (ADR 26-12-12-853 §§1, 3). The pool answered, so it does not
	// wrap ErrPoolNotReachable, and nothing that waits for a pool to come
	// back runs on it. It is not a failure either: the box may come up, or
	// go down, after all. A create or teardown records it and is retried
	// (SandboxReconciler), and settles failed only once it has stalled for
	// as long as the pool's ceiling. The wrapping error carries the pool's
	// own account of where it was lost.
	ErrPoolOperationStalled = errors.New("the pool lost sight of the operation, and does not know how it ended")

	// ErrPoolOperationRunning is the pool answering that it accepted a start,
	// restart or ensure-running and is going on with it, though the call's wait
	// ran out (ADR 26-12-12-825 §3). The pool answered, so it does not wrap
	// ErrPoolNotReachable, and nothing that waits for a pool to come online
	// runs on it. A retry of a start or an ensure-running joins the operation or
	// reads its outcome; a restart is not sent again.
	ErrPoolOperationRunning = errors.New("the pool is going on with the operation")

	// ErrPoolBehindOperation is the pool answering that a stop, archive or
	// removal waited behind an operation it accepted until its budget ran out,
	// and did nothing (ADR 26-12-12-825 §3). It wraps ErrPoolNotReachable:
	// every caller but an explicit stop reads it as not answered, as it reads a
	// call that ran out of budget on the lock, and retries.
	ErrPoolBehindOperation = fmt.Errorf("the pool's agent is running an operation on the sandbox: %w", ErrPoolNotReachable)

	// ErrPoolHostUnresponsive marks an ErrPoolNotReachable whose provider
	// answered: it reports the pool's host up, and the host does not answer
	// (a machine its driver calls running whose guest cannot be reached).
	// Every wait reads it as ErrPoolNotReachable; only the pool reconciler
	// tells it apart, repairing a pool whose agent stays silent past its
	// bound, which a provider that does not answer never is (ADR
	// 26-12-01-798 §§1–2).
	ErrPoolHostUnresponsive = errors.New("the pool's host is up but does not answer")

	// ErrPoolHostFilesystem marks a failure to place a pool box's own tree
	// into it on a filesystem that refuses the write, read-only or failing
	// with I/O errors: the host's failure, not its bundles'. A pool whose
	// in-place apply keeps failing so is repaired, as one whose agent
	// reports its host failed is (ADR 26-12-08-241 §§3–4).
	ErrPoolHostFilesystem = errors.New("the pool's host refuses writes to its box")

	// ErrPoolEdgeRefused is a call to a pool's agent that an edge in front
	// of it (a driver whose URLs answer only a credential) refused, the
	// server's credential with it, before the agent saw it. Like an agent
	// that was not there, it is waited out: the server asks for a new
	// credential, and a call made again carries it.
	ErrPoolEdgeRefused = errors.New("the pool's edge refused the server's credential")

	// ErrProviderNotReachable is a provider's service or daemon not answering
	// when the provider is built or checked (a Docker daemon that is down). A
	// provider check reads it as unreachable, as it does ErrPoolNotReachable
	// (ADR 26-11-15-089 §3). Unlike that, nothing waits on it: a provider
	// that cannot be built is an error to everything that resolves it, at
	// once.
	ErrProviderNotReachable = errors.New("provider is not reachable")

	// ErrImageUnavailable indicates the pool cannot obtain the image a sandbox
	// is pinned to: the pinned image is not on the pool and its reference no
	// longer names it, or no registry will hand the pool that reference. It is
	// an answer about the pin, not a failed attempt, so retrying does not help
	// and an upgrade that re-pins the sandbox does. See ImageUnavailableError.
	ErrImageUnavailable = errors.New("sandbox image is not available")

	// ErrRootLost indicates the pool refused or failed a start because the
	// sandbox's machine boots without the service its create set up on its
	// disk to run its init: its provider may have lost the disk, or something
	// in the box removed the service. A repair starts the same disk, so
	// nothing that reports it adds the advice to run one. See RootLostError.
	ErrRootLost = errors.New("the sandbox machine's root has no service to run its init")

	// ErrPoolAgentUnsupported indicates the pool's agent does not have the
	// operation asked of it, or a field of it: it answered with a route-level
	// 404, or its generated decoder's 400 naming an unexpected field, rather
	// than one of its own errors, which is what an agent that predates the
	// operation or the field does. The pool is moved onto the current agent
	// when it is reconciled, so it is a condition of an upgrade in progress,
	// not an answer about the request.
	ErrPoolAgentUnsupported = errors.New("the pool agent does not support this operation")

	// ErrSnapshotPending indicates the pool did not make the sandbox because
	// its own egress restricts it and the snapshot of its plan, which holds
	// the features it must not provision under that restriction, is not
	// built yet. It is a wait, not a failure: nothing was changed, and the
	// create is asked again until the pool has the snapshot or says the
	// sandbox starts from the base after all. See SnapshotPendingError.
	ErrSnapshotPending = errors.New("the sandbox is waiting for its pool to build its snapshot")

	// ErrNoSandboxCapacity indicates no provider capacity is available for sandbox placement.
	ErrNoSandboxCapacity = errors.New("no sandbox capacity")

	// ErrProviderResourcesUnsupported indicates the provider does not support
	// provider resource inspection or updates.
	ErrProviderResourcesUnsupported = errors.New("provider resources not supported")

	// ErrProjectInspectionUnsupported indicates the provider does not support
	// project inspection shell access.
	ErrProjectInspectionUnsupported = errors.New("project inspection not supported by provider")

	// ErrProjectCacheUnsupported indicates the provider does not support project
	// cache clearing.
	ErrProjectCacheUnsupported = errors.New("project cache clearing not supported by provider")

	// ErrPoolLogsUnsupported indicates the backend hosting a pool keeps no log
	// of its own that the driver can read. It is a runtime condition, not a
	// missing implementation: the same driver answers on one host and declines
	// on another, so the wrapping error carries the reason.
	ErrPoolLogsUnsupported = errors.New("pool host logs are not available from this backend")

	// ErrGuestImageBuildUnsupported indicates the backend hosting a pool boots
	// no guest image of its own, so there is nothing for it to build. Like
	// ErrPoolLogsUnsupported it is a settled answer about this backend rather
	// than an unfinished implementation, and it is the answer for every backend
	// whose pool host is a machine somebody else provisioned.
	ErrGuestImageBuildUnsupported = errors.New("this backend boots no guest image of its own to build")

	// ErrPoolConsoleUnsupported indicates the backend hosting a pool has no
	// administrative console to open on it. Like ErrPoolLogsUnsupported it is a
	// settled answer about the backend: a pool agent running natively on the
	// user's own machine (a vm pool on vz) has no separate host for a root
	// shell to be on.
	ErrPoolConsoleUnsupported = errors.New("this backend has no pool host console to open")

	// ErrPoolConsoleNoAgent is an interactive console asked of a pool host
	// that has no discobox agent to make its terminal (ADR 26-12-11-469 §4):
	// the provisioning that places it never ran, or never finished. A command
	// run without a terminal does not need the agent, and still runs there;
	// one run on a terminal (-t) is refused as a shell is.
	ErrPoolConsoleNoAgent = errors.New("the interactive console needs the discobox agent on the pool's host, and it is not there (the pool was never provisioned, or its provisioning did not finish); a command run without a terminal (no -t) still runs without it")

	// ErrPoolConsoleAgentTooOld is an interactive console asked of a pool host
	// whose agent predates the console's terminal helper.
	ErrPoolConsoleAgentTooOld = errors.New("the discobox agent on the pool's host is older than this server and has no interactive console until the pool takes this server's agent; a command run without a terminal (no -t) still runs meanwhile")

	// ErrDriverKeyRefused is a pool asking for its provider's key in the
	// place of a sentinel when it is not given it (ADR 26-11-11-080 §9):
	// its host holds no sentinel for the key, not that one, or the driver
	// never sends its key to the host named. It is a settled answer, which a
	// pool's proxy leaves the sentinel in place on.
	ErrDriverKeyRefused = errors.New("this pool is not given its provider's key there")
)

// PoolFailure reports a failed pool startup or an expired readiness wait.
// It carries the pool's concrete error so
// the cause (a missing image, an unreachable daemon) reaches the sandbox
// instead of a bare capacity error. It unwraps to ErrNoSandboxCapacity:
// callers classifying capacity exhaustion still match.
type PoolFailure struct {
	PoolID  string
	Message string
}

func (e *PoolFailure) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("pool %s failed", e.PoolID)
	}
	return fmt.Sprintf("pool %s failed: %s", e.PoolID, e.Message)
}

func (e *PoolFailure) Unwrap() error { return ErrNoSandboxCapacity }

// PoolComingBack is a create whose wait on its pool ran out while the pool, one
// that has served before, was away: its agent being handed over, its box
// re-applied, the server that drives it restarted. Its intent is durable and
// the pool still holds its runtime, so the caller retries the create rather
// than settling it failed, for as long as it is willing to wait (#2281). Err
// is the wait's own account, which the create settles with once that is
// over; the error reads as it does.
type PoolComingBack struct {
	PoolID string
	Err    error
}

func (e *PoolComingBack) Error() string { return e.Err.Error() }
func (e *PoolComingBack) Unwrap() error { return e.Err }

// PoolUnschedulable is a pool whose agent, ready, takes no new sandboxes for
// the health conditions it reports (ADR 26-11-26-003 §4): a nearly full disk,
// or a host that cannot write. Placement answers it at once with their
// messages: no wait frees a disk, and a host's repair outlasts the wait. It
// unwraps to ErrNoSandboxCapacity, as PoolFailure does.
type PoolUnschedulable struct {
	PoolID string
	Reason string
}

func (e *PoolUnschedulable) Error() string {
	return fmt.Sprintf("pool %s takes no new sandboxes: %s", e.PoolID, e.Reason)
}

func (e *PoolUnschedulable) Unwrap() error { return ErrNoSandboxCapacity }

// ImageUnavailableError is ErrImageUnavailable with the pool agent's account of
// which image and why, which is what a person reading the failure needs. It
// matches ErrImageUnavailable, so callers classify it without the message.
type ImageUnavailableError struct {
	Message string
}

func (e *ImageUnavailableError) Error() string {
	if e.Message == "" {
		return ErrImageUnavailable.Error()
	}
	return e.Message
}

func (e *ImageUnavailableError) Is(target error) bool { return target == ErrImageUnavailable }

// RootLostError is ErrRootLost with the pool agent's account of it, which is
// what a person reads. It matches ErrRootLost, so callers classify it without
// the message.
type RootLostError struct {
	Message string
}

func (e *RootLostError) Error() string {
	if e.Message == "" {
		return ErrRootLost.Error()
	}
	return e.Message
}

func (e *RootLostError) Is(target error) bool { return target == ErrRootLost }

// SnapshotPendingError is ErrSnapshotPending with why the pool waits, which is
// what a person watching the sandbox start reads.
type SnapshotPendingError struct {
	Reason string
}

func (e *SnapshotPendingError) Error() string {
	if e.Reason == "" {
		return ErrSnapshotPending.Error()
	}
	return ErrSnapshotPending.Error() + ": " + e.Reason
}

func (e *SnapshotPendingError) Is(target error) bool { return target == ErrSnapshotPending }

// ErrPoolConfigApply is a retryable configuration failure that must not replace a running pool.
var ErrPoolConfigApply = errors.New("pool configuration apply failed")

// ErrPoolSlotDraining is a pool's box that moved nothing because a slot of
// its agent and proxy still drains from the last handover (poolunits): no
// failure, and nothing to repair. The pool serves as it was, and a reconcile
// once that slot has exited moves it.
var ErrPoolSlotDraining = errors.New("the pool's last handover still drains")

// ErrPoolTakeOverStalled is a pool's box whose last handover's new agent has
// not said it took over (poolunits): the old slot keeps serving what it held
// until it drains, and new connections may find no agent. Nothing restores
// that on its own, so it is the pool's failure, reported, though nothing in
// the box is replaced over it.
var ErrPoolTakeOverStalled = errors.New("the pool's new agent never took over")
