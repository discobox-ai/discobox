package execs

import "context"

// RexRun is what the agent's database keeps of an exec's latest run on rex
// (ADR 26-12-12-338 §1): what a restore is decided from, past a reboot, which
// clears the runtime records.
type RexRun struct {
	ExecID string
	// Unit is the run's unit, bare.
	Unit    string
	BlockID string
	// Instance is the rex instance the run is in, and Restores whether that
	// rex brings terminals back.
	Instance string
	Restores bool
	// Outcome is what became of the run: RexRunning while nothing said it
	// ended.
	Outcome string
	// UID, GID and Groups are who the run started as.
	UID, GID uint32
	Groups   []uint32
	// Record is what rex last held for the run's resume: RexRecordNone,
	// RexRecordTrusted or RexRecordCleared.
	Record string
	// HadRunner is a run whose harness a runner starts, and RunnerStarted one
	// whose runner said it did.
	HadRunner, RunnerStarted bool
}

// The outcomes of a RexRun.
const (
	RexRunning = ""
	RexExited  = "exited"
	RexFailed  = "failed"
	RexStopped = "stopped"
	// RexGone is a run no restore brings back.
	RexGone = "gone"
	// RexTakeover is a restored shell being taken back, not yet confirmed.
	RexTakeover = "takeover"
)

// What rex last held for a run's resume.
const (
	RexRecordNone    = ""
	RexRecordTrusted = "trusted"
	RexRecordCleared = "cleared"
)

// RexRunStore keeps each exec's latest rex run.
type RexRunStore interface {
	// SaveRexRun replaces the exec's run with run.
	SaveRexRun(ctx context.Context, run RexRun) error
	ListRexRuns(ctx context.Context) ([]RexRun, error)
	// The updates below change the exec's run only while it is still unit's.
	RecordRexEnd(ctx context.Context, execID, unit, outcome string) error
	SetRexRecord(ctx context.Context, execID, unit, record string) error
	SetRexRunnerStarted(ctx context.Context, execID, unit string) error
	DeleteRexRun(ctx context.Context, execID string) error
}
