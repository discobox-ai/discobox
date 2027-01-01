package audit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/x/gormdb"
	"gorm.io/gorm"
)

// A purge takes everything one client's audit holds, rows and spools, and
// nothing of any other client's (ADR 26-11-14-896 §5). The rows still queued
// when it is asked for are written before it runs, so none lands after it.
func TestPurgeClientRemovesOnlyThatClientsRowsAndSpools(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	now := time.Now().UTC()

	for _, client := range []string{"sbx_gone", "sbx_kept"} {
		recorder.RecordHTTP(HTTPEvent{Time: now, ClientID: client, Method: http.MethodGet, Host: "example.com"})
		recorder.RecordSOCKS(SOCKSEvent{Time: now, ClientID: client, Destination: "example.com"})
		recorder.RecordDNS(DNSEvent{Time: now, ClientID: client, Name: "example.com"})
	}
	goneBody := filepath.Join(dir, "bodies", "bodies", "sbx_gone", "response-1.bin")
	goneStream := filepath.Join(dir, "streams", "streams", "sbx_gone", "stream-1.bin")
	keptBody := filepath.Join(dir, "bodies", "bodies", "sbx_kept", "response-2.bin")
	for _, path := range []string{goneBody, goneStream, keptBody} {
		writeSpool(t, path, now)
	}

	// No drain first: the purge's place in the writer's queue is what
	// keeps a row queued before it from being written after it.
	result, err := recorder.PurgeClient(context.Background(), "sbx_gone")
	if err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	if result.HTTPRows != 1 || result.SOCKSRows != 1 || result.DNSRows != 1 || result.Files != 2 {
		t.Errorf("PurgeClient() = %+v, want one row of each kind and two files", result)
	}
	for _, path := range []string{filepath.Dir(goneBody), filepath.Dir(goneStream)} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s survived the purge (stat error %v)", path, err)
		}
	}
	if _, err := os.Stat(keptBody); err != nil {
		t.Errorf("another client's spool was removed: %v", err)
	}
	drainRecorder(t, recorder)
	for _, model := range []any{&HTTPExchange{}, &SOCKSConnect{}, &DNSQuery{}} {
		var gone, kept int64
		recorder.db.Model(model).Where("client_id = ?", "sbx_gone").Count(&gone)
		recorder.db.Model(model).Where("client_id = ?", "sbx_kept").Count(&kept)
		if gone != 0 || kept != 1 {
			t.Errorf("%T rows after the purge: purged client %d, other client %d; want 0 and 1", model, gone, kept)
		}
	}

	// A purge is repeated until it is confirmed, so one that finds nothing
	// succeeds.
	again, err := recorder.PurgeClient(context.Background(), "sbx_gone")
	if err != nil {
		t.Fatalf("a repeated PurgeClient() error = %v", err)
	}
	if again != (PurgeResult{}) {
		t.Errorf("a repeated PurgeClient() = %+v, want nothing removed", again)
	}
}

// A spool of the client's still being written is closed before its file is
// deleted, so nothing writes into it afterwards and its hold is released.
func TestPurgeClientClosesTheClientsOpenSpools(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	record, spool, err := recorder.BeginBody("sbx_gone", BodyKindRequest)
	if err != nil {
		t.Fatalf("BeginBody() error = %v", err)
	}
	if _, err := spool.Write([]byte("in flight")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if _, err := recorder.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	if recorder.spoolIsOpen(record.File) {
		t.Error("the purged client's spool is still tracked open")
	}
	if _, err := spool.Write([]byte("after")); err == nil {
		t.Error("a write into the purged client's spool succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "bodies", filepath.FromSlash(record.File))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the open spool's file survived the purge (stat error %v)", err)
	}
}

// A client ID names a directory of each spool tree, so one that is not a
// single path element is refused rather than resolved.
func TestPurgeClientRefusesAPath(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	for _, client := range []string{"", "..", "a/b", "/"} {
		if _, err := recorder.PurgeClient(context.Background(), client); err == nil {
			t.Errorf("PurgeClient(%q) succeeded", client)
		}
	}
}

// Closing a spool does not end its exchange: its row is written when the
// exchange ends, which for a purged sandbox's upgraded stream can be long
// after the purge. That row is dropped, and the spool it names with it, so
// nothing of the client's lands after its purge.
func TestPurgeClientDropsRowsOfExchangesThatEndAfterIt(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	record, spool, err := recorder.BeginBody("sbx_gone", BodyKindResponse)
	if err != nil {
		t.Fatalf("BeginBody() error = %v", err)
	}
	if _, err := recorder.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	// The exchange ends now, and its owner records it as it always does.
	_ = spool.Close()
	recorder.RecordHTTP(HTTPEvent{Time: time.Now(), ClientID: "sbx_gone", Method: http.MethodGet, Host: "example.com", ResponseBodyFile: record.File})
	recorder.RecordDNS(DNSEvent{Time: time.Now(), ClientID: "sbx_gone", Name: "example.com"})
	recorder.RecordHTTP(HTTPEvent{Time: time.Now(), ClientID: "sbx_kept", Method: http.MethodGet, Host: "example.com"})
	drainRecorder(t, recorder)

	var gone, kept int64
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_gone").Count(&gone)
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_kept").Count(&kept)
	if gone != 0 || kept != 1 {
		t.Errorf("rows after the purge: purged client %d, other client %d; want 0 and 1", gone, kept)
	}
	var dns int64
	recorder.db.Model(&DNSQuery{}).Where("client_id = ?", "sbx_gone").Count(&dns)
	if dns != 0 {
		t.Errorf("a lookup of the purged client's was written after its purge")
	}
	if _, err := os.Stat(filepath.Join(dir, "bodies", filepath.FromSlash(record.File))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the late row's spool survived (stat error %v)", err)
	}
}

// Under a handover two proxies write one audit: the new one serves the control
// API, so a purge reaches only it, while the draining one still carries the
// client's exchanges (ADR 26-11-26-536 §3). What the draining one writes of the
// client once its exchanges end must not outlive the purge either.
func TestPurgeClientHoldsAgainstADrainingProxyOfTheSameAudit(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Windows refuses to remove a spool another recorder holds open, and
		// no pool hands over there: a handover takes Linux's open file
		// description locks (pool-agent/handover).
		t.Skip("a pool proxy hands over on Linux alone")
	}
	active, dir := openSweptRecorder(t)
	draining, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 8, true, Telemetry{})
	if err != nil {
		t.Fatalf("Open() the draining recorder: %v", err)
	}
	draining.ConfigureStreamSpool(filepath.Join(dir, "streams"), 8)
	draining.ConfigureBodySpool(filepath.Join(dir, "bodies"))
	t.Cleanup(func() { _ = draining.Close() })
	// The active proxy knows another writes the audit beside it (SweepGate).
	active.BeginHandover()

	// An exchange the draining proxy accepted before the handover, still open.
	record, spool, err := draining.BeginBody("sbx_gone", BodyKindResponse)
	if err != nil {
		t.Fatalf("BeginBody() error = %v", err)
	}
	if _, err := active.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	// The exchange ends on the draining proxy, which records it as it always does.
	if _, err := spool.Write([]byte("after the purge")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	_ = spool.Close()
	draining.RecordHTTP(HTTPEvent{Time: time.Now(), ClientID: "sbx_gone", Method: http.MethodGet, Host: "example.com", ResponseBodyFile: record.File})
	// A second request on a MITM'd tunnel it still carries spools anew.
	late, lateSpool, err := draining.BeginBody("sbx_gone", BodyKindRequest)
	if err != nil {
		t.Fatalf("BeginBody() after the purge: %v", err)
	}
	_, _ = lateSpool.Write([]byte("late"))
	_ = lateSpool.Close()
	draining.RecordHTTP(HTTPEvent{Time: time.Now(), ClientID: "sbx_gone", Method: http.MethodPost, Host: "example.com", RequestBodyFile: late.File})
	if err := draining.Close(); err != nil {
		t.Fatalf("Close() the draining recorder: %v", err)
	}
	// The draining proxy has exited: the handover is over.
	if repurged, err := active.FinishHandover(context.Background()); err != nil || repurged != 1 {
		t.Fatalf("FinishHandover() = %d, %v; want 1 purge run again", repurged, err)
	}

	var rows int64
	active.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_gone").Count(&rows)
	if rows != 0 {
		t.Errorf("the draining proxy wrote %d row(s) of the purged client after its purge, want 0", rows)
	}
	clientSpools := filepath.Join(dir, "bodies", "bodies", "sbx_gone")
	if entries, err := os.ReadDir(clientSpools); err == nil && len(entries) > 0 {
		t.Errorf("the purged client's spool tree holds %d file(s) after the draining proxy exited, want none", len(entries))
	}
}

// A purge during a handover is a row, so a proxy restarted before the draining
// one exits still runs it again; and a purge with no handover is final, leaving
// nothing to run again.
func TestHandoverPurgeOutlivesARestartAndOnlyAHandoverRecordsOne(t *testing.T) {
	first, dir := openSweptRecorder(t)
	if _, err := first.PurgeClient(context.Background(), "sbx_alone"); err != nil {
		t.Fatalf("PurgeClient() outside a handover: %v", err)
	}
	first.BeginHandover()
	if _, err := first.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() during the handover: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// The draining proxy writes a row of the client after its purge.
	restarted, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 8, true, Telemetry{})
	if err != nil {
		t.Fatalf("Open() the restarted recorder: %v", err)
	}
	restarted.ConfigureBodySpool(filepath.Join(dir, "bodies"))
	t.Cleanup(func() { _ = restarted.Close() })
	if err := restarted.db.Create(&HTTPExchange{CreatedAt: time.Now().UTC(), ClientID: "sbx_gone", Method: http.MethodGet, Host: "example.com"}).Error; err != nil {
		t.Fatalf("write the draining proxy's row: %v", err)
	}
	restarted.BeginHandover()
	if repurged, err := restarted.FinishHandover(context.Background()); err != nil || repurged != 1 {
		t.Fatalf("FinishHandover() = %d, %v; want only the purge made during the handover", repurged, err)
	}
	var rows, records int64
	restarted.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_gone").Count(&rows)
	restarted.db.Model(&HandoverPurge{}).Count(&records)
	if rows != 0 || records != 0 {
		t.Errorf("after the handover: %d row(s) of the purged client, %d purge(s) still recorded; want 0 and 0", rows, records)
	}
	if repurged, err := restarted.FinishHandover(context.Background()); err != nil || repurged != 0 {
		t.Errorf("a second FinishHandover() = %d, %v; want nothing left to run", repurged, err)
	}
}

// holdWriter stalls the recorder's writer at its next database statement by
// taking the write pool's one connection, until the returned release runs: a
// writer slower than any caller's deadline, without racing a clock.
func holdWriter(t *testing.T, recorder *Recorder) func() {
	t.Helper()
	sqlDB, err := recorder.db.DB()
	if err != nil {
		t.Fatalf("DB() error = %v", err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn() error = %v", err)
	}
	var once sync.Once
	release := func() { once.Do(func() { _ = conn.Close() }) }
	t.Cleanup(release)
	return release
}

// stallWriter holds the writer (holdWriter) and returns once the writer is
// waiting on the held connection with one row in hand, so it takes nothing
// more from the queue until release. Without the wait the writer keeps
// gathering what is queued into its batch, and only blocks once it finds the
// queue empty, which under -race can be after most of a test's events.
func stallWriter(t *testing.T, recorder *Recorder) func() {
	t.Helper()
	sqlDB, err := recorder.db.DB()
	if err != nil {
		t.Fatalf("DB() error = %v", err)
	}
	release := holdWriter(t, recorder)
	waits := sqlDB.Stats().WaitCount
	recorder.RecordHTTP(HTTPEvent{Time: time.Now().UTC(), ClientID: "sbx_stall", Method: http.MethodGet, Host: "example.com"})
	deadline := time.Now().Add(5 * time.Second)
	for sqlDB.Stats().WaitCount == waits {
		if time.Now().After(deadline) {
			t.Fatal("the writer never waited on the held connection")
		}
		time.Sleep(time.Millisecond)
	}
	return release
}

// A purge waits behind every event queued before it, and a writer slower than
// the caller's deadline means the caller gives up before its turn comes. The
// purge must still be carried out when the writer reaches it: the caller only
// retries, and a retry queued behind the same backlog would give up the same
// way, so a box's deletion would never be confirmed.
func TestPurgeClientTheCallerGaveUpOnStillRuns(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	release := holdWriter(t, recorder)
	recorder.RecordHTTP(HTTPEvent{Time: time.Now().UTC(), ClientID: "sbx_gone", Method: http.MethodGet, Host: "example.com"})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := recorder.PurgeClient(ctx, "sbx_gone"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PurgeClient() behind a held writer error = %v, want the caller's deadline", err)
	}
	release()
	// A purge queued after it answers only once the writer has run it.
	if _, err := recorder.PurgeClient(context.Background(), "sbx_barrier"); err != nil {
		t.Fatalf("PurgeClient() of the barrier error = %v", err)
	}

	var gone int64
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_gone").Count(&gone)
	if gone != 0 {
		t.Errorf("rows of the purged client once the writer reached its purge = %d, want 0", gone)
	}
}

// The retry that confirms a purge the writer has already run answers without
// waiting its turn, rather than queuing behind a backlog it would give up on
// again. It is still queued: a row of the client's dropped from a full queue
// never reaches the writer, and the spool it named is the queued purge's to
// remove.
func TestPurgeClientRepeatedAfterItRanAnswersBehindAHeldWriter(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	recorder.RecordHTTP(HTTPEvent{Time: time.Now().UTC(), ClientID: "sbx_gone", Method: http.MethodGet, Host: "example.com"})
	if _, err := recorder.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	// The spool of an exchange that ended after the purge and whose row was
	// dropped from a full queue: nothing but a purge removes it now.
	leftover := filepath.Join(dir, "bodies", "bodies", "sbx_gone", "response-late.bin")
	writeSpool(t, leftover, time.Now())

	release := holdWriter(t, recorder)
	recorder.RecordHTTP(HTTPEvent{Time: time.Now().UTC(), ClientID: "sbx_busy", Method: http.MethodGet, Host: "example.com"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	again, err := recorder.PurgeClient(ctx, "sbx_gone")
	if err != nil {
		t.Fatalf("a repeated PurgeClient() behind a held writer error = %v, want it answered at once", err)
	}
	if again != (PurgeResult{}) {
		t.Errorf("a repeated PurgeClient() = %+v, want nothing reported", again)
	}
	release()

	// The queue empties when the writer takes the purge, before it has run.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := os.Stat(filepath.Dir(leftover))
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the purged client's late spool survived the repeated purge (stat error %v)", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The retry that confirms a purge the writer has already run does not wait for
// room in a full queue either: one write stuck past the caller's deadline
// would otherwise keep a box's deletion from being confirmed, as waiting its
// turn did.
func TestPurgeClientRepeatedAfterItRanAnswersBehindAFullQueue(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	if _, err := recorder.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	release := stallWriter(t, recorder)
	// More than the queue's eight, behind the writer's one row in hand, from
	// a client each: one client alone fills only half of it.
	for i := range 2 * cap(recorder.ch) {
		recorder.RecordHTTP(HTTPEvent{Time: time.Now().UTC(), ClientID: fmt.Sprintf("sbx_busy%d", i), Method: http.MethodGet, Host: "example.com"})
	}
	if len(recorder.ch) != cap(recorder.ch) {
		t.Fatalf("queue holds %d of %d, want it full", len(recorder.ch), cap(recorder.ch))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := recorder.PurgeClient(ctx, "sbx_gone"); err != nil {
		t.Fatalf("a repeated PurgeClient() behind a full queue error = %v, want it answered at once", err)
	}
	release()
}

// A purge that has started is not cut short when its caller's deadline
// passes: on a slow database the delete outlasts the request, and one
// interrupted and rolled back each time (SQLITE_INTERRUPT) would start from
// nothing on every retry and never finish.
func TestPurgeClientIsNotInterruptedWhenItsCallerGivesUp(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	recorder.RecordHTTP(HTTPEvent{Time: time.Now().UTC(), ClientID: "sbx_gone", Method: http.MethodGet, Host: "example.com"})
	drainRecorder(t, recorder)

	// Another connection holds the database's write lock, so the purge's
	// delete waits on it (within the busy timeout) while its caller gives up.
	other, err := gormdb.Open(gormdb.Config{DSN: filepath.Join(dir, "audit.db")})
	if err != nil {
		t.Fatalf("open a second connection: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	sqlDB, err := other.Write.DB()
	if err != nil {
		t.Fatalf("DB() error = %v", err)
	}
	lock, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn() error = %v", err)
	}
	defer func() { _ = lock.Close() }()
	if _, err := lock.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("BEGIN EXCLUSIVE: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := recorder.PurgeClient(ctx, "sbx_gone"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PurgeClient() waiting on the lock error = %v, want the caller's deadline", err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := lock.ExecContext(context.Background(), "COMMIT"); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	// The writer remembers a purge only once it has succeeded.
	deadline := time.Now().Add(5 * time.Second)
	for !recorder.remembersPurge("sbx_gone") {
		if time.Now().After(deadline) {
			t.Fatal("the purge its caller gave up on did not complete")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var gone int64
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_gone").Count(&gone)
	if gone != 0 {
		t.Errorf("rows of the purged client after its caller gave up mid-delete = %d, want 0", gone)
	}
}

// A purge holds the database's write lock for as long as its transaction runs,
// against the other proxy of a handover, so it commits in bounded batches.
func TestPurgeClientDeletesInBoundedTransactions(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	for range 4 * writeBatchMax {
		if err := recorder.db.Create(&HTTPExchange{CreatedAt: time.Now(), ClientID: "sbx_gone", Host: "example.com"}).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	var largest int64
	if err := recorder.db.Callback().Delete().After("gorm:delete").Register("test:count", func(db *gorm.DB) {
		largest = max(largest, db.RowsAffected)
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := recorder.PurgeClient(context.Background(), "sbx_gone"); err != nil {
		t.Fatalf("PurgeClient() error = %v", err)
	}
	if largest > writeBatchMax {
		t.Fatalf("one transaction deleted %d rows, want at most %d", largest, writeBatchMax)
	}
}

// A proxy closing (after a drain) gives up the purge its writer is running and
// any still queued, rather than run them on the closing process for as long as
// they take: it must exit, and the purge's caller retries against the proxy
// that took over (#2314). A purge given up is not remembered, so that retry is
// not answered as done.
func TestCloseGivesUpAPurgeUnderWay(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	release := holdWriter(t, recorder)
	defer release()

	purged := make(chan error, 1)
	go func() {
		_, err := recorder.PurgeClient(context.Background(), "sbx_gone")
		purged <- err
	}()
	// Queued and taken by the writer, which waits for the held connection.
	sqlDB, err := recorder.db.DB()
	if err != nil {
		t.Fatalf("DB() error = %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); sqlDB.Stats().WaitCount == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the writer never took the purge")
		}
	}
	closed := make(chan error, 1)
	go func() { closed <- recorder.Close() }()
	select {
	case err := <-purged:
		if err == nil {
			t.Fatal("PurgeClient() succeeded though the recorder closed under it")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not give up the purge under way")
	}
	if recorder.remembersPurge("sbx_gone") {
		t.Fatal("a purge given up is remembered as done")
	}
	release()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not return")
	}
}

// A closing recorder writes out what is queued for a bounded time, then gives
// up the rest, counted as dropped and reported by Close: a proxy closing after
// its drain wrote a full queue for hours on a slow disk, holding the write
// lock in turns with the proxy that took over (#2314).
func TestCloseGivesUpWritingTheQueuePastItsBound(t *testing.T) {
	dir := t.TempDir()
	recorder, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 64, true, Telemetry{})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	recorder.flushBound = 100 * time.Millisecond
	release := holdWriter(t, recorder)
	defer release()
	for range 10 {
		recorder.RecordHTTP(HTTPEvent{Time: time.Now().UTC(), ClientID: "sbx_late", Method: http.MethodGet, Host: "example.com"})
	}

	closed := make(chan error, 1)
	go func() { closed <- recorder.Close() }()
	select {
	case err := <-closed:
		if err == nil || !strings.Contains(err.Error(), "10 queued events not written") {
			t.Fatalf("Close() error = %v, want the 10 events it gave up", err)
		}
		// No stream was open: the bound having passed is no reason to
		// report one.
		if strings.Contains(err.Error(), "upgraded-stream") {
			t.Fatalf("Close() error = %v, reports a stream spool though none was open", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() went on writing past its bound")
	}
	if drops := recorder.Drops("sbx_late"); drops.Dropped != 10 {
		t.Fatalf("drops = %+v, want the 10 events counted", drops)
	}
}

// An upgraded stream whose exchange never ended keeps its spool open, and
// Close waits for that spool only within the same bound: a proxy closing after
// its drain must exit, and the spool stays as far as it was written.
func TestCloseLeavesAStreamSpoolStillOpenPastItsBound(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	recorder.flushBound = 100 * time.Millisecond
	_, session, err := recorder.BeginUpgradeStream("sbx_stream", "websocket", "", "")
	if err != nil {
		t.Fatalf("BeginUpgradeStream() error = %v", err)
	}
	session.RecordChunk(StreamClientToServer, []byte("hello"))
	defer func() { _ = session.Close() }()

	closed := make(chan error, 1)
	go func() { closed <- recorder.Close() }()
	select {
	case err := <-closed:
		if err == nil || !strings.Contains(err.Error(), "upgraded-stream spools still being written") {
			t.Fatalf("Close() error = %v, want the stream spool it left", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() waited on an open stream spool past its bound")
	}
}
