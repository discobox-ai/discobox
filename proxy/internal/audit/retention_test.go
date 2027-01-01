package audit

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"
)

// openSweptRecorder returns a recorder whose spool directories are laid out the
// way the pool proxy lays them out, with the writer already drained.
func openSweptRecorder(t *testing.T) (*Recorder, string) {
	t.Helper()
	dir := t.TempDir()
	recorder, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 8, true, Telemetry{})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	recorder.ConfigureStreamSpool(filepath.Join(dir, "streams"), 8)
	recorder.ConfigureBodySpool(filepath.Join(dir, "bodies"))
	t.Cleanup(func() { _ = recorder.Close() })
	return recorder, dir
}

func writeSpool(t *testing.T, path string, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatalf("write spool: %v", err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

func TestSweepDropsRowsAndSpoolsPastTheWindow(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	now := time.Now().UTC()

	recorder.RecordHTTP(HTTPEvent{Time: now.Add(-72 * time.Hour), ClientID: "sbx-old", Method: http.MethodGet, Host: "old.example.com"})
	recorder.RecordHTTP(HTTPEvent{Time: now.Add(-time.Hour), ClientID: "sbx-new", Method: http.MethodGet, Host: "new.example.com"})
	recorder.RecordSOCKS(SOCKSEvent{Time: now.Add(-72 * time.Hour), ClientID: "sbx-old", Destination: "old.example.com"})
	recorder.RecordSOCKS(SOCKSEvent{Time: now.Add(-time.Hour), ClientID: "sbx-new", Destination: "new.example.com"})
	recorder.RecordDNS(DNSEvent{Time: now.Add(-72 * time.Hour), ClientID: "sbx-old", Name: "old.example.com"})
	recorder.RecordDNS(DNSEvent{Time: now.Add(-time.Hour), ClientID: "sbx-new", Name: "new.example.com"})
	drainRecorder(t, recorder)

	oldBody := filepath.Join(dir, "bodies", "bodies", "sbx-old", "response-1.bin")
	newBody := filepath.Join(dir, "bodies", "bodies", "sbx-new", "response-2.bin")
	oldStream := filepath.Join(dir, "streams", "streams", "sbx-old", "stream-1.bin")
	writeSpool(t, oldBody, now.Add(-72*time.Hour))
	writeSpool(t, newBody, now.Add(-time.Hour))
	writeSpool(t, oldStream, now.Add(-72*time.Hour))

	result, err := recorder.Sweep(context.Background(), now.Add(-48*time.Hour))
	if err != nil {
		t.Fatalf("Sweep() error = %v", err)
	}
	if result.HTTPRows != 1 || result.SOCKSRows != 1 || result.DNSRows != 1 {
		t.Fatalf("Sweep() rows = http %d socks %d dns %d, want 1 of each", result.HTTPRows, result.SOCKSRows, result.DNSRows)
	}
	if result.Files != 2 {
		t.Fatalf("Sweep() files = %d, want the two spools past the window", result.Files)
	}
	for _, path := range []string{oldBody, oldStream} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s survived the sweep", path)
		}
	}
	if _, err := os.Stat(newBody); err != nil {
		t.Fatalf("spool inside the window was reclaimed: %v", err)
	}

	var httpRows, socksRows, dnsRows int64
	recorder.db.Model(&HTTPExchange{}).Count(&httpRows)
	recorder.db.Model(&SOCKSConnect{}).Count(&socksRows)
	recorder.db.Model(&DNSQuery{}).Count(&dnsRows)
	if httpRows != 1 || socksRows != 1 || dnsRows != 1 {
		t.Fatalf("rows after sweep = http %d socks %d dns %d, want the recent one of each", httpRows, socksRows, dnsRows)
	}
}

// A spool whose audit event was dropped — the recorder drops rather than blocks
// when its queue is full — is named by no row at all. Sweeping only what rows
// name would leak it forever, which is the case that made these trees unbounded.
func TestSweepReclaimsSpoolsNoRowNames(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	now := time.Now().UTC()
	orphan := filepath.Join(dir, "bodies", "bodies", "sbx-dropped", "request-9.bin")
	writeSpool(t, orphan, now.Add(-72*time.Hour))

	if _, err := recorder.Sweep(context.Background(), now.Add(-48*time.Hour)); err != nil {
		t.Fatalf("Sweep() error = %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("a spool no row names survived the sweep")
	}
	// The per-sandbox directory goes with it: they are named by sandbox ID, so
	// leaving them accumulates one empty directory per sandbox ever hosted.
	if _, err := os.Stat(filepath.Dir(orphan)); !os.IsNotExist(err) {
		t.Fatal("the emptied per-sandbox directory survived the sweep")
	}
}

// An upgraded stream can sit open and idle for longer than the window, and it
// has no row until it closes. Reclaiming it would delete a live capture.
func TestSweepSkipsASpoolStillBeingWritten(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	now := time.Now().UTC()
	live := filepath.Join(dir, "streams", "streams", "sbx-live", "stream-live.bin")
	writeSpool(t, live, now.Add(-72*time.Hour))

	release := recorder.trackSpool("streams/sbx-live/stream-live.bin", nil)
	if _, err := recorder.Sweep(context.Background(), now.Add(-48*time.Hour)); err != nil {
		t.Fatalf("Sweep() error = %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("open spool was reclaimed out from under its stream: %v", err)
	}

	release()
	if _, err := recorder.Sweep(context.Background(), now.Add(-48*time.Hour)); err != nil {
		t.Fatalf("Sweep() error = %v", err)
	}
	if _, err := os.Stat(live); !os.IsNotExist(err) {
		t.Fatal("spool survived the sweep after its stream closed")
	}
}

func TestBeginSpoolHoldsTheFileOpenUntilClose(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	record, spool, err := recorder.BeginBody("sbx-1", BodyKindResponse)
	if err != nil {
		t.Fatalf("BeginBody() error = %v", err)
	}
	if !recorder.spoolIsOpen(record.File) {
		t.Fatal("body spool is not held open while it is being written")
	}
	if err := spool.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if recorder.spoolIsOpen(record.File) {
		t.Fatal("body spool is still held open after Close")
	}
}

func TestSweepIsANoOpForARecorderThatRecordsNothing(t *testing.T) {
	var recorder *Recorder
	if _, err := recorder.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("Sweep() on a nil recorder error = %v", err)
	}
	disabled := &Recorder{}
	result, err := disabled.Sweep(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("Sweep() on a disabled recorder error = %v", err)
	}
	if !result.Empty() {
		t.Fatalf("Sweep() on a disabled recorder reclaimed %+v", result)
	}
}

// drainRecorder flushes the asynchronous writer so the rows are on disk.
func drainRecorder(t *testing.T, recorder *Recorder) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if len(recorder.ch) == 0 {
			// The last batch may still be mid-commit; a short settle is
			// enough.
			time.Sleep(20 * time.Millisecond)
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the audit writer to drain")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// seedHTTP writes count HTTP rows of client, created and written at at, past
// the writer.
func seedHTTP(t *testing.T, recorder *Recorder, client string, at time.Time, count int) {
	t.Helper()
	rows := make([]HTTPExchange, count)
	for i := range rows {
		rows[i] = HTTPExchange{CreatedAt: at, WrittenAt: at, ClientID: client, Host: "example.com"}
	}
	if err := recorder.db.CreateInBatches(rows, 100).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// largestDelete reports the most rows one delete statement on recorder's
// database has removed since it was called.
func largestDelete(t *testing.T, recorder *Recorder) *int64 {
	t.Helper()
	var largest int64
	if err := recorder.db.Callback().Delete().After("gorm:delete").Register("test:largest", func(db *gorm.DB) {
		largest = max(largest, db.RowsAffected)
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	return &largest
}

// The sweep holds the write lock, against the other proxy of a handover, only
// as long as one bounded batch takes, and never for a scan of a whole table
// (#2314): it finds what expired by the primary key and deletes it a batch at
// a time.
func TestSweepDeletesInBoundedTransactions(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	now := time.Now().UTC()
	seedHTTP(t, recorder, "sbx-old", now.Add(-72*time.Hour), 4*writeBatchMax+1)
	seedHTTP(t, recorder, "sbx-new", now.Add(-time.Hour), 3)
	largest := largestDelete(t, recorder)

	result, err := recorder.Sweep(context.Background(), now.Add(-48*time.Hour))
	if err != nil {
		t.Fatalf("Sweep() error = %v", err)
	}
	if result.HTTPRows != 4*writeBatchMax+1 {
		t.Fatalf("Sweep() http rows = %d, want %d", result.HTTPRows, 4*writeBatchMax+1)
	}
	if *largest == 0 || *largest > writeBatchMax {
		t.Fatalf("one transaction deleted %d rows, want between 1 and %d", *largest, writeBatchMax)
	}
	var left int64
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx-new").Count(&left)
	if left != 3 {
		t.Fatalf("rows inside the window after the sweep = %d, want 3", left)
	}
}

// The boundary the sweep finds by the primary key holds whatever lies around
// it: a gap a purge left, and rows a handover's two writers wrote a few
// seconds out of order, which go only once they are past the cutoff
// themselves.
func TestSweepFindsTheCutoffByThePrimaryKey(t *testing.T) {
	recorder, _ := openSweptRecorder(t)
	now := time.Now().UTC()
	cutoff := now.Add(-48 * time.Hour)
	seedHTTP(t, recorder, "sbx-expired", now.Add(-72*time.Hour), 20)
	seedHTTP(t, recorder, "sbx-purged", now.Add(-60*time.Hour), 30)
	seedHTTP(t, recorder, "sbx-expired", cutoff.Add(-2*time.Second), 7)
	// The other writer's, queued just after the cutoff but written first.
	seedHTTP(t, recorder, "sbx-kept", cutoff.Add(time.Second), 2)
	seedHTTP(t, recorder, "sbx-expired", cutoff.Add(-time.Second), 3)
	seedHTTP(t, recorder, "sbx-kept", now.Add(-time.Minute), 5)
	if err := recorder.db.Where("client_id = ?", "sbx-purged").Delete(&HTTPExchange{}).Error; err != nil {
		t.Fatalf("purge: %v", err)
	}

	result, err := recorder.Sweep(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("Sweep() error = %v", err)
	}
	if result.HTTPRows < 27 || result.HTTPRows > 30 {
		t.Fatalf("Sweep() http rows = %d, want the 27 below the out-of-order ones, and at most the 3 past them", result.HTTPRows)
	}
	var kept int64
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx-kept").Count(&kept)
	if kept != 7 {
		t.Fatalf("rows inside the window after the sweep = %d, want 7", kept)
	}
	// What one pass left of the expired, the next takes: its cutoff has moved
	// past the rows written out of order around this one's.
	if _, err := recorder.Sweep(context.Background(), cutoff.Add(2*time.Second)); err != nil {
		t.Fatalf("Sweep() again error = %v", err)
	}
	var expired, recent int64
	recorder.db.Model(&HTTPExchange{}).Where("created_at < ?", cutoff).Count(&expired)
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx-kept").Count(&recent)
	if expired != 0 || recent != 5 {
		t.Fatalf("after the next pass: %d rows before the cutoff left, %d recent rows kept; want 0 and 5", expired, recent)
	}
}

// A sweep stops when its context ends, a drain's: what it deleted stays
// deleted, and the spool trees wait for the next pass, the proxy taking
// over's.
func TestSweepStopsWhenItsContextEnds(t *testing.T) {
	recorder, dir := openSweptRecorder(t)
	now := time.Now().UTC()
	seedHTTP(t, recorder, "sbx-old", now.Add(-72*time.Hour), 3*writeBatchMax)
	body := filepath.Join(dir, "bodies", "bodies", "sbx-old", "response-1.bin")
	writeSpool(t, body, now.Add(-72*time.Hour))

	// Stopped inside the second batch: the first stays deleted, and the
	// second, interrupted, is rolled back.
	ctx, cancel := context.WithCancel(context.Background())
	deletes := 0
	if err := recorder.db.Callback().Delete().After("gorm:delete").Register("test:cancel", func(*gorm.DB) {
		if deletes++; deletes == 2 {
			cancel()
		}
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	result, err := recorder.Sweep(ctx, now.Add(-48*time.Hour))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Sweep() error = %v, want it stopped", err)
	}
	if result.HTTPRows != deleteBatchFirst {
		t.Fatalf("Sweep() http rows = %d, want the one batch before it stopped", result.HTTPRows)
	}
	var left int64
	if err := recorder.db.Model(&HTTPExchange{}).Count(&left).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if want := int64(3*writeBatchMax - deleteBatchFirst); left != want {
		t.Fatalf("%d http rows left, want %d: the interrupted batch rolled back", left, want)
	}
	if _, err := os.Stat(body); err != nil {
		t.Fatalf("a stopped sweep went on to the spools: %v", err)
	}
}

func TestNextDeleteBatchKeepsABatchNearItsTarget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		took  time.Duration
		want  int
	}{
		// #2314's storage: about 100ms a row, so 256 rows held the lock 25s.
		{"slow rows shrink it to the target", writeBatchMax, 25600 * time.Millisecond, 10},
		{"a row past the target still deletes one", 1, 3 * deleteBatchTarget, 1},
		{"near the target it stays", 100, deleteBatchTarget * 3 / 4, 100},
		{"well under it grows back", 10, deleteBatchTarget / 10, 20},
		{"never past writeBatchMax", writeBatchMax, time.Millisecond, writeBatchMax},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextDeleteBatch(tc.limit, tc.took); got != tc.want {
				t.Fatalf("nextDeleteBatch(%d, %s) = %d, want %d", tc.limit, tc.took, got, tc.want)
			}
		})
	}
}
