package model_test

import (
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func TestPoolHealthRequiresAStatusReportFromThisServerRun(t *testing.T) {
	now := time.Now()
	before := now.Add(-time.Second)
	pool := model.Pool{Ready: true, Schedulable: true, LastSeenAt: &now,
		StatusReportedAt: &before, HealthCheckStartedAt: &now}
	if got := pool.Health(now); got != model.PoolHealthUnknown {
		t.Fatalf("previous process report = %s, want unknown", got)
	}
	if got := pool.Health(now.Add(model.PoolHeartbeatTimeout + time.Second)); got != model.PoolHealthOffline {
		t.Fatalf("no report after startup deadline = %s, want offline", got)
	}
	pool.StatusReportedAt = &now
	if got := pool.Health(now); got != model.PoolHealthReady {
		t.Fatalf("fresh report = %s, want ready", got)
	}
	pool.Ready = false
	if got := pool.Health(now); got != model.PoolHealthNotReady {
		t.Fatalf("negative report = %s, want not_ready", got)
	}
	pool.Ready = true
	later := now.Add(model.PoolHeartbeatTimeout + time.Second)
	pool.LastSeenAt = &later // registration is not a health report
	pool.ProvisionProgressAt = &later
	pool.UpdatedAt = later
	if got := pool.Health(later); got != model.PoolHealthOffline {
		t.Fatalf("stale report with fresh unrelated activity = %s, want offline", got)
	}
}

func TestPoolWithoutAStatusReportIsUnknown(t *testing.T) {
	now := time.Now()
	pool := model.Pool{Ready: true, CreatedAt: now, RegisteredAt: &now, LastSeenAt: &now}
	if got := pool.Health(now); got != model.PoolHealthUnknown {
		t.Fatalf("registration without a heartbeat = %s, want unknown", got)
	}
}

// A pool's host failure is read from its agent's typed `host` health
// condition (ADR 26-11-26-003), and only a failed one is a failure: an ok
// host, a low disk (a hold, not a failure), and an agent from before the
// check are none. The display conditions are never read for it.
func TestPoolHostFailureIsTheAgentsFailedHostCondition(t *testing.T) {
	since := time.Date(2026, 11, 26, 7, 5, 38, 0, time.UTC)
	pool := model.Pool{HealthConditions: []poolhealth.Condition{
		{Type: poolhealth.TypeDisk, Status: poolhealth.StatusLow, Message: "the pool's disk is nearly full", Since: &since},
		{Type: poolhealth.TypeHost, Status: poolhealth.StatusFailed, Message: "the pool's host cannot write its disk: read-only file system", Since: &since},
	}}
	failure, ok := pool.HostFailure()
	if !ok || failure.Reason != "the pool's host cannot write its disk: read-only file system" || !failure.Since.Equal(since) {
		t.Fatalf("HostFailure() = %+v, %t; want the reported failure since %s", failure, ok, since)
	}
	for name, conditions := range map[string][]poolhealth.Condition{
		"none":         nil,
		"ok host":      {{Type: poolhealth.TypeHost, Status: poolhealth.StatusOK}},
		"low disk":     {{Type: poolhealth.TypeDisk, Status: poolhealth.StatusLow, Message: "the pool's disk is nearly full", Since: &since}},
		"no since yet": {{Type: poolhealth.TypeHost, Status: poolhealth.StatusFailed, Message: "x"}},
	} {
		pool := model.Pool{
			HealthConditions: conditions,
			Conditions:       model.RawJSON(`{"host":{"status":"failed","reason":"display only","since":"2026-11-26T07:05:38Z"}}`),
		}
		if failure, ok := pool.HostFailure(); ok {
			t.Errorf("HostFailure() of %s = %+v, want none", name, failure)
		}
	}
}

// A pool's sandboxes' credential is refused only when its agent's
// `sandboxEdge` condition says so, naming the credential by its expiry: an
// accepted one, none, one with no expiry, and conditions that do not parse
// are no refusal (ADR 26-12-01-339 §4).
func TestPoolSandboxEdgeRefusalIsTheAgentsRefusedCondition(t *testing.T) {
	expires := time.Date(2026, 12, 2, 12, 0, 0, 123, time.UTC)
	since := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pool := model.Pool{Conditions: model.RawJSON(`{"sandboxEdge":{"status":"refused","expires":"2026-12-02T12:00:00.000000123Z","since":"2026-12-01T12:00:00Z","reason":"the pool's edge answered 401 Unauthorized"}}`)}
	refusal, ok := pool.SandboxEdgeRefusal()
	if !ok || !refusal.Expires.Equal(expires) || !refusal.Since.Equal(since) || refusal.Reason == "" {
		t.Fatalf("SandboxEdgeRefusal() = %+v, %t; want the refusal of the credential expiring %s", refusal, ok, expires)
	}
	for _, conditions := range []string{
		``,
		`{"agent":{"status":"ready"}}`,
		`{"sandboxEdge":{"status":"accepted","expires":"2026-12-02T12:00:00Z"}}`,
		`{"sandboxEdge":{"status":"refused"}}`,
		`not json`,
	} {
		pool := model.Pool{Conditions: model.RawJSON(conditions)}
		if refusal, ok := pool.SandboxEdgeRefusal(); ok {
			t.Errorf("SandboxEdgeRefusal() of %q = %+v, want none", conditions, refusal)
		}
	}
}
