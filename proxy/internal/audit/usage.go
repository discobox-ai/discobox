package audit

import (
	"time"

	"github.com/discobox-ai/discobox/pkg/modelusage"
)

// A record's usage state (ADR 26-12-01-953 §2). Empty is a record nothing
// declared a usage format for, or one written before this schema, which
// back-population treats as never read.
const (
	// UsageStatePending is a response on a declared route the extractor has
	// not read yet.
	UsageStatePending = "pending"
	// UsageStateRecorded is a response whose tokens were read.
	UsageStateRecorded = "recorded"
	// UsageStateNone is a response that carried no usage, such as an error,
	// or one that could not be parsed, which says why in its reason. It
	// counts as a request with no tokens.
	UsageStateNone = "none"
	// UsageStateUnavailable is a response whose recording was reclaimed, or
	// cut short, before it was read.
	UsageStateUnavailable = "unavailable"
	// UsageStateConnection is a WebSocket connection's own row once its
	// recording was read: no response itself, so never counted, while each
	// response it carried has a row of its own (WebSocketResponse).
	UsageStateConnection = "connection"
)

// UsageExtractorVersion is the version of the extractor that fills a record.
// A proxy that starts with a newer one reads again every record in retention
// an older one filled, once that record's client's routes are known (§2).
const UsageExtractorVersion = 1

// Usage is a model response's tokens on its record: an HTTP exchange's row,
// or a WebSocket response's. The columns are added nullable to a database
// written before them, whose rows read them as never read.
type Usage struct {
	State string `gorm:"index"`
	// Format is the usage format the record was read in, and Version the
	// extractor's.
	Format  string
	Version int
	// Reason is why a response could not be read.
	Reason string
	// Model is the model the response names, and ResponseID its own ID.
	Model            string
	ResponseID       string
	InputTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	OutputTokens     int64
	ReasoningTokens  int64
}

// Counts is the record's tokens.
func (u Usage) Counts() modelusage.Counts {
	return modelusage.Counts{
		Input:      u.InputTokens,
		CacheRead:  u.CacheReadTokens,
		CacheWrite: u.CacheWriteTokens,
		Output:     u.OutputTokens,
		Reasoning:  u.ReasoningTokens,
	}
}

// counted reports whether the record counts as a request in its client's
// totals: a response that was read, whether or not it carried tokens.
func (u Usage) counted() bool {
	return u.State == UsageStateRecorded || u.State == UsageStateNone
}

func (u *Usage) setCounts(c modelusage.Counts) {
	u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens, u.ReasoningTokens = c.Input, c.CacheRead, c.CacheWrite, c.Output, c.Reasoning
}

// WebSocketResponse is one model response a WebSocket connection carried, a
// row per response message that ends one (§2). A connection has many
// responses on its one row, which is written only when the connection ends,
// so each is keyed by the connection's StreamSessionID and its message's
// position in the recording instead, and the two are joined by that ID.
type WebSocketResponse struct {
	ID uint `gorm:"primaryKey"`
	// CreatedAt is when the message was observed. With ClientID it is what a
	// task's usage sums read (taskUsage).
	CreatedAt       time.Time `gorm:"index;index:idx_websocket_responses_client_created,priority:2"`
	ClientID        string    `gorm:"index;index:idx_websocket_responses_client_created,priority:1"`
	StreamSessionID string    `gorm:"uniqueIndex:idx_websocket_response_position"`
	// Position is the message's index among the recording's records.
	Position int64 `gorm:"uniqueIndex:idx_websocket_response_position"`
	Usage    Usage `gorm:"embedded;embeddedPrefix:usage_"`
	// Charge is HTTPExchange's.
	Charge int64 `gorm:"not null;default:0"`
}

// UsageRollup is one client's running total for one model (§5). It is
// updated in the transaction that changes a record's tokens, by the change,
// so it equals the sum of the records while they are kept and outlives them:
// the age sweep never touches it. A purge of the client takes it.
type UsageRollup struct {
	ClientID         string `gorm:"primaryKey"`
	Model            string `gorm:"primaryKey"`
	Requests         int64
	InputTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	OutputTokens     int64
	ReasoningTokens  int64
	UpdatedAt        time.Time
}

// UsageSeries names one client's rollup. It is generated with the client's
// first counted record, so a rollup that starts again — a pool rebuilt, its
// database lost, a purge — is a new series, never a decrease (§5).
type UsageSeries struct {
	ClientID  string `gorm:"primaryKey"`
	SeriesID  string
	CreatedAt time.Time
}

// PlanObservation is the newest plan windows a client's responses reported
// for one secret (§8). A subscription's windows are the account's, which every
// box on its login shares; they are kept per client so a sandbox-scoped read
// answers with what its own responses carried, and a pool-wide one takes the
// newest per secret.
type PlanObservation struct {
	SecretID   string `gorm:"primaryKey"`
	ClientID   string `gorm:"primaryKey"`
	ObservedAt time.Time
	// Windows is the windows as JSON (modelusage.PlanWindow).
	Windows string
}
