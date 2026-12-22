package audit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm/clause"
)

// PurgeResult reports what a purge of one client's audit removed.
type PurgeResult struct {
	HTTPRows  int64 `json:"httpRows"`
	SOCKSRows int64 `json:"socksRows"`
	DNSRows   int64 `json:"dnsRows"`
	Files     int64 `json:"files"`
	Bytes     int64 `json:"bytes"`
}

// purgeRequest is a purge on its way through the recorder's writer, which runs
// it after every event queued before it, so no row of the client's written
// before the purge was asked for is left behind it. Once queued it runs
// whether or not its caller still waits: ctx carries the caller's values but
// not its cancellation. Only the recorder's close stops it (closing).
type purgeRequest struct {
	ctx      context.Context
	clientID string
	done     chan purgeOutcome
}

type purgeOutcome struct {
	result PurgeResult
	err    error
}

// PurgeClient removes everything the audit holds of one client: its HTTP,
// SOCKS and DNS rows, its body and stream spools (ADR 26-11-14-896 §5), and
// its DNS budget and drop counts (Drops), which the pool totals keep.
// Closing a spool does not end its exchange, whose row is written when the
// exchange ends, so the writer also drops the client's rows that arrive after
// the purge, for purgedClientMemory (dropPurged).
// It is what a purge of a sandbox takes from the pool proxy; the age sweep
// and the spool budget remain what reclaims everything else.
//
// It runs on the recorder's one writer, as every row write does, because the
// writer is what keeps the database and the spools' running total consistent:
// a second writer would race both. A spool of the client's still open is
// closed first, so nothing writes into a file after it is gone. Rows go before
// files, the order the age sweep keeps, so nothing is left naming a file that
// is not there. A client with nothing recorded purges to an empty result, so a
// repeated purge succeeds.
//
// A purge waits behind every event queued before it, and a writer slower than
// the caller's deadline means the caller can give up first. The purge it
// queued still runs when the writer reaches it, and on no deadline of the
// caller's: every retry would otherwise be cut short the same way. It deletes
// in bounded batches (deleteBatches), so the other proxy of a handover writes
// between them; one stopped part-way, by the recorder's close, fails and is
// not remembered, and a retry deletes what is left. A later purge of a client whose purge has run (one
// the writer still remembers, purgedClientMemory) is answered at once, empty,
// waiting neither for its turn nor for room in the queue: the writer drops
// every row of that client's that reaches it. It is offered to the queue
// without waiting, to remove any spool whose row never reached the writer (an
// event dropped from a full queue); when the queue is full that spool is the
// age sweep's, as every dropped event's is. Without both, a caller that
// retries until a purge is confirmed (a box's deletion) would give up the same
// way on every attempt.
//
// The response cache is not touched: its entries are content-addressed and
// shared by the pool, and the rows that referred to one are deleted with the
// rest.
func (r *Recorder) PurgeClient(ctx context.Context, clientID string) (PurgeResult, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || clientID == "." || clientID == ".." || strings.ContainsAny(clientID, `/\`) {
		return PurgeResult{}, fmt.Errorf("invalid audit client %q", clientID)
	}
	if r == nil || !r.enabled {
		return PurgeResult{}, nil
	}
	return r.queuePurge(ctx, clientID, true)
}

// queuePurge queues a purge of a valid client and waits for it. With
// confirmRemembered, a purge of a client the writer remembers purging is
// answered at once, waiting neither its turn nor for room in the queue
// (PurgeClient); without it, the caller waits for its turn,
// as FinishHandover must: what the draining proxy wrote of a client it runs
// again goes only once the writer reaches that purge, and every client it
// runs again is one the writer remembers.
func (r *Recorder) queuePurge(ctx context.Context, clientID string, confirmRemembered bool) (PurgeResult, error) {
	r.closeClientSpools(clientID)
	r.clientsMu.Lock()
	delete(r.clients, clientID)
	r.clientsMu.Unlock()

	request := purgeRequest{ctx: context.WithoutCancel(ctx), clientID: clientID, done: make(chan purgeOutcome, 1)}
	if confirmRemembered && r.remembersPurge(clientID) {
		// Offered without waiting for room, to take a spool whose row never
		// reached the writer; on a full queue that is the age sweep's.
		r.enqueueOn(r.ch, request)
		return PurgeResult{}, nil
	}
	if err := r.submit(ctx, request); err != nil {
		return PurgeResult{}, err
	}
	select {
	case outcome := <-request.done:
		return outcome.result, outcome.err
	case <-ctx.Done():
		return PurgeResult{}, ctx.Err()
	}
}

// submit queues a request for the writer to run in order with every event
// queued before it: a purge, or the end of a handover. Unlike an event it is
// never dropped when the queue is full: a request that did not run must say
// so, and waiting for room is what the caller asked. The caller waits on the
// request's own answer.
func (r *Recorder) submit(ctx context.Context, request any) error {
	r.enqueueMu.RLock()
	defer r.enqueueMu.RUnlock()
	if r.closed.Load() {
		return errors.New("audit recorder closed")
	}
	select {
	case r.ch <- request:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// closeClientSpools closes every spool of the client's still being written: an
// upgraded stream the proxy has not yet seen end. Each closer is taken out
// from under the lock before it runs, since closing releases the spool's hold,
// which takes the lock itself.
func (r *Recorder) closeClientSpools(clientID string) {
	prefixes := []string{
		spoolKey(filepath.Join("bodies", clientID)) + string(filepath.Separator),
		spoolKey(filepath.Join("streams", clientID)) + string(filepath.Separator),
	}
	var closers []io.Closer
	r.spoolMu.Lock()
	for key, closer := range r.openSpool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(key, prefix) && closer != nil {
				closers = append(closers, closer)
				break
			}
		}
	}
	r.spoolMu.Unlock()
	for _, closer := range closers {
		_ = closer.Close()
	}
}

// remembersPurge reports whether the writer has purged the client within
// purgedClientMemory, and so drops every row of its that arrives.
func (r *Recorder) remembersPurge(clientID string) bool {
	r.purgedMu.Lock()
	defer r.purgedMu.Unlock()
	purgedAt, ok := r.purged[clientID]
	return ok && time.Since(purgedAt) <= purgedClientMemory
}

// purgedClientMemory is how long the writer drops a purged client's rows.
// What it catches is an exchange already under way when its client was purged,
// whose row is written when it ends: after a purge its sandbox's network is
// gone, so an upgraded stream ends only when its upstream closes or a write to
// it times out. A day is longer than any of those, and a row that outlived it
// would still go with the age sweep.
const purgedClientMemory = 24 * time.Hour

// dropPurged reports whether event is a row of a purged client's, which the
// writer then drops instead of writing, removing whatever spool it names: the
// purge closed its spool and deleted its file, and nothing else would. Purges
// older than purgedClientMemory are forgotten as it goes.
func (r *Recorder) dropPurged(event any) bool {
	var client string
	var files []string
	switch e := event.(type) {
	case *auditRow:
		client = e.clientID
		if row, ok := e.model.(*HTTPExchange); ok {
			files = []string{row.RequestBodyFile, row.ResponseBodyFile, row.StreamFile}
		}
	case usageWrite:
		client = e.clientID
	default:
		return false
	}
	r.purgedMu.Lock()
	purgedAt, ok := r.purged[client]
	if ok && time.Since(purgedAt) > purgedClientMemory {
		delete(r.purged, client)
		ok = false
	}
	r.purgedMu.Unlock()
	if !ok {
		return false
	}
	if write, ok := event.(usageWrite); ok {
		// The extractor's change to a record the purge took: nothing to
		// change, and nothing went wrong.
		write.done <- nil
		return true
	}
	if row, ok := event.(*auditRow); ok {
		r.discard(row)
	}
	for i, file := range files {
		dir := r.bodyDir
		if i == 2 {
			dir = r.streamDir
		}
		removeSpool(dir, file)
	}
	return true
}

// removeSpool removes one spool file a dropped row named, through an os.Root
// as every removal in the spool trees is.
func removeSpool(dir, relativePath string) {
	if dir == "" || relativePath == "" {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = root.Remove(filepath.FromSlash(relativePath))
}

// purge is the writer's half of PurgeClient. The DNS rows still queued are
// written first, in batches: the writer takes DNS only when nothing else
// waits, so one of the client's could otherwise land after its purge.
func (r *Recorder) purge(request purgeRequest) {
	var rows []*auditRow
	for pending := len(r.dnsCh); pending > 0; pending-- {
		select {
		case event, ok := <-r.dnsCh:
			if !ok {
				pending = 0
				continue
			}
			if row, ok := event.(*auditRow); ok && !r.dropPurged(event) {
				rows = append(rows, row)
			}
		default:
			pending = 0
		}
	}
	for len(rows) > 0 {
		n := min(len(rows), writeBatchMax)
		r.writeRows(rows[:n])
		rows = rows[n:]
	}
	// None of the caller's deadline, but the recorder's close (closing).
	ctx, cancel := context.WithCancel(request.ctx)
	defer cancel()
	defer context.AfterFunc(r.closing, cancel)()
	result, err := r.purgeClient(ctx, request.clientID)
	if err == nil {
		err = r.notePurgeForHandover(ctx, request.clientID)
	}
	if err == nil {
		// Remembered only once it has succeeded, its handover record
		// included: a failed purge is retried, and the rows it left must
		// still be there to delete. Being remembered is also what confirms a
		// retry without waiting for it (PurgeClient), so a purge remembered
		// before it ran would let a retry report done a purge that never
		// happened.
		r.purgedMu.Lock()
		if r.purged == nil {
			r.purged = map[string]time.Time{}
		}
		for client, purgedAt := range r.purged {
			if time.Since(purgedAt) > purgedClientMemory {
				delete(r.purged, client)
			}
		}
		r.purged[request.clientID] = time.Now()
		r.purgedMu.Unlock()
	}
	request.done <- purgeOutcome{result: result, err: err}
}

// HandoverPurge is a purge this proxy ran while another proxy wrote the same
// audit (BeginHandover), kept so it is run again once that one has exited
// (FinishHandover). It is a row, not memory, so a restart of this proxy before
// the other exits still runs it again.
type HandoverPurge struct {
	ClientID string    `gorm:"primaryKey"`
	PurgedAt time.Time `gorm:"not null"`
}

// TableName keeps the handover purges beside the audit tables they purge.
func (HandoverPurge) TableName() string { return "audit_handover_purges" }

// BeginHandover tells the recorder that another proxy writes this audit too:
// one draining beside this one, still carrying exchanges it accepted before
// the handover (ADR 26-11-26-536 §3). A purge reaches only this proxy, while
// the draining one writes a purged client's rows and spools as its exchanges
// end, so each purge from now until FinishHandover is recorded to be run
// again then. The draining proxy is told nothing: it is usually the release
// this one replaces, which knows of no purge record.
func (r *Recorder) BeginHandover() {
	if r == nil || !r.enabled {
		return
	}
	r.handover.Store(true)
}

// FinishHandover runs again every purge recorded while another proxy wrote this
// audit, once nothing but this proxy does: what the draining one wrote of a
// purged client after its purge goes with it. It also takes any recorded by an
// earlier run of this proxy that never finished its handover. A purge that
// fails stays recorded, for the next call.
//
// The handover ends on the writer, behind every purge queued before it: each
// of those has recorded itself by the time the records are listed, and each
// purge after it is final. Ended from any other goroutine, a purge under way
// could read the handover as over and never be recorded, or record itself
// after the list was taken.
func (r *Recorder) FinishHandover(ctx context.Context) (int, error) {
	if r == nil || !r.enabled {
		return 0, nil
	}
	request := handoverEnd{ctx: ctx, done: make(chan handoverEndOutcome, 1)}
	if err := r.submit(ctx, request); err != nil {
		return 0, err
	}
	var outcome handoverEndOutcome
	select {
	case outcome = <-request.done:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if outcome.err != nil {
		return 0, outcome.err
	}
	var errs []error
	repurged := 0
	for _, client := range outcome.clients {
		// Outside a handover the writer forgets the record once the purge
		// has succeeded (notePurgeForHandover).
		if _, err := r.queuePurge(ctx, client, false); err != nil {
			errs = append(errs, fmt.Errorf("purge %s again: %w", client, err))
			continue
		}
		repurged++
	}
	return repurged, errors.Join(errs...)
}

// handoverEnd is FinishHandover on its way through the writer, which ends the
// handover and lists the purges it recorded.
type handoverEnd struct {
	ctx  context.Context
	done chan handoverEndOutcome
}

type handoverEndOutcome struct {
	clients []string
	err     error
}

// endHandover is the writer's half of FinishHandover. The writer is counted in
// wg, so the load that recount starts is added before Close can stop waiting.
func (r *Recorder) endHandover(request handoverEnd) {
	if r.handover.Swap(false) {
		r.recount()
	}
	var clients []string
	err := r.db.WithContext(request.ctx).Model(&HandoverPurge{}).Order("purged_at").Pluck("client_id", &clients).Error
	if err != nil {
		err = fmt.Errorf("list handover purges: %w", err)
	}
	request.done <- handoverEndOutcome{clients: clients, err: err}
}

// notePurgeForHandover keeps a purge that succeeded during a handover, to run
// it again once the handover is over, and forgets one that succeeded after: a
// purge with no other proxy writing is final. It runs on the writer with the
// purge, so a record is never written behind the purge that satisfies it.
func (r *Recorder) notePurgeForHandover(ctx context.Context, clientID string) error {
	db := r.db.WithContext(ctx)
	if r.handover.Load() {
		record := HandoverPurge{ClientID: clientID, PurgedAt: time.Now().UTC()}
		if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&record).Error; err != nil {
			return fmt.Errorf("record the purge of %s for the handover: %w", clientID, err)
		}
		return nil
	}
	if err := db.Where("client_id = ?", clientID).Delete(&HandoverPurge{}).Error; err != nil {
		return fmt.Errorf("forget the handover purge of %s: %w", clientID, err)
	}
	return nil
}

func (r *Recorder) purgeClient(ctx context.Context, clientID string) (PurgeResult, error) {
	var result PurgeResult
	var err error
	// In bounded batches (deleteBatches): a client's rows can be thousands,
	// and one statement for them all held the write lock against the other
	// proxy of a handover for minutes (#2314). A purge stopped part-way
	// fails, and its retry deletes what is left.
	if result.HTTPRows, err = r.deleteBatches(ctx, httpTable, "client_id = ?", clientID); err != nil {
		return result, fmt.Errorf("delete http audit rows of %s: %w", clientID, err)
	}
	if result.SOCKSRows, err = r.deleteBatches(ctx, socksTable, "client_id = ?", clientID); err != nil {
		return result, fmt.Errorf("delete socks audit rows of %s: %w", clientID, err)
	}
	if result.DNSRows, err = r.deleteBatches(ctx, dnsTable, "client_id = ?", clientID); err != nil {
		return result, fmt.Errorf("delete dns audit rows of %s: %w", clientID, err)
	}
	// The usage its records were summed into goes with them, rollup and
	// series too (ADR 26-12-01-953 §5): new traffic after a purge starts a
	// new series. Its WebSocket responses can be many, so they go in
	// batches as its audit rows do; the rest are a handful of rows a client.
	if _, err = r.deleteBatches(ctx, webSocketTable, "client_id = ?", clientID); err != nil {
		return result, fmt.Errorf("delete usage of %s: %w", clientID, err)
	}
	for _, model := range []any{&UsageRollup{}, &UsageSeries{}, &PlanObservation{}} {
		if err := r.db.WithContext(ctx).Where("client_id = ?", clientID).Delete(model).Error; err != nil {
			return result, fmt.Errorf("delete usage of %s: %w", clientID, err)
		}
	}
	r.forgetClient(clientID)
	r.ledger.forget(clientID)

	var errs []error
	for _, tree := range []struct{ dir, kind string }{{r.bodyDir, "bodies"}, {r.streamDir, "streams"}} {
		files, bytes, err := removeClientSpools(tree.dir, filepath.Join(tree.kind, clientID))
		result.Files += files
		result.Bytes += bytes
		if err != nil {
			errs = append(errs, err)
		}
	}
	// The running total is an estimate the next budget pass corrects; taking
	// the purged bytes off it now keeps that pass from waking for bytes that
	// are gone.
	if result.Bytes > 0 {
		if total := r.spoolBytes.Add(-result.Bytes); total < 0 {
			r.spoolBytes.Store(0)
		}
	}
	return result, errors.Join(errs...)
}

// removeClientSpools removes one client's directory of a spool tree, counting
// what it held. It goes through an os.Root, as the age sweep does, so a
// symlink planted in the tree cannot make it delete outside it. A client that
// never spooled here has no directory, which is nothing to remove.
func removeClientSpools(dir, clientDir string) (int64, int64, error) {
	if dir == "" {
		return 0, 0, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("open spool dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	var files, bytes int64
	walkErr := fs.WalkDir(root.FS(), filepath.ToSlash(clientDir), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // What cannot be read is still removed below.
		}
		if entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			files++
			bytes += info.Size()
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
		return files, bytes, fmt.Errorf("walk %s spools: %w", clientDir, walkErr)
	}
	if err := root.RemoveAll(clientDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return files, bytes, fmt.Errorf("remove %s spools: %w", clientDir, err)
	}
	return files, bytes, nil
}
