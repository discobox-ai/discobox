package store

import "time"

// AgentState is a small key/value table for durable sandbox-agent state that
// must survive sandbox restarts, such as whether the primary terminal has been
// launched before.
type AgentState struct {
	Key       string    `gorm:"primaryKey" json:"key"`
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (AgentState) TableName() string { return "agent_state" }

type ResourceSnapshot struct {
	ID         string    `gorm:"primaryKey" json:"id"`
	TerminalID string    `gorm:"index:idx_resource_snapshots_terminal_sampled,priority:1" json:"terminalId"`
	SampledAt  time.Time `gorm:"index:idx_resource_snapshots_terminal_sampled,priority:2" json:"sampledAt"`
	Source     string    `json:"source"`
	Data       []byte    `gorm:"type:json" json:"data"`
	CreatedAt  time.Time `gorm:"index" json:"createdAt"`
}

func (ResourceSnapshot) TableName() string { return "resource_snapshots" }

type HarnessHookLog struct {
	ID         string `gorm:"primaryKey" json:"id"`
	TerminalID string `gorm:"index:idx_harness_hook_logs_terminal_created,priority:1" json:"terminalId,omitempty"`
	Provider   string `gorm:"index" json:"provider"`
	Event      string `gorm:"index" json:"event"`
	// CanonicalEvent is Claude Code's name for what Event names, empty when
	// Claude Code has no name for it (ADR 0146 §3). Indexed because a wait
	// matches it in SQL beside Event.
	CanonicalEvent string    `gorm:"index" json:"canonicalEvent,omitempty"`
	Payload        []byte    `gorm:"type:json" json:"payload"`
	CreatedAt      time.Time `gorm:"index:idx_harness_hook_logs_terminal_created,priority:2" json:"createdAt"`
}

func (HarnessHookLog) TableName() string { return "harness_hook_logs" }

type ExecState struct {
	ExecID string `gorm:"primaryKey" json:"execId"`
	Unit   string `gorm:"index" json:"unit,omitempty"`
	// Runtime is what runs the run, shim or rex (ADR 26-12-08-817 §12). The
	// column was added after rows that predate it, which read as shim.
	Runtime string `gorm:"not null;default:shim" json:"runtime,omitempty"`
	// BlockID is a rex run's block.
	BlockID  string `json:"blockId,omitempty"`
	Status   string `gorm:"index" json:"status"`
	PID      int64  `json:"pid,omitempty"`
	ExitCode *int64 `json:"exitCode,omitempty"`
	Error    string `json:"error,omitempty"`
	// Stopped records that this run ended on request rather than on its own.
	// It is persisted because the runtime file that also carries it is on
	// tmpfs: after a reboot the record is all there is, and a stopped exec
	// must not come back as one that crashed.
	Stopped bool `json:"stopped,omitempty"`
	// Ran records that some launch of the exec ran something. A relaunch
	// clears StartedAt, so this is what says the exec has a session to resume.
	// It is never cleared, and rows that predate it read false.
	Ran        bool       `gorm:"not null;default:false" json:"ran,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	ExitedAt   *time.Time `json:"exitedAt,omitempty"`
	ObservedAt time.Time  `gorm:"index" json:"observedAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
}

func (ExecState) TableName() string { return "exec_states" }

// ExecCaller is who created an exec, as columns of its record. Every column is
// empty, or NULL on a row that predates them, where no caller was recorded.
// None is indexed: the exec listing reads every record and filters in memory.
type ExecCaller struct {
	Kind       string `json:"kind,omitempty"`
	ID         string `json:"id,omitempty"`
	User       string `json:"user,omitempty"`
	Credential string `json:"credential,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// ExecEventCaller is who caused an event, in ExecCaller's columns. The three a
// filter matches are indexed, because the events listing filters by them in
// SQL, before its limit (ADR 26-12-21-903 §5, whereCaller).
type ExecEventCaller struct {
	Kind       string `gorm:"index" json:"kind,omitempty"`
	ID         string `gorm:"index" json:"id,omitempty"`
	User       string `json:"user,omitempty"`
	Credential string `gorm:"index" json:"credential,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// ExecRecord is the durable, immutable identity/metadata of an exec, written
// once at create. systemd + the shim remain the source of truth for live state
// (ExecState); this record survives reboots (tmpfs runtime files and transient
// units do not) so metadata like harnessId/primary and the command are never lost
// — including when a shim runtime write drops the metadata field.
type ExecRecord struct {
	ExecID    string `gorm:"primaryKey" json:"execId"`
	HarnessID string `gorm:"index" json:"harnessId,omitempty"`
	Primary   bool   `json:"primary,omitempty"`
	Command   []byte `gorm:"type:json" json:"-"`
	Workdir   string `json:"workdir,omitempty"`
	TTY       bool   `json:"tty,omitempty"`
	Metadata  []byte `gorm:"type:json" json:"-"`
	// Caller is who created the exec.
	Caller    ExecCaller `gorm:"embedded;embeddedPrefix:caller_" json:"caller,omitzero"`
	CreatedAt time.Time  `json:"createdAt"`
}

func (ExecRecord) TableName() string { return "exec_records" }

type ExecEvent struct {
	ID      string `gorm:"primaryKey" json:"id"`
	ExecID  string `gorm:"index" json:"execId,omitempty"`
	Type    string `gorm:"index" json:"type"`
	Message string `json:"message,omitempty"`
	Details []byte `gorm:"type:json" json:"-"`
	// Caller is who caused the event, empty on one that reports what happened.
	Caller    ExecEventCaller `gorm:"embedded;embeddedPrefix:caller_" json:"caller,omitzero"`
	CreatedAt time.Time       `gorm:"index" json:"createdAt"`
}

func (ExecEvent) TableName() string { return "exec_events" }

// ExecLogChunk is one compressed batch of an exec's stdin/stdout/stderr
// transcript, covering roughly one AsyncLogger flush window (see
// execs.LogSink). Data holds the compressed bytes; RawSize is the
// uncompressed size, kept for observability/debugging only.
type ExecLogChunk struct {
	ID          string    `gorm:"primaryKey" json:"id"`
	ExecID      string    `gorm:"index:idx_exec_log_chunks_exec_bucket,priority:1" json:"execId"`
	BucketStart time.Time `gorm:"index:idx_exec_log_chunks_exec_bucket,priority:2;index" json:"bucketStart"`
	Codec       string    `json:"codec"`
	Data        []byte    `json:"-"`
	RawSize     int       `json:"rawSize"`
	CreatedAt   time.Time `json:"createdAt"`
}

func (ExecLogChunk) TableName() string { return "exec_log_chunks" }

// RexRun is an exec's latest run on rex (execs.RexRun). Added after the other
// tables, so a database from before it has none of its rows, and restores
// nothing.
type RexRun struct {
	ExecID        string `gorm:"primaryKey"`
	Unit          string
	BlockID       string `gorm:"index"`
	Instance      string
	Restores      bool
	Outcome       string
	UID           uint32
	GID           uint32
	Groups        []uint32 `gorm:"serializer:json"`
	Record        string
	HadRunner     bool
	RunnerStarted bool
	UpdatedAt     time.Time
}

func (RexRun) TableName() string { return "rex_runs" }
