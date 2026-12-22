package sandbox

import "errors"

// ReconcileErrorType names a failed reconcile's cause for the failure
// counter's error.type (reconcile.WithErrorType), and is "" for one it has no
// name for. Every reconciler that calls a provider is registered with it. The
// names are a small fixed set: an error's text, which holds IDs and paths, is
// never one.
//
// The order matters where an error is two of these. An older agent comes
// before the pool wait that ended on it, as the API's own answer has it, and
// a host that refuses writes before the apply that met it.
func ReconcileErrorType(err error) string {
	switch {
	case errors.Is(err, ErrImageUnavailable):
		return "image_unavailable"
	case errors.Is(err, ErrRootLost):
		return "root_lost"
	case errors.Is(err, ErrPoolAgentUnsupported):
		return "pool_agent_unsupported"
	case errors.Is(err, ErrPoolOperationStalled):
		return "pool_operation_stalled"
	case errors.Is(err, ErrPoolHostFilesystem):
		return "pool_host_filesystem"
	case errors.Is(err, ErrPoolConfigApply):
		return "pool_config_apply"
	case errors.As(err, new(*PoolComingBack)), errors.Is(err, ErrPoolNotReachable), errors.Is(err, ErrPoolEdgeRefused):
		return "pool_unreachable"
	case errors.Is(err, ErrProviderNotReachable):
		return "provider_unreachable"
	case errors.Is(err, ErrNoSandboxCapacity):
		return "no_capacity"
	default:
		return ""
	}
}
