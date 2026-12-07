package model

import (
	"encoding/json"
	"time"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
)

const PoolHeartbeatTimeout = 90 * time.Second

const (
	PoolHealthUnknown  = "unknown"
	PoolHealthReady    = "ready"
	PoolHealthNotReady = "not_ready"
	PoolHealthOffline  = "offline"
)

// Health derives liveness at the point of use, even while a runtime reconcile
// is blocked building images. Only a status heartbeat can establish readiness;
// registration and provisioning progress cannot renew it.
func (p *Pool) Health(now time.Time) string {
	baseline := p.CreatedAt
	if p.HealthCheckStartedAt != nil {
		baseline = *p.HealthCheckStartedAt
	}
	if p.StatusReportedAt == nil || (p.HealthCheckStartedAt != nil && p.StatusReportedAt.Before(*p.HealthCheckStartedAt)) {
		if !baseline.IsZero() && now.Sub(baseline) > PoolHeartbeatTimeout {
			return PoolHealthOffline
		}
		return PoolHealthUnknown
	}
	if now.Sub(*p.StatusReportedAt) > PoolHeartbeatTimeout {
		return PoolHealthOffline
	}
	if !p.Ready {
		return PoolHealthNotReady
	}
	return PoolHealthReady
}

func (p *Pool) IsReady() bool {
	return p.Health(time.Now()) == PoolHealthReady
}

// InService is a pool whose lifecycle lets it take sandboxes: not revoked,
// meant to exist, and active or offline, rather than pending or registering
// while its host is made or replaced. Placement gates on it beside current
// health and the agent's schedulable flag (Store.SchedulablePoolForSandbox),
// and so does every verdict that reads the agent's word on a pool as final.
func (p *Pool) InService() bool {
	return p.RevokedAt == nil && p.DesiredState == DesiredStatePresent &&
		(p.State == PoolStateActive || p.State == PoolStateOffline)
}

var PoolHealthStatuses = []string{PoolHealthUnknown, PoolHealthReady, PoolHealthNotReady, PoolHealthOffline}

// PoolHostFailure is what a pool's agent last reported of a host that cannot
// write its own disk: why, and since when.
type PoolHostFailure struct {
	Reason string
	Since  time.Time
}

// HostFailure is the host failure the pool's last status report carried, its
// typed `host` health condition failed (ADR 26-11-26-003), and false when it
// carried none: a host that writes, or an agent from before the check. It says nothing of whether that
// report is fresh; Health does.
func (p *Pool) HostFailure() (PoolHostFailure, bool) {
	host, ok := poolhealth.Find(p.HealthConditions, poolhealth.TypeHost)
	if !ok || host.Status != poolhealth.StatusFailed || host.Since == nil {
		return PoolHostFailure{}, false
	}
	return PoolHostFailure{Reason: host.Message, Since: *host.Since}, true
}

// PoolSandboxEdgeRefused is the status the pool agent's `sandboxEdge`
// condition carries when its edge refuses the credential its sandboxes reach
// it with (ADR 26-12-01-339 §4).
const PoolSandboxEdgeRefused = "refused"

// PoolSandboxEdgeRefusal is what a pool's agent last reported of its edge
// refusing its sandboxes' credential: the credential, by its expiry, which is
// all the server's record of it keeps; since when; and why.
type PoolSandboxEdgeRefusal struct {
	Expires time.Time
	Since   time.Time
	Reason  string
}

// SandboxEdgeRefusal is the refusal the pool's last status report carried,
// and false when it carried none: an edge that takes the credential, a pool
// with none, an agent from before the probe, or conditions that do not parse.
// Like HostFailure, it says nothing of whether that report is fresh.
func (p *Pool) SandboxEdgeRefusal() (PoolSandboxEdgeRefusal, bool) {
	if len(p.Conditions) == 0 {
		return PoolSandboxEdgeRefusal{}, false
	}
	var conditions struct {
		SandboxEdge *struct {
			Status  string    `json:"status"`
			Expires time.Time `json:"expires"`
			Since   time.Time `json:"since"`
			Reason  string    `json:"reason"`
		} `json:"sandboxEdge"`
	}
	if err := json.Unmarshal(p.Conditions, &conditions); err != nil || conditions.SandboxEdge == nil ||
		conditions.SandboxEdge.Status != PoolSandboxEdgeRefused || conditions.SandboxEdge.Expires.IsZero() {
		return PoolSandboxEdgeRefusal{}, false
	}
	edge := conditions.SandboxEdge
	return PoolSandboxEdgeRefusal{Expires: edge.Expires, Since: edge.Since, Reason: edge.Reason}, true
}
