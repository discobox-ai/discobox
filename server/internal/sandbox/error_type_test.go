package sandbox

import (
	"errors"
	"fmt"
	"testing"
)

func TestReconcileErrorType(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("create sbx_1: %w", ErrImageUnavailable), "image_unavailable"},
		{fmt.Errorf("pool-agent request failed: %w", &RootLostError{Message: "no init service"}), "root_lost"},
		{ErrPoolBehindOperation, "pool_unreachable"},
		{&PoolComingBack{PoolID: "pool_1", Err: errors.New("registering")}, "pool_unreachable"},
		// A pool wait that ended on an older agent waits for its upgrade.
		{&PoolComingBack{PoolID: "pool_1", Err: ErrPoolAgentUnsupported}, "pool_agent_unsupported"},
		{ErrPoolOperationStalled, "pool_operation_stalled"},
		{errors.Join(ErrPoolConfigApply, ErrPoolHostFilesystem), "pool_host_filesystem"},
		{ErrPoolConfigApply, "pool_config_apply"},
		{ErrProviderNotReachable, "provider_unreachable"},
		{ErrNoSandboxCapacity, "no_capacity"},
		{errors.New("pool_1 said something else"), ""},
	} {
		if got := ReconcileErrorType(tc.err); got != tc.want {
			t.Errorf("ReconcileErrorType(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
