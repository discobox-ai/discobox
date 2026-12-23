package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/x/gormdb"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/wsrecord"
)

const tracerName = "github.com/discobox-ai/discobox/proxy"

// HTTPEvent is an asynchronous audit event for an HTTP exchange.
type HTTPEvent struct {
	Context              context.Context `gorm:"-"`
	Time                 time.Time
	EnqueuedAt           time.Time
	ClientID             string
	ClientSubject        string
	ClientSerial         string
	Method               string
	URL                  string
	Host                 string
	Status               int
	Duration             time.Duration
	Blocked              bool
	BlockedReason        string
	CacheHit             bool
	CacheStored          bool
	CacheKey             string
	CacheError           string
	AppliedRuleID        string
	AppliedPattern       string
	AppliedHeaders       []string
	ForwardedURL         string
	SwappedSecretIDs     []string
	RawBindingIDs        []string
	RedactRequestHeaders []string
	RequestHeaders       http.Header
	ResponseHeaders      http.Header
	// RequestHeadersTruncated and ResponseHeadersTruncated are set by
	// RecordHTTP when it left values of that header set out of the row, past
	// the recorder's header limit (capHeaders).
	RequestHeadersTruncated  bool
	ResponseHeadersTruncated bool
	// RequestLineTruncated is set by RecordHTTP when it cut the method, the
	// URL or the forwarded URL of a blocked row (RequestLineBytes).
	RequestLineTruncated bool
	ResponseBytes        int64
	RequestBodyFile      string
	RequestBodyFormat    string
	RequestBodyBytes     int64
	RequestBodyError     string
	ResponseBodyFile     string
	ResponseBodyFormat   string
	ResponseBodyBytes    int64
	ResponseBodyError    string
	Upgrade              bool
	UpgradeType          string
	UpgradeC2SBytes      int64
	UpgradeS2CBytes      int64
	// UpgradeInspected is a WebSocket connection whose client messages were
	// read for credentials (ADR 26-11-06-442), and UpgradeC2SSentBytes what
	// of them reached the origin: UpgradeC2SBytes is what the client sent,
	// which differs where a message was swapped or refused.
	UpgradeInspected    bool
	UpgradeC2SSentBytes int64
	StreamSessionID     string
	StreamFile          string
	StreamFormat        string
	StreamDroppedChunks uint64
	StreamDroppedBytes  uint64
	// Tunnel is a passthrough CONNECT's record (ADR 26-10-31-819 §4); zero
	// on every other row.
	Tunnel Tunnel
	// UsageFormat is the usage format the client's routes give the request
	// (ADR 26-12-01-953 §3), "" when none covers it. A response row written
	// with one is pending until the extractor has read it.
	UsageFormat string
	// Admission is what the exchange was admitted with (AdmitHTTP), nil for
	// one refused before that.
	Admission *Admission `gorm:"-"`
}

// A tunnel row's phase (Tunnel.Phase).
const (
	TunnelPhaseOpen   = "open"
	TunnelPhaseClose  = "close"
	TunnelPhaseFailed = "failed"
)

// Tunnel is what the proxy sees of a CONNECT it splices unread: everything
// outside the tunnel, nothing inside it. A tunnel is two rows sharing ID, an
// open row and a close row, because a row is never updated once written:
// followers read forward by row ID and would never see the update. A dial
// that fails is one row, Phase "failed".
type Tunnel struct {
	// ID is shared by a tunnel's rows.
	ID string `gorm:"index"`
	// Phase is TunnelPhaseOpen, TunnelPhaseClose, or TunnelPhaseFailed;
	// empty on a row that is no passthrough tunnel's.
	Phase string
	// Entry is the passthrough entry the CONNECT's host matched.
	Entry string
	// DialedAddress is the address the proxy connected to: the origin's, or
	// the upstream proxy's when the tunnel went through one.
	DialedAddress string
	// UpstreamProxy is the upstream proxy the tunnel went through, redacted;
	// empty when it went direct.
	UpstreamProxy string
	// TLS is whether the client's first flight was a TLS ClientHello, and
	// ServerName, ALPN and TLSVersions what it offered, comma-joined.
	// ServerNameMismatch is a ServerName naming a host other than the
	// CONNECT's.
	TLS                bool
	ServerName         string
	ALPN               string
	TLSVersions        string
	ServerNameMismatch bool
	// C2SBytes and S2CBytes are the bytes carried each way, on the close row.
	C2SBytes int64
	S2CBytes int64
	// ClosedBy is the side whose stream ended first, "client" or "server",
	// on the close row.
	ClosedBy string
	// Error is why the dial failed, or the error that ended the tunnel.
	Error string
}

// SOCKSEvent is an asynchronous audit event for a SOCKS connect attempt.
type SOCKSEvent struct {
	Context       context.Context `gorm:"-"`
	Time          time.Time
	EnqueuedAt    time.Time
	ClientID      string
	ClientSubject string
	ClientSerial  string
	Destination   string
	Port          int
	Allowed       bool
	BlockedReason string
	// Operation is what the row records: "connect" for the SOCKS connect,
	// and on a connection whose SSH the proxy terminated, "ssh-session",
	// "ssh-host-key", "ssh-auth", "ssh-exec", "ssh-subsystem",
	// "ssh-agent-forwarding", "ssh-port-forwarding" or "ssh-request".
	Operation          string
	HostKeyFingerprint string
	SecretID           string
	BindingID          string
	// Detail is the operation's own word: the host-key record's verdict, the
	// user signed in with or an identity was offered as, or the command a
	// session ran.
	Detail string
	// ConnectionID is shared by every row about one connection.
	ConnectionID string
	// Admission is what the connect, or the SSH operation on it, was admitted
	// with (AdmitSOCKS), nil for one refused before that. The rows of one
	// connection each have their own.
	Admission *Admission `gorm:"-"`
}

// DNSEvent is an asynchronous audit event for one DNS query a sandbox asked
// of its pool (ADR 0148). Name and Type are the question; RCode and Answers
// what came back, empty when nothing did, and Error why not.
type DNSEvent struct {
	Context       context.Context `gorm:"-"`
	Time          time.Time
	EnqueuedAt    time.Time
	ClientID      string
	ClientSubject string
	ClientSerial  string
	Name          string
	Type          string
	RCode         string
	Answers       []string
	Duration      time.Duration
	Error         string
	// Admission is what the lookup was admitted with (AdmitDNS).
	Admission *Admission `gorm:"-"`
}

// HTTPExchange is the GORM model for audited HTTP exchanges.
type HTTPExchange struct {
	// ID is the row number, and on every API above this database it is written
	// as http_<number> (auditid.ExchangeID): the number is the write order a
	// cursor reads along, and the prefix is what tells a reader which trail an
	// ID names.
	ID auditid.ExchangeID `gorm:"primaryKey"`
	// CreatedAt and ClientID together are what a task's usage sums read (taskUsage):
	// one box's rows from a time on, without scanning the rest of what it
	// has in retention.
	CreatedAt      time.Time `gorm:"index:idx_http_exchanges_client_created,priority:2"`
	EnqueuedAt     time.Time
	WrittenAt      time.Time
	ClientID       string `gorm:"index;index:idx_http_exchanges_client_created,priority:1"`
	ClientSubject  string
	ClientSerial   string
	Method         string
	URL            string
	Host           string `gorm:"index"`
	Status         int
	DurationMillis int64
	DurationMicros int64
	Blocked        bool
	BlockedReason  string
	CacheHit       bool
	CacheStored    bool
	CacheKey       string
	CacheError     string
	AppliedRuleID  string
	AppliedPattern string
	AppliedHeaders string
	// ForwardedURL is where a gateway sent the request (ADR 26-10-16-470 §3);
	// URL stays what the sandbox sent. AppliedRuleID is the gateway's name,
	// AppliedPattern its match, and AppliedHeaders the headers it touched.
	ForwardedURL string
	// SwappedSecretIDs names the secrets whose values this request carried,
	// comma-joined (ADR 26-10-01-240). It never holds a sentinel: this trail
	// is kept to be read later. Unindexed: nothing queries it.
	//
	// AutoMigrate adds it to a database written before it, where those rows
	// read it as empty: nothing was recorded about their secrets.
	SwappedSecretIDs string
	// RawBindingIDs names the raw bindings whose values this request was
	// found carrying and let through on their routes, comma-joined (ADR
	// 26-10-27-840 §5); each one's secret is in SwappedSecretIDs too. Like
	// it, never a value and unindexed, and AutoMigrate adds it to a database
	// written before it, whose rows read it as empty.
	RawBindingIDs   string
	RequestHeaders  string
	ResponseHeaders string
	// RequestHeadersTruncated and ResponseHeadersTruncated are a header set
	// of which the row keeps only what fit the recorder's header limit
	// (capHeaders). AutoMigrate adds them to a database written before them,
	// whose rows read them as whole.
	RequestHeadersTruncated  bool
	ResponseHeadersTruncated bool
	// RequestLineTruncated is a blocked row that keeps only the start of a
	// method and URL longer than RequestLineBytes. AutoMigrate adds it to a
	// database written before it, whose rows read it as whole.
	RequestLineTruncated bool
	ResponseBytes        int64
	RequestBodyFile      string
	RequestBodyFormat    string
	RequestBodyBytes     int64
	RequestBodyError     string
	ResponseBodyFile     string
	ResponseBodyFormat   string
	ResponseBodyBytes    int64
	ResponseBodyError    string
	Upgrade              bool
	UpgradeType          string
	UpgradeC2SBytes      int64
	UpgradeS2CBytes      int64
	// UpgradeInspected and UpgradeC2SSentBytes are HTTPEvent's. AutoMigrate
	// adds them to a database written before them, whose rows read them as
	// not inspected.
	UpgradeInspected    bool
	UpgradeC2SSentBytes int64
	StreamSessionID     string
	StreamFile          string
	StreamFormat        string
	StreamDroppedChunks uint64
	StreamDroppedBytes  uint64
	// Tunnel is a passthrough tunnel's record. AutoMigrate adds its columns
	// to a database written before it, whose rows read them as empty.
	Tunnel Tunnel `gorm:"embedded;embeddedPrefix:tunnel_"`
	// Usage is the model response's tokens (ADR 26-12-01-953 §2), which the
	// extractor fills after the row is written. A WebSocket connection's row
	// carries none of its own: each response it carried is a
	// WebSocketResponse. AutoMigrate adds the columns to a database written
	// before them, whose rows read as never read.
	Usage Usage `gorm:"embedded;embeddedPrefix:usage_"`
	// Admitted is whether the exchange was admitted (AdmitHTTP). Blocked does
	// not say so: an admitted exchange can be refused after it sent data.
	Admitted bool `gorm:"not null;default:false"`
	// Charge is the bytes the row counts against its client's bound (ledger),
	// zero on a row an earlier release wrote.
	Charge int64 `gorm:"not null;default:0"`
}

// SOCKSConnect is the GORM model for audited SOCKS connections.
type SOCKSConnect struct {
	// ID is the row number, written as socks_<number> (auditid.SOCKSEventID)
	// on every API above the database.
	ID                 auditid.SOCKSEventID `gorm:"primaryKey"`
	CreatedAt          time.Time
	EnqueuedAt         time.Time
	WrittenAt          time.Time
	ClientID           string `gorm:"index"`
	ClientSubject      string
	ClientSerial       string
	Destination        string `gorm:"index"`
	Port               int
	Allowed            bool
	BlockedReason      string
	Operation          string
	HostKeyFingerprint string
	SecretID           string
	BindingID          string
	Detail             string
	ConnectionID       string `gorm:"index"`
	// Admitted and Charge are HTTPExchange's.
	Admitted bool  `gorm:"not null;default:false"`
	Charge   int64 `gorm:"not null;default:0"`
}

// DNSQuery is the GORM model for audited DNS queries.
type DNSQuery struct {
	// ID is the row number, written as dns_<number> (auditid.DNSQueryID) on
	// every API above this database, for the reason HTTPExchange's is.
	ID auditid.DNSQueryID `gorm:"primaryKey"`
	// CreatedAt is indexed, unlike the smaller tables': this is the trail
	// with the most rows, and a read by time would otherwise scan all of it.
	CreatedAt     time.Time `gorm:"index"`
	EnqueuedAt    time.Time
	WrittenAt     time.Time
	ClientID      string `gorm:"index"`
	ClientSubject string
	ClientSerial  string
	// Name is the name asked, lowercased and without the root's trailing dot:
	// the form a reader filters by. Bytes that are not plain text, and a dot or
	// a backslash inside a label, are escaped (dnsforward's readQuestion).
	Name  string `gorm:"index"`
	Type  string
	RCode string
	// Answers is the answer section's data — addresses, and the targets of
	// CNAMEs and the like — as a comma-joined list.
	Answers        string
	DurationMillis int64
	DurationMicros int64
	Error          string
	// Charge is HTTPExchange's.
	Charge int64 `gorm:"not null;default:0"`
}

// Recorder asynchronously persists audit events.
type Recorder struct {
	enabled bool
	db      *gorm.DB
	ch      chan any
	// dnsCh holds DNS events apart from ch, and the writer takes from it only
	// when ch is empty: a sandbox's lookups can far outnumber its requests,
	// and on one queue a flood of them would push the HTTP and SOCKS rows out
	// (ADR 0148). Each client's DNS budget in it is in clients.
	dnsCh      chan any
	dnsDropped atomic.Uint64
	// clients holds what the recorder keeps per client: its DNS budget and
	// its own drop counts, beside the pool totals in dropped and dnsDropped,
	// so a sandbox-scoped reader is answered with its own (Drops). Entries
	// go with the client's purge (PurgeClient).
	clientsMu sync.Mutex
	clients   map[string]*clientState
	done      chan struct{}
	enqueueMu sync.RWMutex
	wg        sync.WaitGroup
	streamDir string
	bodyDir   string
	// unaudited is the clients the recorder keeps nothing of: no row and no
	// spool file (ConfigureUnaudited). Set before the proxy serves and only
	// read after.
	unaudited       map[string]bool
	streamQueueSize int
	streamWg        sync.WaitGroup
	dropped         atomic.Uint64
	// refusedRequests and refusedLookups count what every client was refused
	// for its bound (Bound).
	refusedRequests atomic.Uint64
	refusedLookups  atomic.Uint64
	// ledger is what each client's rows hold of the database.
	ledger ledger
	closed atomic.Bool
	// openSpool names the spool files currently being written, so the
	// retention sweep does not reclaim one out from under a live stream, and
	// holds each one's closer, so a purge of its client can close it before
	// deleting it (PurgeClient).
	spoolMu   sync.Mutex
	openSpool map[string]io.Closer
	// budget bounds the spool trees by bytes (ADR 26-10-08-698). spoolBytes
	// is their running total, spoolLimit the budget the last pass resolved,
	// and overBudget wakes a pass when writes take the total past it.
	budget     SpoolBudget
	spoolBytes atomic.Int64
	spoolLimit atomic.Int64
	overBudget chan struct{}
	// purged is when each client was purged (PurgeClient), so the rows of its
	// exchanges that end afterwards are dropped rather than written, and a
	// repeated purge of the client is answered without waiting for the
	// writer. Only the writer changes it; purgedMu guards it because
	// PurgeClient reads it from the caller's goroutine.
	purgedMu sync.Mutex
	purged   map[string]time.Time
	// handover is set while another proxy writes this audit beside this one,
	// so each purge is recorded to be run again once it has exited
	// (BeginHandover, FinishHandover). It is set before the proxy serves and
	// cleared only on the writer, which alone reads it.
	handover atomic.Bool
	// closing ends once Close begins. A purge the writer runs stops with it,
	// between batches or by interrupting one, and so does every purge still
	// queued: a proxy closing after a drain must exit, and a purge it gave up
	// fails, unremembered, so its caller's retry reaches the proxy that took
	// over (#2314).
	closing     context.Context
	stopClosing context.CancelFunc
	// flushing ends flushBound (closeFlushBound) after Close begins. The writer writes
	// what is queued until then; past it, a batch under way is interrupted
	// and every event still queued is counted as dropped, not written, in
	// unwritten (#2314).
	flushing     context.Context
	stopFlushing context.CancelFunc
	unwritten    atomic.Uint64
	flushBound   time.Duration
	// redactor is what each client's trail is kept clean of (SetRedactor).
	redactor atomic.Pointer[func(clientID string) Redactor]
	// usage is the usage extractor's state (extract.go).
	usage *extractor
	// headerLimit is how many bytes of each header set an HTTP row keeps
	// (ConfigureHeaderLimit). Set before the proxy serves and only read after.
	headerLimit int
	// retention is how long the age sweep keeps a record (ConfigureRetention),
	// zero for no age sweep. Set before the proxy serves and only read after.
	retention time.Duration
	// pools owns the database handle db borrows. Close releases it: without
	// that the connection outlives the recorder, which on Linux merely leaks
	// and on Windows makes the database file undeletable for the life of the
	// process.
	pools *gormdb.Pools
}

// QueryOptions filters audit reads. Limit defaults to 100 and is capped at 1000.
type QueryOptions struct {
	ClientID string
	// Host keeps one destination. For HTTP, a host named without a port also
	// keeps that host at any port: a CONNECT the policy refused is recorded
	// by its authority, host:443, and a reader asking about a host means it.
	Host string
	// Since keeps rows written at or after it. Rows are written in UTC
	// (nonZeroTime), and SQLite compares times as text carrying their offset,
	// so the bound is compared in UTC too.
	Since time.Time
	// Until keeps rows written at or before it, compared in UTC as Since is.
	// It is how a reader pages back through history newest first: each page
	// is read up to the oldest row of the one before it, inclusively, so rows
	// sharing that instant are read again rather than skipped.
	Until time.Time
	// MinStatus and MaxStatus bound the response status, inclusive; zero leaves
	// that side open. HTTP reads only.
	MinStatus int
	MaxStatus int
	// Blocked selects exchanges the destination policy refused when true and
	// ones it let through when false; nil is both. HTTP reads only.
	Blocked *bool
	// Ascending returns the oldest rows first. A follower reads forward from a
	// since bound, and newest-first with a limit would drop whatever falls
	// between its last read and the newest page.
	Ascending bool
	// AfterID keeps rows written after the one a reader last read, and orders
	// by id rather than time. It is the cursor a follower should use where it
	// can: the id is the write order, which is the order rows become readable,
	// while created_at is the order they happened. The recorder stamps an
	// exchange when it ends and writes it from a queue, so a slow write lands
	// behind a faster one — and a reader paging by time either re-reads a
	// window on every poll to catch those, or loses them. Reading by id needs
	// neither.
	//
	// It takes precedence over Since, Until and Ascending: with a cursor there
	// is nothing for a time bound to add, and the write order is forward by
	// definition.
	AfterID auditid.ExchangeID
	Limit   int
}

// SOCKSQueryOptions filters SOCKS audit reads. Its fields mean what
// QueryOptions' do, AfterID included.
type SOCKSQueryOptions struct {
	// ID reads the one row with this ID, which is how a reader handed one
	// record reads it: the list is the only read this trail has.
	ID       auditid.SOCKSEventID
	ClientID string
	// Host keeps one destination host, at any port unless written host:port.
	Host  string
	Since time.Time
	Until time.Time
	// Blocked selects events that were refused or failed when true and the
	// rest when false; nil is both.
	Blocked   *bool
	Ascending bool
	AfterID   auditid.SOCKSEventID
	Limit     int
}

// DNSQueryOptions filters DNS audit reads. Its fields mean what QueryOptions'
// do, AfterID included; Name is the name asked, matched exactly.
type DNSQueryOptions struct {
	// ID reads the one row with this ID, which is how a reader handed one
	// record reads it: the list is the only read this trail has.
	ID        auditid.DNSQueryID
	ClientID  string
	Name      string
	Since     time.Time
	Until     time.Time
	Ascending bool
	AfterID   auditid.DNSQueryID
	Limit     int
}

// order is the ORDER BY for a read positioned by a row cursor (after) or read
// oldest first (ascending). id breaks ties between rows written in the same
// instant, so a reader paging forward sees a stable sequence.
func order(after uint64, ascending bool) string {
	if after > 0 {
		// Write order, which is what a cursor reads along. It is also the
		// primary key, so this is the one read here that needs no index.
		return "id ASC"
	}
	if ascending {
		return "created_at ASC, id ASC"
	}
	return "created_at DESC, id DESC"
}

// ConfigureStreamSpool sets the directory used for raw upgraded-stream spool files.
func (r *Recorder) ConfigureStreamSpool(dir string, queueSize int) {
	if r == nil {
		return
	}
	r.streamDir = dir
	r.streamQueueSize = queueSize
}

// ConfigureBodySpool sets the directory used for raw HTTP body spool files.
func (r *Recorder) ConfigureBodySpool(dir string) {
	if r == nil {
		return
	}
	r.bodyDir = dir
}

// ConfigureRetention sets how long the age sweep keeps a record, zero for no
// age sweep. The usage extractor reads nothing older again (readRecording).
func (r *Recorder) ConfigureRetention(retention time.Duration) {
	if r == nil {
		return
	}
	r.retention = retention
}

// retainedFrom is the oldest a record the age sweep has not taken can be;
// zero when nothing is swept by age.
func (r *Recorder) retainedFrom() time.Time {
	if r.retention <= 0 {
		return time.Time{}
	}
	return time.Now().Add(-r.retention)
}

// ConfigureUnaudited sets the clients whose traffic is kept out of the trail
// altogether. A client ID is the proxy's reading of the certificate the client
// presented, never anything the request says, so no other client can claim
// one of these to go unrecorded.
func (r *Recorder) ConfigureUnaudited(clientIDs []string) {
	if r == nil {
		return
	}
	r.unaudited = make(map[string]bool, len(clientIDs))
	for _, id := range clientIDs {
		r.unaudited[id] = true
	}
}

// records reports whether clientID's traffic is kept in the trail.
func (r *Recorder) records(clientID string) bool {
	return r != nil && r.enabled && !r.unaudited[clientID]
}

// BeginUpgradeStream starts asynchronous raw upgraded-stream spooling.
//
// usageFormat is the usage format the connection's route gives it, "" for
// none: each message its server sends that could end a response is handed to
// the usage extractor as it is written (ADR 26-12-01-953 §2).
func (r *Recorder) BeginUpgradeStream(clientID, upgradeType, extensions, usageFormat string) (*StreamRecord, *StreamSession, error) {
	if !r.records(clientID) || r.streamDir == "" {
		return nil, nil, nil
	}
	record, session, err := beginUpgradeStream(r.streamDir, clientID, upgradeType, extensions, r.streamQueueSize, &r.streamWg)
	if err != nil || record == nil {
		return record, session, err
	}
	if redactor := r.redactorFor(clientID); redactor != nil {
		session.patterns = redactor.Patterns()
	}
	session.onClose = r.trackSpool(record.File, session)
	session.onWrite = r.addSpoolBytes
	if usageFormat != "" && session.websocket {
		sessionID := record.SessionID
		session.onMessage = func(position int64, message wsrecord.Record) {
			if message.Direction == wsrecord.ServerToClient {
				r.offerMessage(usageMessage{clientID: clientID, sessionID: sessionID, format: usageFormat, position: position, record: message})
			}
		}
	}
	go session.run()
	return record, session, nil
}

// BeginBody starts a raw HTTP body spool file.
func (r *Recorder) BeginBody(clientID, kind string) (*BodyRecord, *BodySpool, error) {
	if !r.records(clientID) || r.bodyDir == "" {
		return nil, nil, nil
	}
	record, spool, err := BeginBody(r.bodyDir, clientID, kind)
	if err != nil || record == nil {
		return record, spool, err
	}
	spool.redaction = newSpoolRedaction(r.redactorFor(clientID))
	spool.onClose = r.trackSpool(record.File, spool)
	spool.onWrite = r.addSpoolBytes
	return record, spool, nil
}

// Open creates the audit store and starts its background writer.
func Open(ctx context.Context, dsn string, queueSize int, enabled bool) (*Recorder, error) {
	if !enabled {
		return &Recorder{enabled: false}, nil
	}
	if queueSize <= 0 {
		queueSize = 16384
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		return nil, err
	}
	// Only adding what this schema has: a proxy draining beside this one
	// (ADR 26-11-26-536 §3) still writes with its own, so what this one
	// retires is dropped later (DropRetiredColumns).
	if err := pools.Write.WithContext(ctx).AutoMigrate(&HTTPExchange{}, &SOCKSConnect{}, &DNSQuery{}, &HandoverPurge{},
		&WebSocketResponse{}, &UsageRollup{}, &UsageSeries{}, &PlanObservation{}); err != nil {
		_ = pools.Close()
		return nil, err
	}
	closing, stopClosing := context.WithCancel(context.Background())
	flushing, stopFlushing := context.WithCancel(context.Background())
	r := &Recorder{
		enabled:      true,
		closing:      closing,
		stopClosing:  stopClosing,
		flushing:     flushing,
		stopFlushing: stopFlushing,
		flushBound:   closeFlushBound,
		headerLimit:  DefaultHeaderBytes,
		overBudget:   make(chan struct{}, 1),
		db:           pools.Write,
		pools:        pools,
		ch:           make(chan any, queueSize),
		dnsCh:        make(chan any, queueSize),
		done:         make(chan struct{}),
		usage:        newExtractor(),
	}
	if err := r.openLedger(ctx); err != nil {
		_ = pools.Close()
		return nil, err
	}
	r.wg.Add(2)
	go r.run()
	go r.loadLedger(closing)
	return r, nil
}

// RecordHTTP queues an HTTP audit event without blocking on SQLite. It is
// shaped here, all of it (shapeHTTP), so that the queue holds no value the row
// will not. A row of an admitted exchange takes its room from the admission. One
// refused before that must fit its share of the client's bound, or is dropped
// and counted.
func (r *Recorder) RecordHTTP(event HTTPEvent) {
	if !r.records(event.ClientID) {
		return
	}
	if event.EnqueuedAt.IsZero() {
		event.EnqueuedAt = time.Now().UTC()
	}
	model := httpRow(r.shapeHTTP(event))
	row := &auditRow{ctx: event.Context, clientID: event.ClientID, table: httpTable, kind: rowRefused, model: model, size: httpFootprint(model)}
	// Traffic that went out is never dropped for the bound, so a row that is
	// not blocked counts as admitted whatever it carries.
	if event.Admission != nil || !event.Blocked {
		row.kind, model.Admitted = rowSent, true
	}
	r.record(row, event.Admission, event.ClientSubject, event.ClientSerial)
}

// record reserves an HTTP or SOCKS row's room and queues it.
func (r *Recorder) record(row *auditRow, admission *Admission, subject, serial string) {
	need := row.size.ceiling()
	switch {
	case admission != nil:
		admission.take(need)
	case row.kind == rowSent:
		r.ledger.force(row.clientID, rowSent, need)
	case !r.ledger.reserve(row.clientID, row.kind, need):
		r.dropped.Add(1)
		r.client(row.clientID).dropped.Add(1)
		r.writeNotice(row.clientID, subject, serial, noticeRefusedRows)
		return
	}
	row.reserved = need
	r.enqueue(row)
}

// DNS audit budget per sandbox: a sustained rate and a burst above it. Past
// it a sandbox's own lookups are dropped from the trail and counted, rather
// than spending the queue every sandbox's lookups share.
const (
	dnsAuditRate  = 50
	dnsAuditBurst = 500
)

// RecordDNS queues a DNS audit event without blocking on SQLite. A sandbox's
// lookups are the busiest trail there is, which is exactly why this must never
// wait: they have a queue of their own, written only when the HTTP and SOCKS
// queue is empty, and each sandbox a budget in it. An event over either is
// dropped and counted.
func (r *Recorder) RecordDNS(event DNSEvent) {
	if !r.records(event.ClientID) {
		return
	}
	if event.EnqueuedAt.IsZero() {
		event.EnqueuedAt = time.Now().UTC()
	}
	client := r.client(event.ClientID)
	if client.dnsLimit.Allow() {
		model := dnsRow(event)
		row := &auditRow{ctx: event.Context, clientID: event.ClientID, table: dnsTable, kind: rowDNS, model: model, size: footprintOf(model)}
		need := row.size.ceiling()
		fits := true
		if event.Admission != nil {
			event.Admission.take(need)
		} else {
			fits = r.ledger.reserve(event.ClientID, rowDNS, need)
		}
		if fits {
			row.reserved = need
			if r.enqueueOn(r.dnsCh, row) {
				return
			}
			r.discard(row)
		}
	}
	r.dnsDropped.Add(1)
	client.dnsDropped.Add(1)
}

// clientState is one client's DNS audit budget, the slots it holds in the
// HTTP and SOCKS queue, and its own drop counts.
type clientState struct {
	dnsLimit *rate.Limiter
	// queued is the HTTP and SOCKS events of the client's in the queue now:
	// taken by hold, given back as the writer takes each (take).
	queued     atomic.Int64
	dropped    atomic.Uint64
	dnsDropped atomic.Uint64
	// refusedRequests and refusedLookups are Recorder's, for this client.
	refusedRequests atomic.Uint64
	refusedLookups  atomic.Uint64
}

// hold takes one of queue's slots for the client, if it holds fewer than are
// free. That is each client's budget in the queue every client shares: alone a
// client can fill half of it, k clients flooding it at once a share of
// 1/(k+1) each, and a client holding none always finds a slot free. A client
// past its budget loses its own events, never another client's (#2567). There
// is no rate to tune, and nothing is dropped while the queue has room for it.
func (c *clientState) hold(queue chan any) bool {
	for {
		held := c.queued.Load()
		if held >= int64(cap(queue)-len(queue)) {
			return false
		}
		if c.queued.CompareAndSwap(held, held+1) {
			return true
		}
	}
}

// heldEvent is an HTTP or SOCKS event in the queue, with the client whose slot
// it holds. The writer gives the slot back as it takes the event (take), to
// the client state the slot was taken from: a purge drops the client's entry
// while events of its may still be queued.
type heldEvent struct {
	event  any
	client *clientState
}

func (r *Recorder) client(clientID string) *clientState {
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	if r.clients == nil {
		r.clients = map[string]*clientState{}
	}
	client, ok := r.clients[clientID]
	if !ok {
		client = &clientState{dnsLimit: rate.NewLimiter(dnsAuditRate, dnsAuditBurst)}
		r.clients[clientID] = client
	}
	return client
}

// RecordSOCKS queues a SOCKS audit event without blocking on SQLite.
func (r *Recorder) RecordSOCKS(event SOCKSEvent) {
	if !r.records(event.ClientID) {
		return
	}
	if event.EnqueuedAt.IsZero() {
		event.EnqueuedAt = time.Now().UTC()
	}
	model := socksRow(redactSOCKS(event, r.redactorFor(event.ClientID)))
	row := &auditRow{ctx: event.Context, clientID: event.ClientID, table: socksTable, kind: rowRefused, model: model, size: footprintOf(model)}
	if event.Admission != nil || event.Allowed {
		row.kind, model.Admitted = rowSent, true
	}
	r.record(row, event.Admission, event.ClientSubject, event.ClientSerial)
}

// Drops counts the audit events dropped rather than written.
type Drops struct {
	// Dropped is HTTP and SOCKS events, dropped because their client held its
	// whole budget of the queue they share (clientState.hold), the queue was
	// full, the recorder closed, the database would not take their row, or
	// their request was refused and refused requests' share of the client's
	// bound was full. It also counts WebSocket responses past their share. A
	// client's own count is its events alone: another client's flood drops
	// only that client's.
	Dropped uint64 `json:"dropped"`
	// DNSDropped is lookups, dropped over a sandbox's budget, a full DNS
	// queue, or a row the database would not take.
	DNSDropped uint64 `json:"dnsDropped"`
}

// Drops returns clientID's own drop counts, or the pool's totals across every
// client when clientID is empty. A client the recorder has never dropped or
// budgeted anything for, or has since purged, has none.
func (r *Recorder) Drops(clientID string) Drops {
	if r == nil {
		return Drops{}
	}
	if clientID == "" {
		return Drops{Dropped: r.dropped.Load(), DNSDropped: r.dnsDropped.Load()}
	}
	r.clientsMu.Lock()
	client := r.clients[clientID]
	r.clientsMu.Unlock()
	if client == nil {
		return Drops{}
	}
	return Drops{Dropped: client.dropped.Load(), DNSDropped: client.dnsDropped.Load()}
}

// ListHTTP returns recent HTTP audit exchanges, newest first unless opts say
// otherwise.
func (r *Recorder) ListHTTP(ctx context.Context, opts QueryOptions) ([]HTTPExchange, error) {
	if r == nil || !r.enabled {
		return nil, nil
	}
	var rows []HTTPExchange
	query := applyHTTPQueryOptions(r.db.WithContext(contextOrBackground(ctx)).Model(&HTTPExchange{}), opts)
	if err := query.Order(order(uint64(opts.AfterID), opts.Ascending)).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListSOCKS returns recent SOCKS and SSH audit rows, newest first unless opts
// say otherwise.
func (r *Recorder) ListSOCKS(ctx context.Context, opts SOCKSQueryOptions) ([]SOCKSConnect, error) {
	if r == nil || !r.enabled {
		return nil, nil
	}
	var rows []SOCKSConnect
	query := applySOCKSQueryOptions(r.db.WithContext(contextOrBackground(ctx)).Model(&SOCKSConnect{}), opts)
	if err := query.Order(order(uint64(opts.AfterID), opts.Ascending)).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListDNS returns DNS audit rows, newest first unless opts say otherwise.
func (r *Recorder) ListDNS(ctx context.Context, opts DNSQueryOptions) ([]DNSQuery, error) {
	if r == nil || !r.enabled {
		return nil, nil
	}
	var rows []DNSQuery
	query := applyCursor(r.db.WithContext(contextOrBackground(ctx)).Model(&DNSQuery{}), uint64(opts.AfterID), opts.Since, opts.Until)
	if opts.ClientID != "" {
		query = query.Where("client_id = ?", opts.ClientID)
	}
	if opts.Name != "" {
		query = query.Where("name = ?", opts.Name)
	}
	if opts.ID > 0 {
		query = query.Where("id = ?", opts.ID)
	}
	if err := query.Order(order(uint64(opts.AfterID), opts.Ascending)).Limit(queryLimit(opts.Limit)).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// GetHTTP returns one HTTP audit row scoped to clientID, or to no client when
// clientID is empty.
func (r *Recorder) GetHTTP(ctx context.Context, id auditid.ExchangeID, clientID string) (HTTPExchange, error) {
	if r == nil || !r.enabled {
		return HTTPExchange{}, gorm.ErrRecordNotFound
	}
	var row HTTPExchange
	query := r.db.WithContext(contextOrBackground(ctx)).Model(&HTTPExchange{}).Where("id = ?", id)
	if clientID != "" {
		query = query.Where("client_id = ?", clientID)
	}
	if err := query.First(&row).Error; err != nil {
		return HTTPExchange{}, err
	}
	return row, nil
}

// OpenStream opens the raw upgraded-stream spool file for row.
func (r *Recorder) OpenStream(row HTTPExchange) (*OpenedSpool, error) {
	if r == nil || !r.enabled || r.streamDir == "" {
		return nil, os.ErrNotExist
	}
	if row.StreamFile == "" {
		return nil, os.ErrNotExist
	}
	return openSpool(r.streamDir, row.StreamFile, "stream")
}

// OpenBody opens a request or response body spool file for row. A response
// body recorded by reference to the response cache (BodyFormatCache) is not
// here: the cache is the proxy's, and it resolves that reference itself.
func (r *Recorder) OpenBody(row HTTPExchange, kind string) (*OpenedSpool, error) {
	if r == nil || !r.enabled || r.bodyDir == "" {
		return nil, os.ErrNotExist
	}
	bodyFile := row.RequestBodyFile
	if kind == BodyKindResponse {
		bodyFile = row.ResponseBodyFile
	} else if kind != BodyKindRequest {
		return nil, os.ErrNotExist
	}
	if bodyFile == "" {
		return nil, os.ErrNotExist
	}
	opened, err := openSpool(r.bodyDir, bodyFile, "body")
	if err != nil || opened.TruncatedFrom > 0 {
		return opened, err
	}
	// The row recorded every byte the spool took, so a shorter file was cut
	// even if its marker was lost, as ADR 26-10-08-698 §6 has it.
	recorded := row.RequestBodyBytes
	if kind == BodyKindResponse {
		recorded = row.ResponseBodyBytes
	}
	if info, statErr := opened.Stat(); statErr == nil && info.Size() < recorded {
		opened.TruncatedFrom = recorded
	}
	return opened, nil
}

// closeFlushBound bounds how long Close writes out the events still queued,
// and the upgraded streams' spools still being written.
// A proxy closing after its drain shares the write lock with the proxy that
// took over, and on a slow disk a full queue took it hours to write, holding
// that lock in turns with the successor all the while (#2314). What is left
// past the bound is counted as dropped, as a full queue's events are.
const closeFlushBound = 30 * time.Second

// Close writes out queued events, and waits for the upgraded streams' spools,
// for up to closeFlushBound in all (flushing), and gives up the purges still
// queued or under way (closing). It reports what it gave up as an error: the
// drop counts it adds the events to end with the process, and a stream spool
// left past the bound stays as far as it was written, as after a crash.
func (r *Recorder) Close() error {
	if r == nil || !r.enabled {
		return nil
	}
	// The extractor first: its changes go through the writer, which must
	// still be there to apply them. A record it has not read stays pending
	// for the next proxy's pass.
	r.StopUsage()
	if r.closed.Swap(true) {
		return nil
	}
	r.stopClosing()
	bound := time.AfterFunc(r.flushBound, r.stopFlushing)
	defer bound.Stop()
	defer r.stopFlushing()
	r.enqueueMu.Lock()
	close(r.ch)
	close(r.dnsCh)
	r.enqueueMu.Unlock()
	// Watched from before the queue's flush, so streams that ended while it
	// ran are seen as ended when it uses up the bound.
	streamed := make(chan struct{})
	go func() {
		r.streamWg.Wait()
		close(streamed)
	}()
	r.wg.Wait()
	var errs []error
	select {
	case <-streamed:
	case <-r.flushing.Done():
		select {
		case <-streamed:
		default:
			errs = append(errs, fmt.Errorf("audit: upgraded-stream spools still being written %s after closing, left as written", r.flushBound))
		}
	}
	if n := r.unwritten.Load(); n > 0 {
		errs = append(errs, fmt.Errorf("audit: %d queued events not written within %s of closing, counted as dropped", n, r.flushBound))
	}
	if r.pools != nil {
		errs = append(errs, r.pools.Close())
	}
	return errors.Join(errs...)
}

// enqueue queues an HTTP or SOCKS row within its client's budget in the queue
// (clientState.hold), counting it against the pool and the client when it is
// dropped: over the budget, or with the queue full or the recorder closed.
func (r *Recorder) enqueue(row *auditRow) {
	client := r.client(row.clientID)
	if client.hold(r.ch) {
		if r.enqueueOn(r.ch, heldEvent{event: row, client: client}) {
			return
		}
		client.queued.Add(-1)
	} else {
		_, span := tracer().Start(eventContext(row), "proxy.audit.enqueue")
		span.SetAttributes(attribute.Bool("proxy.audit.enqueued", false))
		span.SetStatus(codes.Error, "client over its audit queue budget")
		span.End()
	}
	r.discard(row)
	r.dropped.Add(1)
	client.dropped.Add(1)
}

// enqueueOn queues event on ch without waiting, and reports whether it was
// queued. A disabled recorder takes nothing and drops nothing.
func (r *Recorder) enqueueOn(ch chan any, event any) bool {
	if r == nil || !r.enabled {
		return true
	}
	_, span := tracer().Start(eventContext(event), "proxy.audit.enqueue")
	defer span.End()
	r.enqueueMu.RLock()
	defer r.enqueueMu.RUnlock()
	if r.closed.Load() {
		span.SetAttributes(attribute.Bool("proxy.audit.enqueued", false))
		span.SetStatus(codes.Error, "audit recorder closed")
		return false
	}
	select {
	case ch <- event:
		span.SetAttributes(attribute.Bool("proxy.audit.enqueued", true))
		return true
	default:
		span.SetAttributes(attribute.Bool("proxy.audit.enqueued", false))
		span.SetStatus(codes.Error, "audit queue full")
		return false
	}
}

// writeBatchMax bounds the rows the writer commits in one transaction. It
// holds the database's write lock for that long, against another proxy of
// the same pool during a handover; a few hundred rows is a few milliseconds
// on any disk, and the queue a batch is taken from is far longer.
const writeBatchMax = 256

// run is the recorder's one writer. It takes everything queued and writes the
// rows in one transaction per batch, in queue order, so a burst costs one
// commit, and one wait for the write lock, rather than one per row (#2263). A
// purge, the end of a handover, or the usage extractor's change (usageWrite)
// is a barrier: the rows queued before it are committed first, and it runs
// before anything queued after it. A usage change has its own transaction, so
// one that fails rolls back no row, and it may add the responses of a
// connection whose own row was among those committed before it.
func (r *Recorder) run() {
	defer r.wg.Done()
	defer close(r.done)
	ch, dns := r.ch, r.dnsCh
	var rows []*auditRow
	for ch != nil || dns != nil {
		event, ok := r.take(&ch, &dns, len(rows) == 0)
		if !ok {
			// Nothing more is waiting: commit what has been gathered.
			rows = r.writeRows(rows)
			continue
		}
		switch e := event.(type) {
		case purgeRequest:
			rows = r.writeRows(rows)
			r.purge(e)
			continue
		case handoverEnd:
			rows = r.writeRows(rows)
			r.endHandover(e)
			continue
		}
		if r.dropPurged(event) {
			continue
		}
		// The extractor's change to records already written runs in its own
		// transaction, after the rows gathered before it: it may add the
		// responses of a connection whose own row is among them.
		if write, ok := event.(usageWrite); ok {
			rows = r.writeRows(rows)
			r.applyUsage(write)
			continue
		}
		if row, ok := event.(*auditRow); ok {
			rows = append(rows, row)
		}
		if len(rows) >= writeBatchMax {
			rows = r.writeRows(rows)
		}
	}
	r.writeRows(rows)
}

// take returns the next queued event: HTTP and SOCKS first, whenever there
// are any, so a DNS event is taken only when their queue is empty and an HTTP
// or SOCKS event never waits behind more than one lookup. It waits for one
// only when wait is set;
// otherwise it reports false when nothing is queued. A closed queue reads as
// nil and drops out, and with both closed take reports false.
func (r *Recorder) take(ch, dns *chan any, wait bool) (any, bool) {
	for *ch != nil || *dns != nil {
		select {
		case event, ok := <-*ch:
			if !ok {
				*ch = nil
				continue
			}
			return release(event), true
		default:
		}
		if !wait {
			select {
			case event, ok := <-*dns:
				if !ok {
					*dns = nil
					continue
				}
				return event, true
			default:
				return nil, false
			}
		}
		select {
		case event, ok := <-*ch:
			if !ok {
				*ch = nil
				continue
			}
			return release(event), true
		case event, ok := <-*dns:
			if !ok {
				*dns = nil
				continue
			}
			return event, true
		}
	}
	return nil, false
}

// release gives back the queue slot an event taken from the HTTP and SOCKS
// queue held for its client, and returns the event itself. A purge, a
// handover's end or a usage change held none.
func release(event any) any {
	held, ok := event.(heldEvent)
	if !ok {
		return event
	}
	held.client.queued.Add(-1)
	return held.event
}

// writeBatchAttempts bounds how often the writer tries a batch the database
// would not start or commit: each attempt waits out the database's busy
// timeout for its write lock, which another proxy of the pool can hold.
const writeBatchAttempts = 3

// writeRows writes rows, in order, in one transaction, and returns rows
// emptied for the next batch.
//
// A batch that could not take the write lock or commit is tried again whole,
// up to writeBatchAttempts, so a lock held past the busy timeout costs a few
// waits per batch, never one per row. A row the database refuses inside the
// transaction sends the batch back a row at a time, so that row loses only
// itself. A row never written either way is counted as dropped (Drops).
// Once a closing recorder's flush bound has passed (flushing), a batch under
// way is interrupted and nothing more is tried: every row is counted as
// dropped, and as unwritten.
func (r *Recorder) writeRows(rows []*auditRow) []*auditRow {
	if len(rows) == 0 {
		return rows
	}
	_, span := tracer().Start(context.Background(), "proxy.audit.commit", trace.WithAttributes(attribute.Int("proxy.audit.rows", len(rows))))
	defer span.End()
	var err error
	var pending []usageJob
	refused := false
	for attempt := 1; attempt <= writeBatchAttempts && !refused && r.flushing.Err() == nil; attempt++ {
		pending = pending[:0]
		err = r.settle(r.flushing, func(tx *gorm.DB, s *settlement) error {
			for _, row := range rows {
				if err := r.insert(tx, s, row, &pending); err != nil {
					refused = true
					return err
				}
			}
			return nil
		})
		if err == nil {
			r.offerUsage(pending)
			clear(rows)
			return rows[:0]
		}
		span.SetAttributes(attribute.Int("proxy.audit.attempts", attempt))
	}
	if r.flushing.Err() != nil {
		span.SetAttributes(attribute.Bool("proxy.audit.unwritten", true))
		r.unwritten.Add(uint64(len(rows)))
		for _, row := range rows {
			r.lost(row)
		}
		clear(rows)
		return rows[:0]
	}
	recordError(span, err)
	if refused {
		span.SetAttributes(attribute.Bool("proxy.audit.rows_one_by_one", true))
		pending = pending[:0]
		for _, row := range rows {
			read := len(pending)
			if r.settle(r.flushing, func(tx *gorm.DB, s *settlement) error { return r.insert(tx, s, row, &pending) }) != nil {
				pending = pending[:read]
				r.lost(row)
				if r.flushing.Err() != nil {
					r.unwritten.Add(1)
				}
			}
		}
		r.offerUsage(pending)
	} else {
		for _, row := range rows {
			r.lost(row)
		}
	}
	clear(rows)
	return rows[:0]
}

// offerUsage queues the usage reads of rows now committed. One that does not
// fit stays pending for the extractor's next pass.
func (r *Recorder) offerUsage(jobs []usageJob) {
	for _, job := range jobs {
		r.usage.offer(job)
	}
}

// lost counts a row the database never took as dropped, against the pool and
// its client, as a full queue's are.
func (r *Recorder) lost(row *auditRow) {
	r.discard(row)
	if row.kind == rowDNS {
		r.dnsDropped.Add(1)
		r.client(row.clientID).dnsDropped.Add(1)
		return
	}
	r.dropped.Add(1)
	r.client(row.clientID).dropped.Add(1)
}

// insert writes one HTTP, SOCKS or DNS row in s's transaction, charged for what
// it adds to the file. An HTTP row a provider's response left pending a usage
// read adds its read to pending, which the caller queues once the row is
// committed.
func (r *Recorder) insert(tx *gorm.DB, s *settlement, row *auditRow, pending *[]usageJob) error {
	_, span := tracer().Start(eventContext(row), "proxy.audit.write")
	defer span.End()
	var err error
	var id, charge int64
	writtenAt := time.Now().UTC()
	switch model := row.model.(type) {
	case *HTTPExchange:
		span.SetAttributes(attribute.String("proxy.audit.type", "http"))
		inserted := *model
		charge = s.charge(row.table, row.size, inserted.Usage.State == UsageStatePending)
		inserted.WrittenAt, inserted.Charge = writtenAt, charge
		err = tx.Create(&inserted).Error
		id = int64(inserted.ID)
		if err == nil && inserted.Usage.State == UsageStatePending {
			// Queued for reading once the row is committed: a batch
			// that never commits never writes it.
			*pending = append(*pending, usageJob{exchange: inserted.ID})
		}
	case *SOCKSConnect:
		span.SetAttributes(attribute.String("proxy.audit.type", "socks"))
		inserted := *model
		charge = s.charge(row.table, row.size, false)
		inserted.WrittenAt, inserted.Charge = writtenAt, charge
		err = tx.Create(&inserted).Error
		id = int64(inserted.ID)
	case *DNSQuery:
		span.SetAttributes(attribute.String("proxy.audit.type", "dns"))
		inserted := *model
		charge = s.charge(row.table, row.size, false)
		inserted.WrittenAt, inserted.Charge = writtenAt, charge
		err = tx.Create(&inserted).Error
		id = int64(inserted.ID)
	}
	if err != nil {
		recordError(span, err)
		return err
	}
	s.tables[row.table].cursor = max(s.tables[row.table].cursor, id)
	s.add(row.clientID, row.kind, charge)
	s.rows = append(s.rows, row)
	return nil
}

// httpRow is a shaped event's row (shapeHTTP). The writer adds when it was
// written and its charge.
func httpRow(e HTTPEvent) *HTTPExchange {
	return &HTTPExchange{
		CreatedAt:                nonZeroTime(e.Time),
		EnqueuedAt:               nonZeroTime(e.EnqueuedAt),
		ClientID:                 e.ClientID,
		ClientSubject:            e.ClientSubject,
		ClientSerial:             e.ClientSerial,
		Method:                   e.Method,
		URL:                      e.URL,
		Host:                     e.Host,
		Status:                   e.Status,
		DurationMillis:           e.Duration.Milliseconds(),
		DurationMicros:           e.Duration.Microseconds(),
		Blocked:                  e.Blocked,
		BlockedReason:            e.BlockedReason,
		CacheHit:                 e.CacheHit,
		CacheStored:              e.CacheStored,
		CacheKey:                 e.CacheKey,
		CacheError:               e.CacheError,
		AppliedRuleID:            e.AppliedRuleID,
		AppliedPattern:           e.AppliedPattern,
		AppliedHeaders:           strings.Join(e.AppliedHeaders, ","),
		ForwardedURL:             e.ForwardedURL,
		SwappedSecretIDs:         strings.Join(e.SwappedSecretIDs, ","),
		RawBindingIDs:            strings.Join(e.RawBindingIDs, ","),
		RequestHeaders:           marshalHeaders(e.RequestHeaders),
		ResponseHeaders:          marshalHeaders(e.ResponseHeaders),
		RequestHeadersTruncated:  e.RequestHeadersTruncated,
		ResponseHeadersTruncated: e.ResponseHeadersTruncated,
		RequestLineTruncated:     e.RequestLineTruncated,
		ResponseBytes:            e.ResponseBytes,
		RequestBodyFile:          e.RequestBodyFile,
		RequestBodyFormat:        e.RequestBodyFormat,
		RequestBodyBytes:         e.RequestBodyBytes,
		RequestBodyError:         e.RequestBodyError,
		ResponseBodyFile:         e.ResponseBodyFile,
		ResponseBodyFormat:       e.ResponseBodyFormat,
		ResponseBodyBytes:        e.ResponseBodyBytes,
		ResponseBodyError:        e.ResponseBodyError,
		Upgrade:                  e.Upgrade,
		UpgradeType:              e.UpgradeType,
		UpgradeC2SBytes:          e.UpgradeC2SBytes,
		UpgradeS2CBytes:          e.UpgradeS2CBytes,
		UpgradeInspected:         e.UpgradeInspected,
		UpgradeC2SSentBytes:      e.UpgradeC2SSentBytes,
		StreamSessionID:          e.StreamSessionID,
		StreamFile:               e.StreamFile,
		StreamFormat:             e.StreamFormat,
		StreamDroppedChunks:      e.StreamDroppedChunks,
		StreamDroppedBytes:       e.StreamDroppedBytes,
		Tunnel:                   e.Tunnel,
		Usage:                    pendingUsage(e),
	}
}

// socksRow is a redacted event's row. An admitted event's Detail is kept whole: it
// is the command or the user name the remote was sent, and its admission reserved
// room for all of it. One SSH packet holds it, so it is at most 256 KiB. A
// refused event's Detail is cut to a limit. It was not sent, except the user name
// on the row of a key that was not offered, which the connection's admitted
// "ssh-session" row keeps whole.
func socksRow(e SOCKSEvent) *SOCKSConnect {
	detail := e.Detail
	if e.Admission == nil && !e.Allowed {
		detail = cutText(detail, reasonTextBytes)
	}
	return &SOCKSConnect{
		CreatedAt:          nonZeroTime(e.Time),
		EnqueuedAt:         nonZeroTime(e.EnqueuedAt),
		ClientID:           e.ClientID,
		ClientSubject:      e.ClientSubject,
		ClientSerial:       e.ClientSerial,
		Destination:        cutText(e.Destination, hostTextBytes),
		Port:               e.Port,
		Allowed:            e.Allowed,
		BlockedReason:      cutText(e.BlockedReason, reasonTextBytes),
		Operation:          e.Operation,
		HostKeyFingerprint: e.HostKeyFingerprint,
		SecretID:           e.SecretID,
		BindingID:          e.BindingID,
		Detail:             detail,
		ConnectionID:       e.ConnectionID,
	}
}

func dnsRow(e DNSEvent) *DNSQuery {
	return &DNSQuery{
		CreatedAt:      nonZeroTime(e.Time),
		EnqueuedAt:     nonZeroTime(e.EnqueuedAt),
		ClientID:       e.ClientID,
		ClientSubject:  e.ClientSubject,
		ClientSerial:   e.ClientSerial,
		Name:           cutText(e.Name, hostTextBytes),
		Type:           cutText(e.Type, nameTextBytes),
		RCode:          cutText(e.RCode, nameTextBytes),
		Answers:        joinWithin(e.Answers, answersTextBytes),
		DurationMillis: e.Duration.Milliseconds(),
		DurationMicros: e.Duration.Microseconds(),
		Error:          cutText(e.Error, errorTextBytes),
	}
}

// pendingUsage is a new row's usage: pending, in the format its route gives
// it, for a response a provider sent; nothing for any other row.
func pendingUsage(e HTTPEvent) Usage {
	// An upgrade an inspection ended still carried what it carried before.
	if e.UsageFormat == "" || e.Status == 0 || (e.Blocked && !e.Upgrade) {
		return Usage{}
	}
	return Usage{State: UsageStatePending, Format: e.UsageFormat}
}

func tracer() trace.Tracer {
	return otel.Tracer(tracerName)
}

func eventContext(event any) context.Context {
	switch e := event.(type) {
	case heldEvent:
		return eventContext(e.event)
	case *auditRow:
		if e.ctx != nil {
			return e.ctx
		}
	}
	return context.Background()
}

func recordError(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

func nonZeroTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// marshalHeaders is a header set as a row stores it. It was redacted, and
// cut to the header limit, when it was recorded (RecordHTTP).
func marshalHeaders(headers http.Header) string {
	if headers == nil {
		headers = http.Header{}
	}
	data, err := json.Marshal(headers)
	if err != nil {
		return "{}"
	}
	return string(data)
}

func applyHTTPQueryOptions(query *gorm.DB, opts QueryOptions) *gorm.DB {
	query = applyCursor(query, uint64(opts.AfterID), opts.Since, opts.Until)
	if opts.ClientID != "" {
		query = query.Where("client_id = ?", opts.ClientID)
	}
	if opts.Host != "" {
		if _, _, err := net.SplitHostPort(opts.Host); err == nil {
			query = query.Where("host = ?", opts.Host)
		} else {
			query = query.Where(`(host = ? OR host LIKE ? ESCAPE '\')`, opts.Host, escapeLike(opts.Host)+":%")
		}
	}
	if opts.MinStatus > 0 {
		query = query.Where("status >= ?", opts.MinStatus)
	}
	if opts.MaxStatus > 0 {
		query = query.Where("status <= ?", opts.MaxStatus)
	}
	if opts.Blocked != nil {
		query = query.Where("blocked = ?", *opts.Blocked)
	}
	return query.Limit(queryLimit(opts.Limit))
}

// escapeLike neutralizes the LIKE wildcards in a value matched literally: a
// host may hold "_", the single-character wildcard.
func escapeLike(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)
	return replacer.Replace(value)
}

func applySOCKSQueryOptions(query *gorm.DB, opts SOCKSQueryOptions) *gorm.DB {
	query = applyCursor(query, uint64(opts.AfterID), opts.Since, opts.Until)
	if opts.ID > 0 {
		query = query.Where("id = ?", uint64(opts.ID))
	}
	if opts.ClientID != "" {
		query = query.Where("client_id = ?", opts.ClientID)
	}
	if opts.Host != "" {
		// A row keeps the destination and port apart, so host:port is split,
		// as it is written wherever the two are shown together.
		if host, port, err := net.SplitHostPort(opts.Host); err == nil {
			query = query.Where("destination = ? AND port = ?", host, port)
		} else {
			query = query.Where("destination = ?", opts.Host)
		}
	}
	if opts.Blocked != nil {
		query = query.Where("allowed = ?", !*opts.Blocked)
	}
	return query.Limit(queryLimit(opts.Limit))
}

// applyCursor bounds a read by where the reader left off: after a row id, or
// within a time window. Rows are written in UTC (nonZeroTime), and SQLite
// compares times as text carrying their offset, so a time bound is compared in
// UTC too.
func applyCursor(query *gorm.DB, after uint64, since, until time.Time) *gorm.DB {
	if after > 0 {
		return query.Where("id > ?", after)
	}
	if !since.IsZero() {
		query = query.Where("created_at >= ?", since.UTC())
	}
	if !until.IsZero() {
		query = query.Where("created_at <= ?", until.UTC())
	}
	return query
}

func queryLimit(limit int) int {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	return limit
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func isSensitiveHeader(key string) bool {
	k := normalizeHeaderKey(key)
	if k == "authorization" || k == "cookie" || k == "set-cookie" || k == "proxy-authorization" {
		return true
	}
	return strings.HasSuffix(k, "-token") ||
		strings.HasSuffix(k, "-secret") ||
		strings.HasSuffix(k, "-api-key") ||
		strings.Contains(k, "credential")
}

func isExtraRedactedHeader(key string, extra map[string]struct{}) bool {
	if len(extra) == 0 {
		return false
	}
	_, ok := extra[normalizeHeaderKey(key)]
	return ok
}

func normalizeHeaderKey(key string) string {
	return strings.ToLower(strings.ReplaceAll(key, "_", "-"))
}

func openRelativeSpoolFile(root, relativePath, label string) (*os.File, error) {
	cleaned := filepath.Clean(relativePath)
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || cleaned == ".." {
		return nil, fmt.Errorf("invalid %s path", label)
	}
	fullPath := filepath.Join(root, cleaned)
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	fullAbs, err := filepath.Abs(fullPath)
	if err != nil {
		return nil, err
	}
	if fullAbs != rootAbs && !strings.HasPrefix(fullAbs, rootAbs+string(filepath.Separator)) {
		return nil, fmt.Errorf("%s path escapes spool dir", label)
	}
	return os.Open(fullAbs)
}

// retiredColumns are columns a database written by an earlier proxy may hold
// and this one never reads or writes, by table. AutoMigrate adds columns and
// never removes one, so each is dropped here, once, where it exists, with
// ALTER TABLE ... DROP COLUMN. That is not cheap: SQLite rewrites every row of
// the table to purge the column, and this is the largest table the pool keeps.
// It is a one-time rewrite, on the first start after the upgrade, and it
// takes time in proportion to the audit retained (Recording.Retention); every
// later start finds the column gone and does nothing. A proxy that writes the
// database alone does it before it serves. One that took over from a proxy
// still draining (ADR 26-11-26-536 §3) does it once that one has exited,
// while it serves: its writes queue behind the rewrite's lock for as long as
// it takes, and those past the queue are dropped and counted, as under any
// burst. That is accepted, once per release that retires a column, against
// the alternative of failing every write of the draining proxy, whose schema
// still names it.
//
// swapped_use_ids named the approved credential uses a request spent; uses
// went with the credential judge (ADR 26-10-27-880).
var retiredColumns = map[string][]string{
	"http_exchanges": {"swapped_use_ids"},
}

// DropRetiredColumns drops the columns this schema retired: once no other
// process writes the database with a schema that still has them, since its
// inserts would fail on a column gone.
func (r *Recorder) DropRetiredColumns(ctx context.Context) error {
	if r == nil || !r.enabled {
		return nil
	}
	return dropRetiredColumns(r.db.WithContext(ctx))
}

func dropRetiredColumns(db *gorm.DB) error {
	migrator := db.Migrator()
	for table, columns := range retiredColumns {
		for _, column := range columns {
			if !migrator.HasColumn(table, column) {
				continue
			}
			if err := db.Exec("ALTER TABLE ? DROP COLUMN ?", clause.Table{Name: table}, clause.Column{Name: column}).Error; err != nil {
				return fmt.Errorf("drop retired audit column %s.%s: %w", table, column, err)
			}
		}
	}
	return nil
}
