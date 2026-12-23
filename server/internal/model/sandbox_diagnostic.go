package model

import "time"

// SandboxDiagnostic is what a sandbox's pool recorded when a power operation
// on the sandbox failed or stalled (ADR 26-12-12-243 §2).
// store.RecordSandboxDiagnostic is its only writer. It goes with its sandbox
// by the foreign key's cascade, so no delete has to know the table.
type SandboxDiagnostic struct {
	// ID is a ULID the pool assigned (pkg/sandboxdiagnostic).
	ID        string `gorm:"primaryKey;column:id;type:text"`
	ProjectID string `gorm:"column:project_id;not null;type:text"`
	// SandboxID leads the index the listing, the read and the retention use.
	SandboxID string `gorm:"column:sandbox_id;not null;type:text;index:idx_sandbox_diagnostic_box,priority:1"`
	// PoolID is the pool the sandbox was assigned to when it was received.
	PoolID      string `gorm:"column:pool_id;not null;type:text"`
	OperationID string `gorm:"column:operation_id;not null;type:text"`
	Operation   string `gorm:"column:operation;not null;type:text"`
	Outcome     string `gorm:"column:outcome;not null;type:text"`
	Step        string `gorm:"column:step;not null;type:text;default:''"`
	// At is when the pool took it, no later than ReceivedAt: a pool whose
	// clock runs ahead cannot sort its snapshots after ones it takes later.
	At         time.Time `gorm:"column:at;not null;index:idx_sandbox_diagnostic_box,priority:2"`
	ReceivedAt time.Time `gorm:"column:received_at;not null"`
	// First marks the first snapshot of a run of failures and stalls.
	First bool `gorm:"column:first;not null;default:false"`
	// Document is the snapshot, sealed: it holds the guest's journal.
	Document []byte   `gorm:"column:document;not null"`
	Sandbox  *Sandbox `gorm:"foreignKey:SandboxID;constraint:OnDelete:CASCADE"`
}

func (SandboxDiagnostic) TableName() string { return "sandbox_diagnostics" }

// Reference is what the sandbox and its events carry of the snapshot.
func (d *SandboxDiagnostic) Reference() SandboxDiagnosticReference {
	return SandboxDiagnosticReference{ID: d.ID, At: d.At, Operation: d.Operation, Outcome: d.Outcome}
}

// SandboxDiagnosticReference names a sandbox's latest diagnostic snapshot and
// carries none of its content: a sandbox event reaches readers the snapshot
// does not (ADR 26-12-12-243 §2).
type SandboxDiagnosticReference struct {
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	Operation string    `json:"operation"`
	Outcome   string    `json:"outcome" enum:"failed,stalled"`
}

// Before reports whether r was taken before other, the order snapshots are
// listed, kept and referred to in.
func (r SandboxDiagnosticReference) Before(other SandboxDiagnosticReference) bool {
	if !r.At.Equal(other.At) {
		return r.At.Before(other.At)
	}
	return r.ID < other.ID
}
