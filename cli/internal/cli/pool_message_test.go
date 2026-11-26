package cli

import (
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// A pool whose agent holds it unschedulable says why in its message (ADR
// 26-11-26-003 §3); the same pool scheduling again says nothing, and so does
// one held by an agent that gives no reason.
func TestPoolMessageNamesWhyTheAgentHoldsThePool(t *testing.T) {
	const reason = "the pool's disk is nearly full: 140.0 MiB free of 98.0 GiB, under the 4.9 GiB threshold; it takes no new boxes until space is freed"
	pool := apimodel.Pool{
		DesiredState:        apiclientgen.PoolDesiredStatePresent,
		Ready:               true,
		Schedulable:         false,
		UnschedulableReason: apiclientgen.NewOptString(reason),
	}
	if got := poolMessage(pool); got != reason {
		t.Fatalf("message = %q, want the agent's reason %q", got, reason)
	}

	pool.Schedulable = true
	pool.UnschedulableReason = apiclientgen.OptString{}
	if got := poolMessage(pool); got != "" {
		t.Fatalf("message for a pool that schedules = %q, want none", got)
	}

	pool.Schedulable = false
	if got := poolMessage(pool); got != "" {
		t.Fatalf("message for a pool held with no reason = %q, want none", got)
	}
}
