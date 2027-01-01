package audit

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/wsrecord"
	"github.com/discobox-ai/discobox/proxy/internal/usage"
)

// The usage extractor (ADR 26-12-01-953 §2) reads what the recorder already
// wrote, off the request path, and fills the token columns of each model
// response's record: an HTTP exchange's row once it is written, and a row per
// response message of a WebSocket connection as the stream worker decodes it.
// It reads the recording, never the wire, so a parser fix or a newly declared
// route can read every record still in retention again (back-population).
//
// It has its own bounded queue. A record that does not fit stays pending for
// the next pass over pending records, and the exchange it belongs to is never
// held for it.
//
// It reads and parses on its own goroutine, and writes nothing there: each
// change it makes to a record, and the rollup's by the same difference, is a
// usageWrite the recorder's writer applies in one transaction, so the writer
// stays the one thing in this process that writes the audit, and a purge
// queued before a change drops it (dropPurged).

const (
	// usageQueueSize bounds the jobs waiting for the extractor.
	usageQueueSize = 1024
	// UsageHoldDeadline is how long the spool budget leaves alone the body of
	// a response waiting to be read (§2): long enough for a queue of jobs to
	// drain, short enough that the budget's bound still holds.
	UsageHoldDeadline = 10 * time.Minute
	// usagePendingInterval is how often the extractor looks for records left
	// pending: a job that did not fit its queue, or one a restart lost.
	usagePendingInterval = time.Minute
	// usageBatch is how many rows one pass of back-population reads at once.
	usageBatch = 500
)

// usageJob is one record for the extractor to read.
type usageJob struct {
	// exchange is an HTTP row: a response's, or a WebSocket connection's,
	// whose whole recording is read.
	exchange auditid.ExchangeID
	// message is one message a WebSocket connection's server sent, handed
	// over as the stream worker wrote it.
	message *usageMessage
}

type usageMessage struct {
	clientID  string
	sessionID string
	format    string
	position  int64
	record    wsrecord.Record
	// recorded is a message read from the connection's recording, once the
	// connection has ended. Every message is read so, and some also as they
	// are sent, so only these are counted when their row is dropped.
	recorded bool
}

// extractor is the recorder's usage state. Its routes are the configuration
// that says how each client's records are read.
type extractor struct {
	jobs chan usageJob
	// wake asks for a pass over the clients in dirty, and over pending
	// records.
	wake chan struct{}

	mu sync.Mutex
	// routes is each client's declared usage routes; a client absent has
	// none declared.
	routes map[string][]modelusage.Route
	// dirty is the clients whose routes changed since the last pass, whose
	// records are read again.
	dirty map[string]bool
	// held is the response bodies waiting to be read, and since when: the
	// spool budget leaves them alone until UsageHoldDeadline. It covers a
	// body until its row is written pending; from then the pending row holds
	// it, whichever proxy wrote it (pendingUsageBodies).
	held map[string]time.Time

	// startMu guards starting and stopping the goroutine (StartUsage,
	// StopUsage): a proxy taking over from a draining one starts it only
	// once that one has exited, and a draining one stops it at Drain.
	startMu sync.Mutex
	started bool
	stopped bool
	stop    context.CancelFunc
	wg      sync.WaitGroup
}

func newExtractor() *extractor {
	return &extractor{
		jobs:   make(chan usageJob, usageQueueSize),
		wake:   make(chan struct{}, 1),
		routes: map[string][]modelusage.Route{},
		dirty:  map[string]bool{},
		held:   map[string]time.Time{},
	}
}

// StartUsage starts the extractor, which reads and writes the records every
// proxy on this database shares: a proxy taking over from one still draining
// starts it once that one has exited, as it does the retention sweeper
// (Config.SweepGate). Jobs offered before then wait in its queue, or
// stay pending for its first pass. It starts at most once, and never after
// StopUsage.
func (r *Recorder) StartUsage() {
	if r == nil || !r.enabled {
		return
	}
	x := r.usage
	x.startMu.Lock()
	defer x.startMu.Unlock()
	if x.started || x.stopped {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	x.started, x.stop = true, stop
	x.wg.Add(1)
	go r.runUsage(ctx)
}

// StopUsage stops the extractor and waits for it: at Drain, since the proxy
// taking over reads the same records, and at Close. What it has not read
// stays pending for the next pass, this proxy's or the next one's.
func (r *Recorder) StopUsage() {
	if r == nil || !r.enabled {
		return
	}
	x := r.usage
	x.startMu.Lock()
	x.stopped = true
	stop := x.stop
	x.startMu.Unlock()
	if stop != nil {
		stop()
	}
	x.wg.Wait()
}

// SetUsageRoutes replaces each client's declared usage routes. A client whose
// routes changed has every record still in retention read again against them
// (§2); a client absent keeps the records it has, since nothing was declared
// for it to compare with.
func (r *Recorder) SetUsageRoutes(routes map[string][]modelusage.Route) {
	if r == nil || !r.enabled {
		return
	}
	x := r.usage
	x.mu.Lock()
	for clientID, next := range routes {
		if current, ok := x.routes[clientID]; !ok || !slices.EqualFunc(current, next, routeEqual) {
			x.dirty[clientID] = true
		}
	}
	x.routes = maps.Clone(routes)
	changed := len(x.dirty) > 0
	x.mu.Unlock()
	if changed {
		x.signal()
	}
}

func routeEqual(a, b modelusage.Route) bool {
	return a.Format == b.Format && slices.Equal(a.Hosts, b.Hosts) && slices.Equal(a.Paths, b.Paths)
}

// UsageFormat is the usage format a client's request carries under its
// declared routes, "" when none covers it. The request is as the client sent
// it, before any gateway.
func (r *Recorder) UsageFormat(clientID, method, host, rawURL string, upgrade bool) string {
	if !r.records(clientID) {
		return ""
	}
	r.usage.mu.Lock()
	routes := r.usage.routes[clientID]
	r.usage.mu.Unlock()
	if len(routes) == 0 {
		return ""
	}
	return modelusage.Match(routes, method, host, rawURL, upgrade)
}

// HoldForUsage keeps the spool budget off a response body waiting to be read,
// for at most UsageHoldDeadline. The proxy takes it before the body's spool
// closes, so no budget pass falls between the two.
func (r *Recorder) HoldForUsage(relativePath string) {
	key := spoolKey(relativePath)
	if r == nil || !r.enabled || key == "" {
		return
	}
	r.usage.mu.Lock()
	r.usage.held[key] = time.Now()
	r.usage.mu.Unlock()
}

func (r *Recorder) releaseUsageHold(relativePath string) {
	key := spoolKey(relativePath)
	if key == "" {
		return
	}
	r.usage.mu.Lock()
	delete(r.usage.held, key)
	r.usage.mu.Unlock()
}

// heldForUsage reports whether a budget pass must leave relativePath alone.
// Holds past their deadline go as it looks.
func (r *Recorder) heldForUsage(relativePath string) bool {
	key := spoolKey(relativePath)
	if r == nil || r.usage == nil || key == "" {
		return false
	}
	r.usage.mu.Lock()
	defer r.usage.mu.Unlock()
	since, ok := r.usage.held[key]
	if ok && time.Since(since) > UsageHoldDeadline {
		delete(r.usage.held, key)
		return false
	}
	return ok
}

func (x *extractor) signal() {
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

// offer queues a job without waiting, and reports whether it was queued.
func (x *extractor) offer(job usageJob) bool {
	select {
	case x.jobs <- job:
		return true
	default:
		return false
	}
}

// offerMessage hands the extractor one message a WebSocket server sent, as the
// stream worker wrote it. A message it drops is read again when the
// connection's row is.
func (r *Recorder) offerMessage(message usageMessage) {
	if !usage.MayCarry(message.format, message.record.Payload) {
		return
	}
	message.record.Payload = slices.Clone(message.record.Payload)
	r.usage.offer(usageJob{message: &message})
}

// runUsage is the extractor's goroutine: a pass over pending records as it
// starts and then on a timer, jobs as they come, and a pass over the dirty
// clients when routes change. It ends when ctx does.
func (r *Recorder) runUsage(ctx context.Context) {
	defer r.usage.wg.Done()
	ticker := time.NewTicker(usagePendingInterval)
	defer ticker.Stop()
	r.readPending(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-r.usage.jobs:
			r.runUsageJob(ctx, job)
		case <-r.usage.wake:
			r.backPopulate(ctx)
		case <-ticker.C:
			r.readPending(ctx)
		}
	}
}

func (r *Recorder) runUsageJob(ctx context.Context, job usageJob) {
	ctx, span := tracer().Start(ctx, "proxy.audit.usage")
	defer span.End()
	var err error
	switch {
	case job.message != nil:
		span.SetAttributes(attribute.String("proxy.audit.usage.kind", "websocket"))
		err = r.recordMessage(ctx, *job.message)
	default:
		span.SetAttributes(attribute.String("proxy.audit.usage.kind", "http"))
		err = r.readExchange(ctx, job.exchange, "")
	}
	recordError(span, err)
}

// usageWrite is a change the extractor makes to a client's records, on its
// way through the recorder's writer, which applies it in one transaction
// after every event queued before it.
type usageWrite struct {
	ctx      context.Context
	clientID string
	apply    func(tx *gorm.DB, s *settlement) error
	done     chan error
}

// writeUsage has the writer apply a change to a client's records and waits
// for it. apply reads again, inside its transaction, whatever it changes by:
// the record may have been purged, swept or rewritten since it was read. A
// change to a client purged since is dropped as its rows are (dropPurged).
func (r *Recorder) writeUsage(ctx context.Context, clientID string, apply func(tx *gorm.DB, s *settlement) error) error {
	write := usageWrite{ctx: ctx, clientID: clientID, apply: apply, done: make(chan error, 1)}
	r.enqueueMu.RLock()
	if r.closed.Load() {
		r.enqueueMu.RUnlock()
		return errors.New("audit recorder closed")
	}
	// Waited for, never dropped as an event is when the queue is full: the
	// extractor is off the request path, and a change it drops would be lost
	// until the record is read again.
	select {
	case r.ch <- write:
		r.enqueueMu.RUnlock()
	case <-ctx.Done():
		r.enqueueMu.RUnlock()
		return ctx.Err()
	}
	select {
	case err := <-write.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// applyUsage is the writer's half of writeUsage.
func (r *Recorder) applyUsage(write usageWrite) {
	write.done <- r.settle(write.ctx, write.apply)
}

// takeUsage reads a record's usage inside tx, and reports whether the record
// is still there.
func takeUsage(tx *gorm.DB, model any, where string, args ...any) (Usage, bool, error) {
	var current Usage
	err := tx.Model(model).Select(usageColumns()).Where(where, args...).Take(&usageHolder{Usage: &current}).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return current, false, nil
	}
	return current, err == nil, err
}

// usageRow is what the extractor reads of an HTTP row.
type usageRow struct {
	ID                 auditid.ExchangeID
	CreatedAt          time.Time
	ClientID           string
	Method             string
	URL                string
	Host               string
	Status             int
	Blocked            bool
	Upgrade            bool
	SwappedSecretIDs   string
	ResponseHeaders    string
	ResponseBodyFile   string
	ResponseBodyFormat string
	ResponseBodyBytes  int64
	StreamSessionID    string
	StreamFile         string
	StreamFormat       string
	Usage              Usage `gorm:"embedded;embeddedPrefix:usage_"`
}

// expectedFormat is the format the client's routes give a row now, "" for a
// row no route covers or one that carried no provider's response.
func (r *Recorder) expectedFormat(row usageRow) string {
	if row.Status == 0 || (row.Blocked && !row.Upgrade) {
		return ""
	}
	if row.Upgrade && row.StreamFormat != wsrecord.Format {
		return ""
	}
	return r.UsageFormat(row.ClientID, row.Method, row.Host, row.URL, row.Upgrade)
}

// readExchange reads one HTTP row's response, in format, or in the format its
// client's routes give it now when format is empty.
func (r *Recorder) readExchange(ctx context.Context, id auditid.ExchangeID, format string) error {
	var row usageRow
	if err := r.db.WithContext(ctx).Model(&HTTPExchange{}).Where("id = ?", id).Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if format == "" {
		format = row.Usage.Format
	}
	if row.Upgrade {
		return r.readConnection(ctx, row, format)
	}
	defer r.releaseUsageHold(row.ResponseBodyFile)
	next := Usage{State: UsageStateNone, Format: format, Version: UsageExtractorVersion}
	// lost is a recording cut short: what it lost may be where the usage
	// was, a stream's last event, so a record read before keeps what it read.
	lost := false
	var windows []modelusage.PlanWindow
	opened, err := r.OpenBody(HTTPExchange{ResponseBodyFile: row.ResponseBodyFile, ResponseBodyBytes: row.ResponseBodyBytes}, BodyKindResponse)
	switch {
	case row.ResponseBodyFormat == BodyFormatCache:
		next.Reason = "the response was served from the cache"
	case err != nil || opened.TruncatedFrom > 0:
		if opened != nil {
			_ = opened.Close()
		}
		lost = true
		next.State = UsageStateUnavailable
		next.Reason = "the response's recording was reclaimed before it was read"
	default:
		header := http.Header{}
		_ = json.Unmarshal([]byte(row.ResponseHeaders), &header)
		response, parseErr := usage.ParseHTTP(format, header, opened)
		_ = opened.Close()
		switch {
		case parseErr == nil:
			next.State = UsageStateRecorded
			next.Model, next.ResponseID = response.Model, response.ID
			next.setCounts(response.Counts)
		case errors.Is(parseErr, usage.ErrNoUsage):
		default:
			next.Reason = parseErr.Error()
		}
		windows = usage.PlanWindows(header)
	}
	// Cut before the rollup counts it, which must name the model as the row does.
	next = shapeUsage(next)
	return r.writeUsage(ctx, row.ClientID, func(tx *gorm.DB, s *settlement) error {
		current, ok, err := takeUsage(tx, &HTTPExchange{}, "id = ?", row.ID)
		if err != nil || !ok {
			return err
		}
		if lost && current.counted() {
			return nil
		}
		if err := observePlan(ctx, tx, row, windows); err != nil {
			return err
		}
		if err := s.updateExchange(tx, row.ID, next); err != nil {
			return err
		}
		return rollUp(tx, row.ClientID, current, next)
	})
}

// readConnection reads every response a WebSocket connection's recording
// holds, and marks its row read. Its own row is no response: it is marked
// UsageStateConnection, which nothing counts, and each response has its row,
// which the stream worker may already have written as it came.
func (r *Recorder) readConnection(ctx context.Context, row usageRow, format string) error {
	state := UsageStateConnection
	reason := ""
	if err := r.readRecording(ctx, row, format); err != nil {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrSpoolReclaimed) {
			return err
		}
		state, reason = UsageStateUnavailable, "the connection's recording was reclaimed before it was read"
	}
	return r.writeUsage(ctx, row.ClientID, func(tx *gorm.DB, s *settlement) error {
		current, ok, err := takeUsage(tx, &HTTPExchange{}, "id = ?", row.ID)
		if err != nil || !ok {
			return err
		}
		if state == UsageStateUnavailable && current.State == UsageStateConnection {
			// A recording read before keeps the responses it gave.
			state, reason = UsageStateConnection, ""
		}
		current.State, current.Format, current.Version, current.Reason = state, format, UsageExtractorVersion, reason
		return s.updateExchange(tx, row.ID, current)
	})
}

// readRecording records each response a connection's recording holds. A
// recording cut short keeps what its head holds; the responses past the cut
// keep what they were recorded with.
//
// A message older than the retention is skipped: the age sweep may have taken
// its row, whose tokens the rollup keeps, and recording it again would count
// it twice. One the stream worker's hand-over dropped and that has aged out
// unread is lost to the totals, as a record reclaimed unread is.
func (r *Recorder) readRecording(ctx context.Context, row usageRow, format string) error {
	retainedFrom := r.retainedFrom()
	opened, err := r.OpenStream(HTTPExchange{StreamFile: row.StreamFile})
	if err != nil {
		return err
	}
	defer func() { _ = opened.Close() }()
	reader := bufioReader(opened)
	if err := wsrecord.ReadHeader(reader); err != nil {
		return fmt.Errorf("read the connection's recording: %w", err)
	}
	for position := int64(0); ; position++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		record, err := wsrecord.Read(reader)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return fmt.Errorf("read the connection's recording: %w", err)
		}
		if record.Direction != wsrecord.ServerToClient || !usage.MayCarry(format, record.Payload) ||
			record.Time.Before(retainedFrom) {
			continue
		}
		if err := r.recordMessage(ctx, usageMessage{
			clientID:  row.ClientID,
			sessionID: row.StreamSessionID,
			format:    format,
			position:  position,
			record:    record,
			recorded:  true,
		}); err != nil {
			return err
		}
	}
}

// recordMessage records one WebSocket response message, replacing what an
// earlier read of it recorded.
func (r *Recorder) recordMessage(ctx context.Context, message usageMessage) error {
	response, ok, parseErr := usage.ParseMessage(message.format, message.record.Payload)
	if !ok && parseErr == nil {
		return nil
	}
	next := Usage{State: UsageStateNone, Format: message.format, Version: UsageExtractorVersion}
	switch {
	case parseErr != nil:
		next.Reason = parseErr.Error()
	default:
		next.Model, next.ResponseID = response.Model, response.ID
		if response.Counts != (modelusage.Counts{}) {
			next.State = UsageStateRecorded
			next.setCounts(response.Counts)
		}
	}
	next = shapeUsage(next)
	dropped := false
	err := r.writeUsage(ctx, message.clientID, func(tx *gorm.DB, s *settlement) error {
		dropped = false
		current, ok, err := takeUsage(tx, &WebSocketResponse{}, "stream_session_id = ? AND position = ?", message.sessionID, message.position)
		if err != nil {
			return err
		}
		if !ok {
			// Checked here, on the writer, not only as the recording is read:
			// the age sweep may take the row between the read and this
			// write, and recording it again would count it twice.
			if message.record.Time.Before(r.retainedFrom()) {
				return nil
			}
			response := &WebSocketResponse{
				CreatedAt:       message.record.Time.UTC(),
				ClientID:        message.clientID,
				StreamSessionID: message.sessionID,
				Position:        message.position,
				Usage:           next,
			}
			response.Charge = footprintOf(response).ceiling()
			if !r.ledger.reserve(message.clientID, rowWebSocket, response.Charge) {
				// Dropped with its tokens, so the rollup stays the sum of
				// the rows.
				dropped = true
				return nil
			}
			s.taken = append(s.taken, reservation{clientID: message.clientID, kind: rowWebSocket, bytes: response.Charge})
			if err := tx.Create(response).Error; err != nil {
				return err
			}
			s.tables[webSocketTable].cursor = max(s.tables[webSocketTable].cursor, int64(response.ID))
			s.add(message.clientID, rowWebSocket, response.Charge)
			return rollUp(tx, message.clientID, Usage{}, next)
		}
		var response WebSocketResponse
		if err := tx.Where("stream_session_id = ? AND position = ?", message.sessionID, message.position).Take(&response).Error; err != nil {
			return err
		}
		response.Usage = next
		if err := s.recharge(tx, webSocketTable, int64(response.ID), response.ClientID, rowWebSocket, response.Charge, footprintOf(&response), usageUpdates(next)); err != nil {
			return err
		}
		return rollUp(tx, message.clientID, current, next)
	})
	if err != nil || !dropped {
		return err
	}
	if message.recorded {
		r.dropped.Add(1)
		r.client(message.clientID).dropped.Add(1)
	}
	r.writeNotice(message.clientID, "", "", noticeWebSocketRows)
	return nil
}

// updateExchange writes an HTTP row's usage, cut by shapeUsage, and charges the row for the text it
// now holds.
func (s *settlement) updateExchange(tx *gorm.DB, id auditid.ExchangeID, next Usage) error {
	var row HTTPExchange
	if err := tx.Where("id = ?", id).Take(&row).Error; err != nil {
		return err
	}
	row.Usage = next
	return s.recharge(tx, httpTable, int64(id), row.ClientID, httpTable.kindOf(row.Admitted), row.Charge, httpFootprint(&row), usageUpdates(next))
}

// recharge applies updates to a row and charges it for its new size. A rewritten
// row is charged its ceiling, since one that grows can split its page. A row an
// earlier release wrote has no charge, and keeps none.
func (s *settlement) recharge(tx *gorm.DB, table countedTable, id int64, clientID string, kind rowKind, charge int64, size footprint, updates map[string]any) error {
	if charge > 0 {
		updates["charge"] = size.ceiling()
		if s.tables[table].counted(id) {
			s.add(clientID, kind, size.ceiling()-charge)
		}
	}
	return tx.Table(countedModels[table].name).Where("id = ?", id).Updates(updates).Error
}

// forgetClient drops what the extractor holds of a client its purge took.
func (r *Recorder) forgetClient(clientID string) {
	r.usage.mu.Lock()
	defer r.usage.mu.Unlock()
	delete(r.usage.dirty, clientID)
	prefix := spoolKey("bodies/"+clientID) + string(filepath.Separator)
	for key := range r.usage.held {
		if strings.HasPrefix(key, prefix) {
			delete(r.usage.held, key)
		}
	}
}

// rollUp moves a client's rollup by a record's change from current to next,
// in the transaction that changes the record (§5). A record moved to another
// model leaves the one it was counted under and joins the other.
func rollUp(tx *gorm.DB, clientID string, current, next Usage) error {
	type change struct {
		model    string
		requests int64
		counts   modelusage.Counts
	}
	var changes []change
	if current.counted() {
		changes = append(changes, change{model: current.Model, requests: -1, counts: modelusage.Counts{}.Sub(current.Counts())})
	}
	if next.counted() {
		changes = append(changes, change{model: next.Model, requests: 1, counts: next.Counts()})
	}
	if len(changes) == 0 {
		return nil
	}
	now := time.Now().UTC()
	if next.counted() {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&UsageSeries{
			ClientID:  clientID,
			SeriesID:  generateStreamID(),
			CreatedAt: now,
		}).Error; err != nil {
			return err
		}
	}
	for _, c := range changes {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "client_id"}, {Name: "model"}},
			DoUpdates: clause.Assignments(map[string]any{
				"requests":           gorm.Expr("usage_rollups.requests + ?", c.requests),
				"input_tokens":       gorm.Expr("usage_rollups.input_tokens + ?", c.counts.Input),
				"cache_read_tokens":  gorm.Expr("usage_rollups.cache_read_tokens + ?", c.counts.CacheRead),
				"cache_write_tokens": gorm.Expr("usage_rollups.cache_write_tokens + ?", c.counts.CacheWrite),
				"output_tokens":      gorm.Expr("usage_rollups.output_tokens + ?", c.counts.Output),
				"reasoning_tokens":   gorm.Expr("usage_rollups.reasoning_tokens + ?", c.counts.Reasoning),
				"updated_at":         now,
			}),
		}).Create(&UsageRollup{
			ClientID:         clientID,
			Model:            c.model,
			Requests:         c.requests,
			InputTokens:      c.counts.Input,
			CacheReadTokens:  c.counts.CacheRead,
			CacheWriteTokens: c.counts.CacheWrite,
			OutputTokens:     c.counts.Output,
			ReasoningTokens:  c.counts.Reasoning,
			UpdatedAt:        now,
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

// usageHolder scans a row's usage columns alone.
type usageHolder struct {
	*Usage `gorm:"embedded;embeddedPrefix:usage_"`
}

func usageColumns() []string {
	return []string{"usage_state", "usage_format", "usage_version", "usage_reason", "usage_model", "usage_response_id",
		"usage_input_tokens", "usage_cache_read_tokens", "usage_cache_write_tokens", "usage_output_tokens", "usage_reasoning_tokens"}
}

func usageUpdates(u Usage) map[string]any {
	return map[string]any{
		"usage_state":              u.State,
		"usage_format":             u.Format,
		"usage_version":            u.Version,
		"usage_reason":             u.Reason,
		"usage_model":              u.Model,
		"usage_response_id":        u.ResponseID,
		"usage_input_tokens":       u.InputTokens,
		"usage_cache_read_tokens":  u.CacheReadTokens,
		"usage_cache_write_tokens": u.CacheWriteTokens,
		"usage_output_tokens":      u.OutputTokens,
		"usage_reasoning_tokens":   u.ReasoningTokens,
	}
}

// observePlan keeps a response's plan windows for each secret it spent, when
// they are newer than what is kept (§8).
func observePlan(ctx context.Context, tx *gorm.DB, row usageRow, windows []modelusage.PlanWindow) error {
	secrets := splitList(row.SwappedSecretIDs)
	if len(secrets) == 0 || len(windows) == 0 {
		return nil
	}
	data, err := json.Marshal(windows)
	if err != nil {
		// Windows that cannot be kept are dropped, not the response's
		// tokens: failing here would roll back the token write it shares a
		// transaction with, and leave the row pending.
		_, span := tracer().Start(ctx, "proxy.audit.usage.plan")
		recordError(span, fmt.Errorf("encode the plan windows of exchange %s: %w", row.ID, err))
		span.End()
		return nil
	}
	for _, secretID := range secrets {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "secret_id"}, {Name: "client_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"observed_at": gorm.Expr("CASE WHEN excluded.observed_at > plan_observations.observed_at THEN excluded.observed_at ELSE plan_observations.observed_at END"),
				"windows":     gorm.Expr("CASE WHEN excluded.observed_at > plan_observations.observed_at THEN excluded.windows ELSE plan_observations.windows END"),
			}),
		}).Create(&PlanObservation{SecretID: secretID, ClientID: row.ClientID, ObservedAt: row.CreatedAt.UTC(), Windows: string(data)}).Error; err != nil {
			return err
		}
	}
	return nil
}

// backPopulate reads again every record of the clients whose routes changed,
// and of every client when this proxy's extractor is newer than what filled
// a record (§2).
func (r *Recorder) backPopulate(ctx context.Context) {
	r.usage.mu.Lock()
	clients := slices.Sorted(maps.Keys(r.usage.dirty))
	r.usage.dirty = map[string]bool{}
	r.usage.mu.Unlock()
	for _, clientID := range clients {
		if ctx.Err() != nil {
			return
		}
		_, span := tracer().Start(ctx, "proxy.audit.usage.backpopulate", traceClient(clientID))
		recordError(span, r.backPopulateClient(ctx, clientID))
		span.End()
	}
}

// backPopulateClient reads again each of a client's rows whose recorded format
// or extractor version is not what the current configuration gives, and
// clears the tokens of one no route covers any more.
func (r *Recorder) backPopulateClient(ctx context.Context, clientID string) error {
	var after auditid.ExchangeID
	for {
		var rows []usageRow
		if err := r.db.WithContext(ctx).Model(&HTTPExchange{}).
			Select("id, created_at, client_id, method, url, host, status, blocked, upgrade, stream_session_id, stream_format, "+joinColumns(usageColumns())).
			Where("client_id = ? AND id > ?", clientID, after).Order("id ASC").Limit(usageBatch).
			Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			after = row.ID
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := r.reconsider(ctx, row); err != nil {
				return err
			}
		}
	}
}

// reconsider reads a row again when what the configuration gives it is not
// what it was read with.
func (r *Recorder) reconsider(ctx context.Context, row usageRow) error {
	expected := r.expectedFormat(row)
	switch {
	case expected == "" && row.Usage.Format == "":
		return nil
	case expected == "":
		// No route covers it now: it is no model response.
		return r.clearUsage(ctx, row)
	case expected == row.Usage.Format && row.Usage.Version == UsageExtractorVersion &&
		row.Usage.State != "" && row.Usage.State != UsageStatePending:
		return nil
	}
	return r.readExchange(ctx, row.ID, expected)
}

// clearUsage takes a row out of its client's totals, with the responses of a
// connection's, by what they hold when the change is applied.
func (r *Recorder) clearUsage(ctx context.Context, row usageRow) error {
	return r.writeUsage(ctx, row.ClientID, func(tx *gorm.DB, s *settlement) error {
		current, ok, err := takeUsage(tx, &HTTPExchange{}, "id = ?", row.ID)
		if err != nil || !ok {
			return err
		}
		if row.Upgrade {
			var responses []WebSocketResponse
			if err := tx.Where("stream_session_id = ?", row.StreamSessionID).Find(&responses).Error; err != nil {
				return err
			}
			for _, response := range responses {
				if err := rollUp(tx, row.ClientID, response.Usage, Usage{}); err != nil {
					return err
				}
			}
			if _, err := s.delete(tx, webSocketTable, 0, "stream_session_id = ?", row.StreamSessionID); err != nil {
				return err
			}
		}
		if err := s.updateExchange(tx, row.ID, Usage{}); err != nil {
			return err
		}
		return rollUp(tx, row.ClientID, current, Usage{})
	})
}

// pendingUsageBodies is the response bodies of the records still pending and
// written within UsageHoldDeadline, which the spool budget leaves alone: the
// hold a pending row stands for, whichever proxy on this database wrote it,
// so a proxy that took over from a draining one holds that one's too.
func (r *Recorder) pendingUsageBodies(ctx context.Context) (map[string]bool, error) {
	var files []string
	if err := r.db.WithContext(ctx).Model(&HTTPExchange{}).
		Where("usage_state = ? AND created_at >= ? AND response_body_file <> ''", UsageStatePending, time.Now().UTC().Add(-UsageHoldDeadline)).
		Pluck("response_body_file", &files).Error; err != nil {
		return nil, err
	}
	held := make(map[string]bool, len(files))
	for _, file := range files {
		held[spoolKey(file)] = true
	}
	return held, nil
}

// readPending reads the records left pending: a job its queue had no room
// for, or one a restart lost. Each was written with its format, so it needs no
// routes.
func (r *Recorder) readPending(ctx context.Context) {
	var after auditid.ExchangeID
	for ctx.Err() == nil {
		var rows []usageRow
		if err := r.db.WithContext(ctx).Model(&HTTPExchange{}).
			Select("id, created_at, client_id, method, url, host, status, blocked, upgrade, stream_session_id, stream_format, "+joinColumns(usageColumns())).
			Where("usage_state = ? AND id > ?", UsageStatePending, after).Order("id ASC").Limit(usageBatch).
			Find(&rows).Error; err != nil {
			if ctx.Err() == nil {
				recordUsageError(ctx, fmt.Errorf("list the records pending a usage read: %w", err))
			}
			return
		}
		if len(rows) == 0 {
			return
		}
		for _, row := range rows {
			after = row.ID
			// A job still queued for this row reads it too; both reads
			// land on the same record, and the rollup moves by the change.
			if err := r.readExchange(ctx, row.ID, row.Usage.Format); err != nil && ctx.Err() == nil {
				recordUsageError(ctx, fmt.Errorf("read the usage of exchange %s: %w", row.ID, err))
			}
		}
	}
}

// recordUsageError reports a usage read that failed, as the writer reports a
// failed write: on a span of its own. The row stays pending and is read again
// on the next pass.
func recordUsageError(ctx context.Context, err error) {
	_, span := tracer().Start(ctx, "proxy.audit.usage.read")
	recordError(span, err)
	span.End()
}

func joinColumns(columns []string) string {
	return strings.Join(columns, ", ")
}

// splitList splits a comma-joined column, dropping empty items.
func splitList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func bufioReader(r io.Reader) *bufio.Reader {
	return bufio.NewReaderSize(r, 64<<10)
}

func traceClient(clientID string) trace.SpanStartOption {
	return trace.WithAttributes(attribute.String("proxy.client_id", clientID))
}

// ClientUsage is what a client's records sum to (§§5–6): its rollup, which
// outlives the records, and the sums of the records since a time, which is a
// task's.
type ClientUsage struct {
	// SeriesID names the rollup; empty for a client nothing was counted for.
	SeriesID string                   `json:"seriesId,omitempty"`
	Models   []modelusage.ModelCounts `json:"models"`
	// Task is the records at or after the time asked; nil when none was.
	Task *TaskUsage `json:"task,omitempty"`
	// Plans is the newest plan windows the client's responses carried, per
	// secret.
	Plans []modelusage.Plan `json:"plans,omitempty"`
}

// TaskUsage is the sums of a client's records over a range.
type TaskUsage struct {
	// Since is the time asked for, and Start where the range summed begins:
	// later than Since when records before Start are no longer kept.
	Since  time.Time                `json:"since"`
	Start  time.Time                `json:"start"`
	Models []modelusage.ModelCounts `json:"models"`
}

// Usage returns a client's totals and, when since is set, the sums of its
// records at or after it. A task's range cannot reach before the oldest a
// record can be (ConfigureRetention).
//
// Its reads share one transaction, so they see one state of the database: the
// writer moves a client's rollup and creates its series in one transaction
// (rollUp), and two separate reads could fall either side of its commit and
// report a count without its series, or a purged series beside a new rollup.
// The transaction is on the read pool, where it begins deferred and holds a
// WAL snapshot: on the write pool it would begin IMMEDIATE and take the write
// lock every proxy on the database waits for.
func (r *Recorder) Usage(ctx context.Context, clientID string, since time.Time) (ClientUsage, error) {
	out := ClientUsage{Models: []modelusage.ModelCounts{}}
	if r == nil || !r.enabled {
		return out, nil
	}
	err := r.pools.Read.WithContext(contextOrBackground(ctx)).Transaction(func(tx *gorm.DB) error {
		return r.readUsage(tx, clientID, since, &out)
	})
	if err != nil {
		return ClientUsage{Models: []modelusage.ModelCounts{}}, err
	}
	return out, nil
}

func (r *Recorder) readUsage(tx *gorm.DB, clientID string, since time.Time, out *ClientUsage) error {
	var series UsageSeries
	if err := tx.Where("client_id = ?", clientID).Limit(1).Find(&series).Error; err != nil {
		return err
	}
	out.SeriesID = series.SeriesID
	var rollups []UsageRollup
	if err := tx.Where("client_id = ?", clientID).Order("model ASC").Find(&rollups).Error; err != nil {
		return err
	}
	for _, rollup := range rollups {
		if rollup.Requests == 0 {
			continue
		}
		out.Models = append(out.Models, modelusage.ModelCounts{Model: rollup.Model, Requests: rollup.Requests, Counts: modelusage.Counts{
			Input: rollup.InputTokens, CacheRead: rollup.CacheReadTokens, CacheWrite: rollup.CacheWriteTokens,
			Output: rollup.OutputTokens, Reasoning: rollup.ReasoningTokens,
		}})
	}
	if !since.IsZero() {
		task, err := r.taskUsage(tx, clientID, since.UTC(), r.retainedFrom().UTC())
		if err != nil {
			return err
		}
		out.Task = &task
	}
	var observations []PlanObservation
	if err := tx.Where("client_id = ?", clientID).Order("secret_id ASC").Find(&observations).Error; err != nil {
		return err
	}
	for _, observation := range observations {
		var windows []modelusage.PlanWindow
		if err := json.Unmarshal([]byte(observation.Windows), &windows); err != nil {
			continue
		}
		out.Plans = append(out.Plans, modelusage.Plan{SecretID: observation.SecretID, ObservedAt: observation.ObservedAt.UTC(), Windows: windows})
	}
	return nil
}

func (r *Recorder) taskUsage(db *gorm.DB, clientID string, since, retainedFrom time.Time) (TaskUsage, error) {
	task := TaskUsage{Since: since, Start: since, Models: []modelusage.ModelCounts{}}
	if retainedFrom.After(since) {
		task.Start = retainedFrom
	}
	type sum struct {
		Model            string
		Requests         int64
		InputTokens      int64
		CacheReadTokens  int64
		CacheWriteTokens int64
		OutputTokens     int64
		ReasoningTokens  int64
	}
	byModel := map[string]modelusage.ModelCounts{}
	for _, model := range []any{&HTTPExchange{}, &WebSocketResponse{}} {
		var sums []sum
		if err := taskSums(db, model, clientID, task.Start).Find(&sums).Error; err != nil {
			return task, err
		}
		for _, s := range sums {
			current := byModel[s.Model]
			current.Model = s.Model
			current.Requests += s.Requests
			current.Counts = current.Add(modelusage.Counts{Input: s.InputTokens, CacheRead: s.CacheReadTokens, CacheWrite: s.CacheWriteTokens, Output: s.OutputTokens, Reasoning: s.ReasoningTokens})
			byModel[s.Model] = current
		}
	}
	for _, model := range slices.Sorted(maps.Keys(byModel)) {
		task.Models = append(task.Models, byModel[model])
	}
	return task, nil
}

// taskSums is the query taskUsage runs on each table that holds model
// responses: one client's records from start on, summed by model. It reads
// by the table's client and creation time index, so it costs what the task
// recorded, not what the client has in retention.
func taskSums(db *gorm.DB, model any, clientID string, start time.Time) *gorm.DB {
	return db.Model(model).
		Select("usage_model AS model, COUNT(*) AS requests, SUM(usage_input_tokens) AS input_tokens, SUM(usage_cache_read_tokens) AS cache_read_tokens, "+
			"SUM(usage_cache_write_tokens) AS cache_write_tokens, SUM(usage_output_tokens) AS output_tokens, SUM(usage_reasoning_tokens) AS reasoning_tokens").
		// From the task's start, not its send: once the retention has passed
		// the send, records before it are the sweep's to take, and counting
		// the ones it has not reached yet would count under a start that
		// leaves them out, and shrink as the sweep goes.
		Where("client_id = ? AND created_at >= ? AND usage_state IN ?", clientID, start, []string{UsageStateRecorded, UsageStateNone}).
		Group("usage_model")
}

// HTTPExchangeDetail is one HTTP row read whole, with the model responses a
// WebSocket connection's row carried (§2).
type HTTPExchangeDetail struct {
	HTTPExchange
	Responses []WebSocketResponse `json:",omitempty"`
}

// ListWebSocketResponses returns the model responses one connection of a
// client's carried, in the order they came.
func (r *Recorder) ListWebSocketResponses(ctx context.Context, clientID, sessionID string) ([]WebSocketResponse, error) {
	if r == nil || !r.enabled {
		return nil, nil
	}
	var rows []WebSocketResponse
	err := r.db.WithContext(contextOrBackground(ctx)).Where("client_id = ? AND stream_session_id = ?", clientID, sessionID).
		Order("position ASC").Find(&rows).Error
	return rows, err
}
