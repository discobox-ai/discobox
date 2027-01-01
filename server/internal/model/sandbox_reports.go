package model

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
)

// A pool agent reports on each sandbox every 15 to 60 seconds. Each kind of
// report has a table of its own, with one row per sandbox, so that a report
// that changes nothing the server acts on writes one narrow row and neither
// writes nor locks the sandboxes row (ADR 26-12-31-025). The store inserts a
// sandbox's three rows together and deletes them together. Besides the reports,
// the merge of what an older server wrote updates all three, holding all three
// locked and then the sandbox.

// SandboxAgentReport is the last status a sandbox's agent reported. Of the
// reports, only an agent status writes it (Store.UpdateSandboxAgentStatus).
type SandboxAgentReport struct {
	SandboxID string `gorm:"primaryKey;column:sandbox_id;type:text"`
	// Status is the agent's status document, without the raw process counters
	// (WithoutProcessCounters). Nil until the agent has reported.
	Status     RawJSON    `gorm:"column:status;type:text"`
	ObservedAt *time.Time `gorm:"column:observed_at"`
	// ProbeAt is when the pool last asked the agent for a status, whether or
	// not the agent answered.
	ProbeAt *time.Time `gorm:"column:probe_at"`
	// MetaObservedAt is when a status last carried the sandbox's name,
	// description and tags, on the sandbox's clock. The time the sandbox was
	// last observed holding them is the later of this and
	// Sandbox.MetaObservedAt.
	MetaObservedAt *time.Time `gorm:"column:meta_observed_at"`
	// LastActiveAt is the last client access a status carried. The sandbox's
	// last activity is the later of this and Sandbox.LastActiveAt.
	LastActiveAt *time.Time `gorm:"column:last_active_at"`
}

func (SandboxAgentReport) TableName() string { return "sandbox_agent_reports" }

// Activity is what the sandbox's program is doing now: the msg its primary
// terminal's program last reported over OSC 7501 (ADR 26-11-19-075 §3). It is
// served beside the sandbox's name, never in it. The caller makes it
// displayable and serves it only for a running sandbox.
func (r SandboxAgentReport) Activity() string {
	_, msg := programstatus.PrimaryTitleAndMsg(statusSessions(r.Status))
	return msg
}

// HonorsSignIns reports whether the sandbox's agent said, in the status it
// last reported, that it takes what its secret metadata says of a sign-in
// (ADR 26-12-15-359 §5). An agent that has not reported counts as one that
// does not.
func (r SandboxAgentReport) HonorsSignIns() bool {
	var status struct {
		SignIns bool `json:"signIns"`
	}
	return json.Unmarshal(r.Status, &status) == nil && status.SignIns
}

// SandboxResourceReport is a sandbox's CPU, memory and disk consumption, as
// its pool agent last computed it (ADR 0071). Of the reports, only a
// resource report writes it (Store.UpdateSandboxResources).
//
// The rates in it are comparable with every other sandbox in the same pool and
// only with those: one agent polls all of its own sandboxes on one tick and
// differences them over that same window.
type SandboxResourceReport struct {
	SandboxID  string     `gorm:"primaryKey;column:sandbox_id;type:text"`
	Resources  RawJSON    `gorm:"column:resources;type:text"`
	ObservedAt *time.Time `gorm:"column:observed_at"`
}

func (SandboxResourceReport) TableName() string { return "sandbox_resource_reports" }

// SandboxStateWatermark says which state report and which power operation
// report the sandbox's pool agent last had accepted, so that an older report
// that arrives late is ignored (ADR 0017 §10, ADR 26-12-12-853 §5). Of the
// reports, only a state report writes it (Store.ApplySandboxStateReports), and
// locking it puts the state reports about a sandbox in order.
type SandboxStateWatermark struct {
	SandboxID               string     `gorm:"primaryKey;column:sandbox_id;type:text"`
	ReportedAt              *time.Time `gorm:"column:reported_at"`
	ReportBoot              string     `gorm:"column:report_boot;not null;type:text;default:''"`
	ReportSeq               int64      `gorm:"column:report_seq;not null;default:0"`
	PowerOperationAt        *time.Time `gorm:"column:power_operation_reported_at"`
	PowerOperationBoot      string     `gorm:"column:power_operation_report_boot;not null;type:text;default:''"`
	PowerOperationReportSeq int64      `gorm:"column:power_operation_report_seq;not null;default:0"`
}

func (SandboxStateWatermark) TableName() string { return "sandbox_state_watermarks" }

// SandboxReports is what a sandbox's pool agent last reported about it, one
// member per report table. Code that serves a sandbox through the API takes it
// beside the sandbox.
type SandboxReports struct {
	Agent     SandboxAgentReport
	Resources SandboxResourceReport
	State     SandboxStateWatermark
}

// SandboxReportColumns are the columns of sandboxes that held the reports
// before they had tables of their own. A server of a release before
// ServerLevelSandboxReports reads and writes them, so this release keeps them
// and uses them for a sandbox whose reports have not moved
// (ADR 26-12-31-025 §5). The next release moves what is left at its start, and
// the release after it drops the columns.
type SandboxReportColumns struct {
	ID                       string     `gorm:"primaryKey;type:text"`
	AgentStatus              RawJSON    `gorm:"column:agent_status;type:text"`
	AgentStatusObservedAt    *time.Time `gorm:"column:agent_status_observed_at"`
	Resources                RawJSON    `gorm:"column:resources;type:text"`
	ResourcesObservedAt      *time.Time `gorm:"column:resources_observed_at"`
	StateReportedAt          *time.Time `gorm:"column:state_reported_at"`
	StateReportBoot          string     `gorm:"column:state_report_boot;not null;type:text;default:''"`
	StateReportSeq           int64      `gorm:"column:state_report_seq;not null;default:0"`
	PowerOperationReportedAt *time.Time `gorm:"column:power_operation_reported_at"`
	PowerOperationReportBoot string     `gorm:"column:power_operation_report_boot;type:text;not null;default:''"`
	PowerOperationReportSeq  int64      `gorm:"column:power_operation_report_seq;not null;default:0"`
}

func (SandboxReportColumns) TableName() string { return "sandboxes" }

// Reports is the columns as the report tables hold them, with the agent status
// as it was stored.
func (c SandboxReportColumns) Reports() SandboxReports {
	return SandboxReports{
		Agent:     SandboxAgentReport{SandboxID: c.ID, Status: c.AgentStatus, ObservedAt: c.AgentStatusObservedAt},
		Resources: SandboxResourceReport{SandboxID: c.ID, Resources: c.Resources, ObservedAt: c.ResourcesObservedAt},
		State:     c.Watermark(),
	}
}

// Watermark is the state report watermark the columns hold.
func (c SandboxReportColumns) Watermark() SandboxStateWatermark {
	return SandboxStateWatermark{
		SandboxID:               c.ID,
		ReportedAt:              c.StateReportedAt,
		ReportBoot:              c.StateReportBoot,
		ReportSeq:               c.StateReportSeq,
		PowerOperationAt:        c.PowerOperationReportedAt,
		PowerOperationBoot:      c.PowerOperationReportBoot,
		PowerOperationReportSeq: c.PowerOperationReportSeq,
	}
}

// SandboxAgentFacts is what the server reads from an agent status to record
// events, compute the display state, or decide on a power change. It is stored
// in the sandboxes row, which is written only when it changes.
//
// It holds no observation time, so two statuses that say the same thing give
// equal facts. A fact that changes on every report must not be added: it would
// bring back a write of the sandboxes row on every report. Code that needs
// anything else of the status reads SandboxAgentReport.
type SandboxAgentFacts struct {
	// Title is the window title of the primary terminal, which is the name of
	// a sandbox nobody has named. Empty while the sandbox has a name, so that
	// a title nobody is shown does not write the row.
	Title string `json:"title,omitempty"`
	// Program is the state the primary terminal's program last posted.
	Program *SandboxEventProgram `json:"program,omitempty"`
	// Provisioning is that the sandbox's provisioning is not ready, and
	// ProvisionFailed that it also stopped on an error.
	Provisioning    bool `json:"provisioning,omitempty"`
	ProvisionFailed bool `json:"provisionFailed,omitempty"`
	// OOMKill is the last out-of-memory kill, with the limit the agent gave.
	// Read it through Sandbox.LastOOMKill, which fills in the size of the
	// sandbox's own limit.
	OOMKill *SandboxOOMKill `json:"oomKill,omitempty"`
	// PowerDown is the power-down the sandbox asks for, one of the
	// SandboxPowerDown reasons, or empty when it asks for none.
	PowerDown string `json:"powerDown,omitempty"`
	// WakeAt is the earliest wake the sandbox has pending.
	WakeAt *time.Time `json:"wakeAt,omitempty"`
}

// Equal reports whether two facts say the same.
func (f *SandboxAgentFacts) Equal(other *SandboxAgentFacts) bool {
	if f == nil || other == nil {
		return f == other
	}
	mine, err := json.Marshal(f)
	if err != nil {
		return false
	}
	theirs, err := json.Marshal(other)
	return err == nil && bytes.Equal(mine, theirs)
}

// SandboxAgentFactsOf reads the facts out of an agent status. named is whether
// the sandbox has a name of its own.
//
// Each part of the status is decoded through a local struct, and apart from
// the others. The status is whatever the sandbox's agent sent: an agent on
// either side of a schema change carries fields this server does not know, and
// a part it cannot read must not hide the rest.
func SandboxAgentFactsOf(status []byte, named bool) *SandboxAgentFacts {
	facts := &SandboxAgentFacts{}
	if len(status) == 0 {
		return facts
	}
	sessions := statusSessions(status)
	if !named {
		facts.Title, _ = programstatus.PrimaryTitleAndMsg(sessions)
	}
	facts.Program = primaryProgram(sessions)
	facts.Provisioning, facts.ProvisionFailed = provisionFacts(status)
	facts.OOMKill = reportedOOMKill(status)
	facts.PowerDown, facts.WakeAt = powerFacts(status)
	return facts
}

func statusSessions(status []byte) []byte {
	var document struct {
		Sessions json.RawMessage `json:"sessions"`
	}
	if json.Unmarshal(status, &document) != nil {
		return nil
	}
	return document.Sessions
}

// primaryProgram is the program status of the primary session, by the rule
// `discobox ls` reads it by (programstatus.PrimaryPosted). A kind is kept only
// of a blocked program, as an event reports it.
func primaryProgram(sessions []byte) *SandboxEventProgram {
	if len(sessions) == 0 {
		return nil
	}
	posted, ok := programstatus.PrimaryPosted(sessions)
	if !ok {
		return nil
	}
	program := &SandboxEventProgram{State: string(posted.State), App: posted.App}
	if posted.State == programstatus.Blocked {
		program.Kind = string(posted.Kind)
	}
	return program
}

func provisionFacts(status []byte) (provisioning, failed bool) {
	var document struct {
		Provision *struct {
			Ready bool   `json:"ready"`
			Error string `json:"error"`
		} `json:"provision"`
	}
	if json.Unmarshal(status, &document) != nil || document.Provision == nil || document.Provision.Ready {
		return false, false
	}
	return true, document.Provision.Error != ""
}

// powerFacts reads the power-down a status asks for and its earliest pending
// wake. An exit, the primary terminal's shell having exited, wins over every
// other power-down (ADR 26-11-16-372 §2). Then come a pending sleep request,
// idle while waiting on a person (ADR 26-12-02-054 §2), and idle. A sandbox
// whose power the control plane does not hold reports none of them.
func powerFacts(status []byte) (powerDown string, wakeAt *time.Time) {
	var wake struct {
		Autostop *struct {
			WakeAt *time.Time `json:"wakeAt"`
		} `json:"autostop"`
	}
	if json.Unmarshal(status, &wake) == nil && wake.Autostop != nil && wake.Autostop.WakeAt != nil {
		if at, ok := ReportedTime(*wake.Autostop.WakeAt); ok {
			wakeAt = &at
		}
	}
	var asked struct {
		Autostop *struct {
			Idle            bool            `json:"idle"`
			Blocked         bool            `json:"blocked"`
			Sleep           json.RawMessage `json:"sleep"`
			PrimaryExitedAt json.RawMessage `json:"primaryExitedAt"`
		} `json:"autostop"`
	}
	if json.Unmarshal(status, &asked) != nil || asked.Autostop == nil {
		return "", wakeAt
	}
	switch {
	case len(asked.Autostop.PrimaryExitedAt) > 0 && string(asked.Autostop.PrimaryExitedAt) != "null":
		return SandboxPowerDownExit, wakeAt
	case len(asked.Autostop.Sleep) > 0 && string(asked.Autostop.Sleep) != "null":
		return SandboxPowerDownSleep, wakeAt
	case asked.Autostop.Idle && asked.Autostop.Blocked:
		return SandboxPowerDownBlocked, wakeAt
	case asked.Autostop.Idle:
		return SandboxPowerDownIdle, wakeAt
	}
	return "", wakeAt
}

// WithoutProcessCounters is an agent status without its resources member: the
// cumulative counters of every process, which the pool agent turns into the
// rates of the resource report. Nothing reads them from a stored status, and
// they are most of its size (ADR 26-12-31-025 §2).
func WithoutProcessCounters(status RawJSON) RawJSON {
	var members map[string]json.RawMessage
	if json.Unmarshal(status, &members) != nil {
		return status
	}
	if _, ok := members["resources"]; !ok {
		return status
	}
	delete(members, "resources")
	stripped, err := json.Marshal(members)
	if err != nil {
		return status
	}
	return stripped
}
