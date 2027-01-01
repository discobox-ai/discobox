package model

import (
	"reflect"
	"time"
)

// Sandbox event types (ADR 26-10-29-316 §1). Every event carries the
// sandbox's whole state as a SandboxEventData, so a sandbox's latest event is
// all a client needs to know about it.
const (
	SandboxEventCreated = "sandbox.created"
	SandboxEventUpdated = "sandbox.updated"
	SandboxEventDeleted = "sandbox.deleted"
)

// SandboxEvent is one change of a sandbox's state, written by the store in the
// transaction that changed it (ADR 26-10-29-316 §2).
//
// Seq is the event's ID on the stream. It is taken from SandboxEventLog's
// counter in the writing transaction, never from an autoincrement key, so the
// order of Seq is the order the events committed in (§3): a reader that has
// seen one has seen every event before it.
type SandboxEvent struct {
	Seq       int64     `gorm:"column:seq;primaryKey;autoIncrement:false;index:idx_sandbox_event_project_seq,priority:2"`
	ProjectID string    `gorm:"column:project_id;not null;type:text;index:idx_sandbox_event_project_seq,priority:1"`
	SandboxID string    `gorm:"column:sandbox_id;not null;type:text;index"`
	Type      string    `gorm:"column:type;not null;type:text"`
	Data      RawJSON   `gorm:"column:data;not null;type:text"`
	At        time.Time `gorm:"column:at;not null;index"`
}

func (SandboxEvent) TableName() string { return "sandbox_events" }

// SandboxEventData is an event's data: the state a sandbox's events report,
// including its listing projection (ADR 26-12-07-186 §1). Adding a field changes the
// contract, `SandboxEventData` in server.yaml.
type SandboxEventData struct {
	ProjectID string `json:"projectId"`
	SandboxID string `json:"sandboxId"`
	// Name is what the sandbox is called, as its listing names it without
	// the msg (Sandbox.ListedName; ADR 26-12-01-572 §1): its given name, else
	// its primary terminal's window title, else its handle, else its ID. A
	// change to it is an event (§2).
	Name string `json:"name"`
	// Handle is the generated handle the sandbox was created with
	// (Sandbox.Name), which a rename leaves alone (§3).
	Handle        string               `json:"handle"`
	At            time.Time            `json:"at"`
	CreatedAt     *time.Time           `json:"createdAt,omitempty"`
	HarnessConfig *SandboxEventHarness `json:"harnessConfig,omitempty"`
	Pool          *SandboxEventPool    `json:"pool,omitempty"`
	Config        *SandboxEventConfig  `json:"config,omitempty"`
	Meta          *SandboxEventMeta    `json:"meta,omitempty"`
	OriginKey     *string              `json:"originKey,omitempty"`
	Origin        *Origin              `json:"origin,omitempty"`
	DesiredState  string               `json:"desiredState"`
	State         string               `json:"state"`
	RuntimeState  string               `json:"runtimeState,omitempty"`
	// DisplayState is the sandbox's displayState, its two state axes combined
	// by the one rule (Sandbox.DisplayState), so no client combines them
	// itself (ADR 26-11-01-560 §2).
	DisplayState string `json:"displayState"`
	// ErrorMessage is the latest problem relevant to the display state. Absence clears the
	// previous snapshot's warning (ADR 26-11-07-519).
	ErrorMessage *string `json:"errorMessage,omitempty"`
	// Program is the primary session's program status, present only while
	// the sandbox is running.
	Program *SandboxEventProgram `json:"program,omitempty"`
	// Tags are the sandbox's tags, as its listing serves them (ADR
	// 26-11-01-560 §2).
	Tags map[string]string `json:"tags,omitempty"`
	// CreatedBySandboxID is the sandbox that created this one, when one did.
	// It never changes.
	CreatedBySandboxID string `json:"createdBySandboxId,omitempty"`
	ParentSandboxID    string `json:"parentSandboxId,omitempty"`
	// Protected is that neither an archive nor a purge reaches the sandbox
	// until a person clears it (Sandbox.Protected, ADR 26-12-21-993 §5).
	Protected bool `json:"protected,omitempty"`
	// PowerDownReason is why the sandbox is down when it powered itself down
	// (Sandbox.CurrentPowerDown): idle, sleep, exit or blocked. Absent while
	// it is up, and when it was stopped from outside or went down on its own.
	PowerDownReason string `json:"powerDownReason,omitempty" enum:"idle,sleep,exit,blocked"`
	// PoolRestart is the pool restart the sandbox is down from
	// (Sandbox.CurrentPoolRestart, ADR 26-12-02-200 §3): absent while it is
	// up, and once it is archived.
	PoolRestart *SandboxPoolRestart `json:"poolRestart,omitempty"`
	// PowerOperation is the power operation the sandbox's pool reports in
	// flight on it, or stalled (Sandbox.CurrentPowerOperation, ADR
	// 26-12-12-853 §5): its kind, outcome and message only, so a change of
	// step makes no event. Absent once the sandbox is archived.
	PowerOperation *SandboxEventPowerOperation `json:"powerOperation,omitempty"`
	// OOMKill is the last out-of-memory kill in the sandbox's current or last
	// boot (Sandbox.LastOOMKill). Unlike Program it is reported whether or
	// not the sandbox is running: it is most needed on a box that went down
	// because of it (ADR 26-12-01-242 §3).
	OOMKill     *SandboxOOMKill     `json:"oomKill,omitempty"`
	SkillChange *SandboxSkillChange `json:"skillChange,omitempty"`
	// Approvals are the requests waiting on a person that this sandbox filed,
	// of every kind the approval inbox lists, sorted by ID (ADR 26-12-02-358
	// §1): what raises the console's request band and its `!`.
	Approvals []SandboxEventApproval `json:"approvals,omitempty"`
	// Rejections are the refused credentials the console shows on this
	// sandbox: its own, and those owned by the harness config it runs, sorted
	// by secret, then host. A sandbox principal's stream leaves them out
	// (§3).
	Rejections []SandboxEventRejection `json:"rejections,omitempty"`
}

// SandboxEventApproval names one pending approval request: the inbox holds
// the rest of it.
type SandboxEventApproval struct {
	ID   string `json:"id"`
	Kind string `json:"kind" enum:"credential,trust,refresh,adoption,apiAccess"`
}

// Approval request kinds, as the approval inbox names them.
const (
	ApprovalKindCredential = "credential"
	ApprovalKindTrust      = "trust"
	ApprovalKindRefresh    = "refresh"
	ApprovalKindAdoption   = "adoption"
	ApprovalKindAPIAccess  = "apiAccess"
)

// ApprovalKinds is every approval request kind, as the inbox's
// ApprovalRequestKind lists them (TestModelEnumsMatchAPISchema).
var ApprovalKinds = []string{
	ApprovalKindCredential, ApprovalKindTrust, ApprovalKindRefresh, ApprovalKindAdoption, ApprovalKindAPIAccess,
}

// SandboxEventRejection is one refusal by its occurrence: the secret, the
// host and when it was first seen. Its last sighting is left out, so a
// refusal seen again is not an event.
type SandboxEventRejection struct {
	SecretID        string    `json:"secretId"`
	Host            string    `json:"host"`
	FirstSeen       time.Time `json:"firstSeen"`
	HarnessConfigID string    `json:"harnessConfigId,omitempty"`
}

type SandboxEventHarness struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type SandboxEventPool struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type SandboxEventConfig struct {
	Source *GitSource `json:"source,omitempty"`
}

type SandboxEventMeta struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// SandboxEventProgram is the part of the primary session's OSC 7501 status an
// event reports: what the program is doing, not what it says about it.
type SandboxEventProgram struct {
	State string `json:"state"`
	Kind  string `json:"kind,omitempty"`
	App   string `json:"app,omitempty"`
}

// SameState reports whether two event data hold the same state, whenever each
// was taken: every field but At is compared, a field added later included,
// and no tags, approvals or rejections is the same as an empty set of them.
// A rejection's first sighting is compared as an instant, since one read back
// from JSON has lost its location.
func (d SandboxEventData) SameState(other SandboxEventData) bool {
	return reflect.DeepEqual(d.normalized(), other.normalized())
}

func (d SandboxEventData) normalized() SandboxEventData {
	d.At = time.Time{}
	if len(d.Tags) == 0 {
		d.Tags = nil
	}
	if len(d.Approvals) == 0 {
		d.Approvals = nil
	}
	if len(d.Rejections) == 0 {
		d.Rejections = nil
	} else {
		rejections := make([]SandboxEventRejection, len(d.Rejections))
		for i, rejection := range d.Rejections {
			rejection.FirstSeen = rejection.FirstSeen.UTC()
			rejections[i] = rejection
		}
		d.Rejections = rejections
	}
	return d
}

// SandboxEventLogID is the one SandboxEventLog row.
const SandboxEventLogID = 1

// SandboxEventLog is the event stream's one row of bookkeeping: Head is the
// last Seq handed out, and PrunedThrough the highest Seq retention has
// removed (ADR 26-10-29-316 §§3–4). A stream resumed from before
// PrunedThrough may have missed an event, and is told to start again.
type SandboxEventLog struct {
	ID            int   `gorm:"column:id;primaryKey;autoIncrement:false"`
	Head          int64 `gorm:"column:head;not null;default:0"`
	PrunedThrough int64 `gorm:"column:pruned_through;not null;default:0"`
}

func (SandboxEventLog) TableName() string { return "sandbox_event_log" }

// SandboxLatestEvent is the Seq of a sandbox's latest SandboxEvent, which the
// next change is compared with and retention always keeps (ADR 26-10-29-316
// §§2, 4). It is a table of its own, with no foreign key, so that recording an
// event locks neither the sandbox's row a second time nor its parents (ADR
// 27-01-01-848 §1). Only the store's event recorder writes it. A row counts
// only while its sandbox exists: an older server deletes a sandbox without it.
type SandboxLatestEvent struct {
	SandboxID string `gorm:"column:sandbox_id;primaryKey;type:text"`
	Seq       int64  `gorm:"column:seq;not null;index"`
}

func (SandboxLatestEvent) TableName() string { return "sandbox_latest_events" }
