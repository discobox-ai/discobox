// Package health is the wire contract for the server's readiness endpoint.
//
// Both sides of it live in different modules — the server answers, the CLI
// polls while waiting for a server it just launched — so the shape belongs to
// neither of them.
package health

import "time"

// Path is where the server serves Status.
const Path = "/healthz"

// The values Status.Status takes.
const (
	// StatusStarting is served with 503: the process is up and has bound its
	// listeners, but is still initializing. Phase says what it is doing.
	StatusStarting = "starting"
	// StatusUpgradingPools is served with 503: the server has started and its
	// API serves, but a pool it had before this start has not yet been brought
	// onto this server's agent. PoolsUpgrading counts them. It lasts at most
	// PoolUpgradeWait; after that the server reports ready, with a warning
	// saying how many pools are still upgrading, until none is.
	StatusUpgradingPools = "upgrading_pools"
	// StatusReady is served with 200.
	StatusReady = "ready"
)

// PoolUpgradeWait is how long after it starts serving the server reports
// StatusUpgradingPools before it reports ready anyway, warning of the pools it is
// still waiting on: the same ceiling an explicit start waits on its pool.
const PoolUpgradeWait = 5 * time.Minute

// LockWait is the longest a starting server waits for another to release its
// data directory before it refuses to start: a holder finishing its startup, or
// draining after it was asked to shut down. A server that launched it reports
// the wait, and its launcher's patience is this and a margin.
const LockWait = 5 * time.Minute

// Status is what the server reports about itself.
//
// It is served from the moment the listener binds rather than only once the
// server is up, because the interesting question — why is this taking so long
// — can only be answered while the answer is still "it is taking a while".
type Status struct {
	Status string `json:"status"`
	// Warnings are what the launching client should show once: startup
	// decisions, which remain present when ready so a client cannot miss a
	// fast startup, and pools still upgrading once the wait for them ran out,
	// which leaves once none is.
	Warnings []string `json:"warnings,omitempty"`
	// Phase is the step in progress, present only while starting or
	// upgrading pools.
	Phase string `json:"phase,omitempty"`
	// PoolsUpgrading is how many pools this server has not yet brought onto
	// its agent: present while upgrading pools, and on a ready server whose
	// wait for them ran out. A ready server with none has settled.
	//
	// It counts every such pool; PoolErrors names those with an error.
	PoolsUpgrading int `json:"poolsUpgrading,omitempty"`
	// PoolErrors is, for each pool counted in PoolsUpgrading that has one,
	// its name and its last error (ADR 26-12-02-231): present beside the
	// count, sorted by pool name, at most MaxPoolErrors of them. A pool
	// waiting on something that is not an error (its reconcile in this run,
	// its agent's report, a drain) is counted and not listed.
	//
	// This endpoint answers anyone, before authentication, so whoever can
	// reach the port reads these. The server's log names every pool and what
	// it waits on.
	PoolErrors []PoolError `json:"poolErrors,omitempty"`
	Version    string      `json:"version,omitempty"`
	// UptimeSeconds is how long this process has been running.
	UptimeSeconds float64 `json:"uptimeSeconds"`
}

// PoolError is one upgrading pool's last error.
type PoolError struct {
	// Pool is the pool's name.
	Pool string `json:"pool"`
	// Error is the first line of the error the pool's latest reconcile pass
	// ended with when its provider did not answer, of its recorded error, or
	// of why its provider kept the box it last provisioned: at most
	// MaxPoolErrorBytes, the "…" that marks a cut included.
	Error string `json:"error"`
}

// MaxPoolErrors is how many pools Status.PoolErrors lists at most.
const MaxPoolErrors = 5

// MaxPoolErrorBytes bounds one PoolError.Error.
const MaxPoolErrorBytes = 200

// Starting reports whether this status describes a server that has not
// finished starting.
func (s Status) Starting() bool { return s.Status == StatusStarting }

// UpgradingPools reports whether this status describes a server that has
// started and is bringing its pools onto its agent.
func (s Status) UpgradingPools() bool { return s.Status == StatusUpgradingPools }

// Waiting reports whether this is a 503 a client should wait out: a server
// starting, or upgrading its pools.
func (s Status) Waiting() bool { return s.Starting() || s.UpgradingPools() }

// Settled reports whether the server is ready and has no pool still
// upgrading: what a test that has just started or upgraded a server waits
// for before it uses a box.
func (s Status) Settled() bool { return s.Status == StatusReady && s.PoolsUpgrading == 0 }
