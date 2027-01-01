package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/discobox-ai/discobox/pkg/callbudget"
	"github.com/discobox-ai/discobox/pkg/sourcecache"

	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	"github.com/ogen-go/ogen/ogenerrors"
)

type Identity struct {
	ProjectID string
	PoolID    string
}

type sandboxService struct {
	identity Identity
	runtime  sandboxruntime.Runtime
	// metaEdited is Config.MetaEdited.
	metaEdited func(sandboxID string)
	audit      AuditReader
	// processes is Config.Processes.
	processes func(sandboxID string) (workerapimodel.SandboxProcesses, bool)
}

var _ workerapi.Handler = (*sandboxService)(nil)
var _ workerapi.SecurityHandler = (*sandboxService)(nil)

func newSandboxService(identity Identity, runtime sandboxruntime.Runtime, metaEdited func(sandboxID string), audit AuditReader, processes func(sandboxID string) (workerapimodel.SandboxProcesses, bool)) *sandboxService {
	return &sandboxService{identity: identity, runtime: runtime, metaEdited: metaEdited, audit: audit, processes: processes}
}

func (s *sandboxService) HandlePoolBearerAuth(ctx context.Context, operation workerapi.OperationName, _ workerapi.PoolBearerAuth) (context.Context, error) {
	claims, ok := SignedTokenClaimsFromContext(ctx)
	if !ok {
		return ctx, newStatusError(http.StatusUnauthorized, http.StatusText(http.StatusUnauthorized))
	}
	requiredScope := requiredPoolOperationScope(operation)
	if requiredScope != "" && !claims.HasScope(requiredScope) {
		return ctx, newStatusError(http.StatusForbidden, http.StatusText(http.StatusForbidden))
	}
	return ctx, nil
}

func (s *sandboxService) PoolListSandboxes(ctx context.Context, params workerapi.PoolListSandboxesParams) (*workerapimodel.PoolSandboxListResponse, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	sandboxes, err := s.runtime.ListSandboxes(ctx)
	if err != nil {
		return nil, mapRuntimeError(err)
	}
	out := make([]workerapimodel.PoolSandboxInstance, 0, len(sandboxes))
	for _, sb := range sandboxes {
		out = append(out, sandboxInstanceFromRuntime(sb, nil))
	}
	return &workerapimodel.PoolSandboxListResponse{Sandboxes: out}, nil
}

func (s *sandboxService) PoolCreateSandbox(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest, params workerapi.PoolCreateSandboxParams) (*workerapimodel.PoolSandboxInstance, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	converted, err := convert[workerapimodel.PoolSandboxCreateRequest](req)
	if err != nil {
		return nil, err
	}
	// The pool's destination rule holds the fetches the create's pull makes, so it
	// is loaded first: the create loads it only when it stages the sandbox, later.
	if err := s.runtime.FenceDestinations(ctx, &converted); err != nil {
		return nil, mapRuntimeError(err)
	}
	// The runtime owns a create once it accepts it (ADR 26-12-12-825 §1): it
	// pulls the sources beside the create from then on, so a create that
	// waits for its plan's snapshot, which the control plane asks again every
	// few seconds, pulls nothing, and one a server restart ends goes on. The
	// answer is the create's own, the instance with the deliveries.
	ctx = sandboxruntime.WithSourcePull(ctx, func(ctx context.Context) (map[string]sourcecache.Delivery, error) {
		return s.pullSources(ctx, &converted)
	})
	sb, err := s.runtime.CreateSandbox(ctx, &converted)
	err = sandboxruntime.PowerOutcome(err)
	var deliveries map[string]sourcecache.Delivery
	if sb != nil {
		deliveries = sb.SourceDeliveries
	}
	out, err := sandboxOutput(sb, err, &converted.Config)
	if out != nil {
		results := workerapi.PoolSandboxInstanceSourceDeliveries{}
		for slug, d := range deliveries {
			results[slug] = sourceDeliveryOutput(d)
		}
		out.SourceDeliveries = workerapi.NewOptPoolSandboxInstanceSourceDeliveries(results)
	}
	return out, err
}

func (s *sandboxService) PoolGetSandbox(ctx context.Context, params workerapi.PoolGetSandboxParams) (*workerapimodel.PoolSandboxInstance, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	sb, err := s.runtime.GetSandbox(ctx, params.SandboxId)
	return sandboxOutput(sb, err, nil)
}

func (s *sandboxService) PoolUpdateSandbox(ctx context.Context, req *workerapimodel.PoolSandboxUpdateRequest, params workerapi.PoolUpdateSandboxParams) (*workerapimodel.PoolSandboxInstance, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	converted, err := convert[workerapimodel.PoolSandboxUpdateRequest](req)
	if err != nil {
		return nil, err
	}
	sb, err := s.runtime.UpdateSandbox(ctx, params.SandboxId, &converted)
	return sandboxOutput(sb, err, nil)
}

// PoolArchiveSandbox and PoolDeleteSandbox both answer only when the work is
// done, unlike the power instructions below. Each is a destructive act on state
// only this agent can see, so acceptance would be a promise the control plane
// could not verify — and in the delete case the row it would verify against is
// the thing being removed (ADR 0022 §3).
func (s *sandboxService) PoolArchiveSandbox(ctx context.Context, params workerapi.PoolArchiveSandboxParams) error {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return err
	}
	if err := s.runtime.ArchiveSandbox(ctx, params.SandboxId); err != nil {
		return mapRuntimeError(sandboxruntime.PowerOutcome(err))
	}
	return nil
}

func (s *sandboxService) PoolDeleteSandbox(ctx context.Context, params workerapi.PoolDeleteSandboxParams) error {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return err
	}
	if err := s.runtime.DeleteSandbox(ctx, params.SandboxId); err != nil {
		return mapRuntimeError(sandboxruntime.PowerOutcome(err))
	}
	return nil
}

func (s *sandboxService) PoolSync(ctx context.Context, req *workerapimodel.PoolSyncRequest, params workerapi.PoolSyncParams) error {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return err
	}
	// The age is the control plane's own measure, so turning it into a time on
	// this clock leaves any skew between the two clocks out of it.
	var listedAt time.Time
	if age, ok := req.KnownPoolsAgeMs.Get(); ok {
		listedAt = time.Now().Add(-time.Duration(age) * time.Millisecond)
	}
	if err := s.runtime.SyncKnownPools(ctx, req.KnownPoolIds, listedAt); err != nil {
		return mapRuntimeError(err)
	}
	return nil
}

// PoolClearCache answers only once the caches are empty, like archive and
// delete: the caller is waiting to be told the pool's caches are gone, and
// acceptance would leave it nothing to wait on.
func (s *sandboxService) PoolClearCache(ctx context.Context, params workerapi.PoolClearCacheParams) (*workerapimodel.PoolClearCacheResponse, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	stopped, err := s.runtime.ClearCache(ctx)
	if err != nil {
		return nil, mapRuntimeError(err)
	}
	if stopped == nil {
		stopped = []string{}
	}
	return &workerapimodel.PoolClearCacheResponse{StoppedSandboxIds: stopped}, nil
}

// PoolStartSandbox, PoolStopSandbox, and PoolRestartSandbox answer with the
// outcome of the operation they accepted, joined or read (ADR 26-12-12-825 §3),
// which the pool agent goes on with whether or not the caller still waits: a
// call whose budget runs out after its operation was accepted is answered
// operation-running, and its retry joins the operation or reads its outcome.
// The resulting state — starting, then running or stopped — is published on
// the agent's own state-reporting channel, because a response cannot express a
// transition that has not finished (ADR 0017 §10). A refusal is mapped like
// any other runtime error, so an id this pool does not hold is a 404 and a
// sandbox with no container a 409 that says why.
//
// Every power route's error (these, ensure-running, the create, archive and
// delete) is classified first (sandboxruntime.PowerOutcome): one whose outcome
// the pool does not know is a 503 typed operation-stalled, which the control
// plane records apart from a failure (ADR 26-12-12-853 §1).
func (s *sandboxService) PoolStartSandbox(ctx context.Context, req *workerapimodel.PoolSandboxOperationRequest, params workerapi.PoolStartSandboxParams) (*workerapimodel.PoolSandboxOperationAccepted, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	converted, err := convert[workerapimodel.PoolSandboxOperationRequest](req)
	if err != nil {
		return nil, err
	}
	if err := s.runtime.StartSandbox(ctx, params.SandboxId, &converted); err != nil {
		return nil, mapRuntimeError(sandboxruntime.PowerOutcome(err))
	}
	return &workerapimodel.PoolSandboxOperationAccepted{SandboxId: params.SandboxId}, nil
}

func (s *sandboxService) PoolStartAdmittedSandbox(ctx context.Context, req *workerapimodel.PoolSandboxOperationRequest, params workerapi.PoolStartAdmittedSandboxParams) (*workerapimodel.PoolSandboxOperationAccepted, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	if !req.StartEpoch.IsSet() {
		return nil, newStatusError(http.StatusBadRequest, "startEpoch is required")
	}
	converted, err := convert[workerapimodel.PoolSandboxOperationRequest](req)
	if err != nil {
		return nil, err
	}
	if err := s.runtime.StartSandbox(ctx, params.SandboxId, &converted); err != nil {
		return nil, mapRuntimeError(sandboxruntime.PowerOutcome(err))
	}
	return &workerapimodel.PoolSandboxOperationAccepted{SandboxId: params.SandboxId}, nil
}

// PoolEnsureSandboxRunning starts the sandbox unless it is running, and
// answers once its agent does (ADR 26-10-12-711 §2). The control plane calls
// it before forwarding an action, so that a sandbox with no container is
// learned of while nothing has been forwarded yet and the control plane can
// still repair it. It is the same call the sandbox-directed routes make
// (onUse), not the start instruction: that answers for a container Docker
// calls running before its agent is up, and always waits on the start gate.
func (s *sandboxService) PoolEnsureSandboxRunning(ctx context.Context, _ *workerapimodel.PoolSandboxOperationRequest, params workerapi.PoolEnsureSandboxRunningParams) (*workerapimodel.PoolSandboxRunning, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	if err := s.runtime.EnsureSandboxRunning(ctx, params.SandboxId); err != nil {
		return nil, mapRuntimeError(sandboxruntime.PowerOutcome(err))
	}
	return &workerapimodel.PoolSandboxRunning{SandboxId: params.SandboxId}, nil
}

func (s *sandboxService) PoolStopSandbox(ctx context.Context, req *workerapimodel.PoolSandboxOperationRequest, params workerapi.PoolStopSandboxParams) (*workerapimodel.PoolSandboxOperationAccepted, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	converted, err := convert[workerapimodel.PoolSandboxOperationRequest](req)
	if err != nil {
		return nil, err
	}
	if err := s.runtime.StopSandbox(ctx, params.SandboxId, &converted); err != nil {
		return nil, mapRuntimeError(sandboxruntime.PowerOutcome(err))
	}
	return &workerapimodel.PoolSandboxOperationAccepted{SandboxId: params.SandboxId}, nil
}

// PoolSuspendSandbox freezes a running sandbox whole (ADR 26-10-16-420 §3).
// It never stops one instead: a pause that fails is an error, and a sandbox
// that is not running a typed 409.
func (s *sandboxService) PoolSuspendSandbox(ctx context.Context, req *workerapimodel.PoolSandboxOperationRequest, params workerapi.PoolSuspendSandboxParams) (*workerapimodel.PoolSandboxOperationAccepted, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	if req.SuspendId.IsSet() && !req.SuspendEpoch.IsSet() {
		return nil, newStatusError(http.StatusBadRequest, "suspendEpoch is required with suspendId")
	}

	if err := s.runtime.SuspendSandbox(ctx, params.SandboxId, req); err != nil {
		return nil, mapRuntimeError(err)
	}
	return &workerapimodel.PoolSandboxOperationAccepted{SandboxId: params.SandboxId}, nil
}

// PoolPowerDownSandbox powers a sandbox down on its own request, once it has
// confirmed it (ADR 26-10-16-337 §5). A refusal is a typed 409: nothing
// changed, and the control plane reads it as an instruction with nothing to do.
func (s *sandboxService) PoolPowerDownSandbox(ctx context.Context, req *workerapimodel.PoolSandboxPowerDownRequest, params workerapi.PoolPowerDownSandboxParams) (*workerapimodel.PoolSandboxPowerDownResult, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	wake, err := s.runtime.PowerDownSandbox(ctx, params.SandboxId, sandboxruntime.PowerDownReason(req.Reason))
	if err != nil {
		return nil, mapRuntimeError(err)
	}
	out := &workerapimodel.PoolSandboxPowerDownResult{}
	if wake.Unconfirmed {
		out.Unconfirmed = workerapi.NewOptBool(true)
	}
	if !wake.At.IsZero() {
		out.WakeAt = workerapi.NewOptDateTime(wake.At)
		out.Wake = workerapi.NewOptString(wake.Name)
	}
	return out, nil
}

func (s *sandboxService) PoolRestartSandbox(ctx context.Context, req *workerapimodel.PoolSandboxOperationRequest, params workerapi.PoolRestartSandboxParams) (*workerapimodel.PoolSandboxOperationAccepted, error) {
	if err := s.authorize(params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	converted, err := convert[workerapimodel.PoolSandboxOperationRequest](req)
	if err != nil {
		return nil, err
	}
	if err := s.runtime.RestartSandbox(ctx, params.SandboxId, &converted); err != nil {
		return nil, mapRuntimeError(sandboxruntime.PowerOutcome(err))
	}
	return &workerapimodel.PoolSandboxOperationAccepted{SandboxId: params.SandboxId}, nil
}

func (s *sandboxService) NewError(ctx context.Context, err error) *workerapi.ErrorModelStatusCode {
	// A call the control plane's budget ran out on is the pool not answering
	// in time, not a failure of the call, whatever its handler returned as
	// its context ended: a 500 there would read as the agent's answer, and
	// settle an archive as failed or spend a wake (ADR 26-12-05-248 §3).
	if errors.Is(context.Cause(ctx), callbudget.ErrSpent) && !isOperationTyped(err) {
		err = newTypedStatusError(http.StatusServiceUnavailable, callbudget.ErrSpent.Error(), workerapimodel.ErrorTypeCallBudgetSpent)
	}
	status := http.StatusInternalServerError
	var statusErr interface{ StatusCode() int }
	if errors.As(err, &statusErr) {
		status = statusErr.StatusCode()
	} else if errors.Is(err, ogenerrors.ErrSecurityRequirementIsNotSatisfied) {
		status = http.StatusUnauthorized
	} else {
		var securityErr *ogenerrors.SecurityError
		if errors.As(err, &securityErr) {
			status = http.StatusUnauthorized
		}
	}
	response := workerapimodel.ErrorModel{
		Status: workerapi.NewOptInt64(int64(status)),
		Title:  workerapi.NewOptString(http.StatusText(status)),
		Detail: workerapi.NewOptString(err.Error()),
	}
	var typedErr interface{ ErrorType() string }
	if errors.As(err, &typedErr) {
		if errorType := typedErr.ErrorType(); errorType != "" {
			if parsed, parseErr := url.Parse(errorType); parseErr == nil {
				response.Type = workerapi.NewOptURI(*parsed)
			}
		}
	}
	return &workerapi.ErrorModelStatusCode{
		StatusCode: status,
		Response:   response,
	}
}

func (s *sandboxService) authorize(projectID, poolID string) error {
	if s.runtime == nil {
		return newStatusError(http.StatusServiceUnavailable, "sandbox runtime is not configured")
	}
	if projectID != s.identity.ProjectID || poolID != s.identity.PoolID {
		return newStatusError(http.StatusNotFound, "pool sandbox route not found")
	}
	return nil
}

func sandboxOutput(sb *sandboxruntime.Sandbox, err error, config *workerapimodel.SandboxConfig) (*workerapimodel.PoolSandboxInstance, error) {
	if err != nil {
		return nil, mapRuntimeError(err)
	}
	if sb == nil {
		return nil, newStatusError(http.StatusNotFound, http.StatusText(http.StatusNotFound))
	}
	out := sandboxInstanceFromRuntime(sb, config)
	return &out, nil
}

func sandboxInstanceFromRuntime(sb *sandboxruntime.Sandbox, config *workerapimodel.SandboxConfig) workerapimodel.PoolSandboxInstance {
	// A copy: a create's answer is shared by every request that joined it or
	// read it kept, and filling its empty fields in place would race.
	copied := *sb
	sb = &copied
	normalizeSandboxResponse(sb)
	status := sb.Status
	if status == sandboxruntime.StatusPaused {
		// A provider's pause is reported as the pause it is, as the state
		// channel reports it (StatusPaused).
		status = sandboxruntime.StatusSuspended
	}
	if config == nil {
		config = &workerapimodel.SandboxConfig{
			Env: workerapi.NewOptSandboxConfigEnv(workerapi.SandboxConfigEnv(sb.Env)),
		}
	}
	return workerapimodel.PoolSandboxInstance{
		SandboxId: sb.SandboxID,
		Config:    *config,
		Runtime: workerapimodel.PoolSandboxRuntime{
			InstanceId: sb.ID,
			Status:     string(status),
			Image:      sb.Image,
			CreatedAt:  sb.CreatedAt,
			StartedAt:  nilDateTime(sb.StartedAt),
			StoppedAt:  nilDateTime(sb.StoppedAt),
			Error:      sb.Error,
			Metadata:   workerapi.PoolSandboxRuntimeMetadata(sb.Metadata),
			Ports:      workerSandboxPorts(sb.Ports),
			Env:        workerapi.PoolSandboxRuntimeEnv(sb.Env),
		},
	}
}

func nilDateTime(value *time.Time) workerapi.NilDateTime {
	if value == nil {
		return workerapi.NilDateTime{Null: true}
	}
	return workerapi.NewNilDateTime(*value)
}

func workerSandboxPorts(in []sandboxruntime.AssignedPort) []workerapimodel.PoolSandboxPort {
	out := make([]workerapimodel.PoolSandboxPort, 0, len(in))
	for _, port := range in {
		out = append(out, workerapimodel.PoolSandboxPort{
			ContainerPort: int64(port.ContainerPort),
			HostIp:        port.HostIP,
			HostPort:      int64(port.HostPort),
			Protocol:      port.Protocol,
		})
	}
	return out
}

func normalizeSandboxResponse(sb *sandboxruntime.Sandbox) {
	if sb == nil {
		return
	}
	if sb.Metadata == nil {
		sb.Metadata = map[string]string{}
	}
	if sb.Env == nil {
		sb.Env = map[string]string{}
	}
	if sb.Ports == nil {
		sb.Ports = []sandboxruntime.AssignedPort{}
	}
}

func mapRuntimeError(err error) error {
	if errors.Is(err, sandboxruntime.ErrHarnessChangeRefused) {
		return newTypedStatusError(http.StatusConflict, err.Error(), workerapimodel.ErrorTypeHarnessChangeRefused)
	}
	if errors.Is(err, sandboxruntime.ErrNotFound) {
		return newStatusError(http.StatusNotFound, http.StatusText(http.StatusNotFound))
	}
	if errors.Is(err, sandboxruntime.ErrAlreadyExists) {
		return newStatusError(http.StatusConflict, http.StatusText(http.StatusConflict))
	}
	// Archived carries its own message: unlike the two above, the caller's next
	// move (unarchive) is not obvious from the status alone. It also carries a
	// type, because the message is for a human and the control plane has to
	// tell this 409 from the already-exists one above to act on it at all.
	if errors.Is(err, sandboxruntime.ErrStartNotAuthorized) {
		return newTypedStatusError(http.StatusConflict, err.Error(), workerapimodel.ErrorTypeSandboxStartNotAuthorized)
	}
	if errors.Is(err, sandboxruntime.ErrArchived) {
		return newTypedStatusError(http.StatusConflict, err.Error(), workerapimodel.ErrorTypeSandboxArchived)
	}
	// A sandbox whose tree is here and whose container is not is a third 409,
	// and the one that sends the caller to repair it.
	if errors.Is(err, sandboxruntime.ErrNoContainer) {
		return newTypedStatusError(http.StatusConflict, err.Error(), workerapimodel.ErrorTypeSandboxNoContainer)
	}
	if errors.Is(err, sandboxruntime.ErrPowerDownRefused) {
		return newTypedStatusError(http.StatusConflict, err.Error(), workerapimodel.ErrorTypeSandboxPowerDownRefused)
	}
	if errors.Is(err, sandboxruntime.ErrNotRunning) {
		return newTypedStatusError(http.StatusConflict, err.Error(), workerapimodel.ErrorTypeSandboxNotRunning)
	}
	if errors.Is(err, sandboxruntime.ErrImageUnavailable) {
		return newTypedStatusError(http.StatusUnprocessableEntity, err.Error(), workerapimodel.ErrorTypeSandboxImageUnavailable)
	}
	// A lost root is a failed start like any other to the status, and the type
	// keeps the layers above from advising the repair that cannot help.
	if errors.Is(err, sandboxruntime.ErrRootLost) {
		return newTypedStatusError(http.StatusInternalServerError, err.Error(), workerapimodel.ErrorTypeSandboxRootLost)
	}
	if errors.Is(err, sandboxruntime.ErrSnapshotPending) {
		return newTypedStatusError(http.StatusTooEarly, pendingReason(err), workerapimodel.ErrorTypeSandboxSnapshotPending)
	}
	if errors.Is(err, sandboxruntime.ErrUnsupported) {
		return newStatusError(http.StatusNotImplemented, err.Error())
	}
	// Only a power route's error is classified (sandboxruntime.PowerOutcome),
	// after every refusal above: a stall is the pool answering that it does
	// not know how the operation ended, not that the pool is away.
	// An accepted operation the caller's budget stopped waiting for goes on,
	// and a stop queued behind one was never run (ADR 26-12-12-825 §3). Each is
	// a 503 of its own, so the server does not read the pool as unreachable.
	if errors.Is(err, sandboxruntime.ErrOperationRunning) {
		return newTypedStatusError(http.StatusServiceUnavailable, err.Error(), workerapimodel.ErrorTypeOperationRunning)
	}
	if errors.Is(err, sandboxruntime.ErrBehindOperation) {
		return newTypedStatusError(http.StatusServiceUnavailable, err.Error(), workerapimodel.ErrorTypeBehindOperation)
	}
	if errors.Is(err, sandboxruntime.ErrStalled) {
		return newTypedStatusError(http.StatusServiceUnavailable, err.Error(), workerapimodel.ErrorTypeOperationStalled)
	}
	return newStatusError(http.StatusInternalServerError, err.Error())
}

// pendingReason is why a create waits for its plan's snapshot, the text the
// control plane shows the person waiting.
func pendingReason(err error) string {
	if pending := (*sandboxruntime.SnapshotPendingError)(nil); errors.As(err, &pending) {
		return pending.Reason
	}
	return err.Error()
}

type statusError struct {
	status    int
	message   string
	errorType string
}

func (e statusError) Error() string {
	return e.message
}

func (e statusError) StatusCode() int {
	return e.status
}

// ErrorType is the RFC 7807 `type` for this error, empty when it has none.
// NewError copies it onto the response so a caller can classify the failure
// without parsing the message.
func (e statusError) ErrorType() string {
	return e.errorType
}

func newStatusError(status int, message string) error {
	return statusError{status: status, message: message}
}

func newTypedStatusError(status int, message, errorType string) error {
	return statusError{status: status, message: message, errorType: errorType}
}

func convert[To any](from any) (To, error) {
	var to To
	data, err := json.Marshal(from)
	if err != nil {
		return to, err
	}
	if err := json.Unmarshal(data, &to); err != nil {
		return to, err
	}
	return to, nil
}

// isOperationTyped reports whether err is one of the two 503s a call budget's
// end is answered with in place of call-budget-spent, because its operation was
// accepted (ADR 26-12-12-825 §3).
func isOperationTyped(err error) bool {
	var typed interface{ ErrorType() string }
	if !errors.As(err, &typed) {
		return false
	}
	switch typed.ErrorType() {
	case workerapimodel.ErrorTypeOperationRunning, workerapimodel.ErrorTypeBehindOperation:
		return true
	}
	return false
}
