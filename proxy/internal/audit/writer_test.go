package audit

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/x/gormdb"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// holdWriteLock takes the audit database's write lock from a connection of its
// own, as another proxy of the pool does during a handover, and returns what
// lets it go.
func holdWriteLock(t *testing.T, dsn string) func() {
	t.Helper()
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("open the other writer: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	if err := pools.Write.Exec("BEGIN IMMEDIATE").Error; err != nil {
		t.Fatalf("take the write lock: %v", err)
	}
	return func() {
		if err := pools.Write.Exec("COMMIT").Error; err != nil {
			t.Fatalf("let the write lock go: %v", err)
		}
	}
}

// recordSpans is a recorder's telemetry whose spans the returned recorder keeps.
func recordSpans(t *testing.T) (*tracetest.SpanRecorder, Telemetry) {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	return spans, Telemetry{TracerProvider: provider}
}

// commits is the number of commits the writer made and the rows in them.
func commits(spans *tracetest.SpanRecorder) (count, rows int) {
	for _, span := range spans.Ended() {
		if span.Name() != "proxy.audit.commit" {
			continue
		}
		count++
		for _, attr := range span.Attributes() {
			if attr.Key == "proxy.audit.rows" {
				rows += int(attr.Value.AsInt64())
			}
		}
	}
	return count, rows
}

// What queues while the writer waits for the database is written in one
// transaction once it can: one wait for the write lock and one commit for the
// burst, not one per row, so the queue drains as fast as it fills (#2263).
func TestRecorderWritesWhatQueuedInOneCommit(t *testing.T) {
	spans, providers := recordSpans(t)
	dsn := filepath.Join(t.TempDir(), "audit.db")
	recorder, err := Open(context.Background(), dsn, 1024, true, providers)
	if err != nil {
		t.Fatal(err)
	}
	release := holdWriteLock(t, dsn)
	const n = 200
	for i := range n {
		recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, URL: fmt.Sprintf("https://example.com/%d", i), Host: "example.com"})
	}
	recorder.RecordSOCKS(SOCKSEvent{ClientID: "sandbox-1", Destination: "example.com", Port: 22, Allowed: true})
	recorder.RecordDNS(DNSEvent{ClientID: "sandbox-1", Name: "example.com"})
	time.Sleep(200 * time.Millisecond)
	release()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}

	count, rows := commits(spans)
	// The first event taken may commit on its own, before the rest queued.
	if count > 2 || rows != n+2 {
		t.Errorf("the writer made %d commits of %d rows, want at most 2 commits of %d", count, rows, n+2)
	}
	urls := readURLs(t, dsn)
	if len(urls) != n {
		t.Fatalf("%d HTTP rows written, want %d", len(urls), n)
	}
	for i, url := range urls {
		if want := fmt.Sprintf("https://example.com/%d", i); url != want {
			t.Fatalf("row %d is %q, want %q: rows are written in the order they queued", i, url, want)
		}
	}
}

// A row the database refuses costs only itself: the batch it was in is
// written again a row at a time, and every other row in it is kept.
func TestRecorderKeepsTheRestOfABatchARowIsRefusedFrom(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	reader := sdkmetric.NewManualReader()
	recorder, err := Open(context.Background(), dsn, 64, true, Telemetry{MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON http_exchanges
		WHEN NEW.url = 'https://example.com/refused' BEGIN SELECT RAISE(ABORT, 'refused'); END`).Error; err != nil {
		t.Fatal(err)
	}
	release := holdWriteLock(t, dsn)
	for _, path := range []string{"a", "b", "refused", "c", "d"} {
		recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, URL: "https://example.com/" + path, Host: "example.com"})
	}
	time.Sleep(100 * time.Millisecond)
	release()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}

	got := readURLs(t, dsn)
	want := []string{"https://example.com/a", "https://example.com/b", "https://example.com/c", "https://example.com/d"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("rows written = %v, want %v", got, want)
	}
	if drops := recorder.Drops("sandbox-1"); drops.Dropped != 1 {
		t.Errorf("Drops(sandbox-1) = %+v, want the refused row counted", drops)
	}
	var exported metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &exported); err != nil {
		t.Fatal(err)
	}
	totals := map[string]int64{}
	for _, metric := range exported.ScopeMetrics[0].Metrics {
		if sum, ok := metric.Data.(metricdata.Sum[int64]); ok {
			for _, point := range sum.DataPoints {
				totals[metric.Name] += point.Value
			}
		}
	}
	// The row alone, and before it the batch, unless it was taken on its own.
	if failures := totals["proxy.audit.write_failures"]; failures < 1 || failures > 2 {
		t.Errorf("proxy.audit.write_failures = %d, want the refused write counted", failures)
	}
	if totals["proxy.audit.dropped"] != 1 {
		t.Errorf("proxy.audit.dropped = %d, want 1", totals["proxy.audit.dropped"])
	}
}

// Another proxy holding the write lock past the busy timeout costs the batch
// another wait for it, not a wait per row: the batch is tried again whole, and
// every row in it is written once the lock is free.
func TestRecorderTriesABatchAgainWholeWhenTheLockIsHeldPastTheBusyTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("holds the write lock past the five-second busy timeout")
	}
	spans, providers := recordSpans(t)
	dsn := filepath.Join(t.TempDir(), "audit.db")
	recorder, err := Open(context.Background(), dsn, 64, true, providers)
	if err != nil {
		t.Fatal(err)
	}
	release := holdWriteLock(t, dsn)
	const n = 20
	for i := range n {
		recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, URL: fmt.Sprintf("https://example.com/%d", i), Host: "example.com"})
	}
	time.Sleep(6 * time.Second)
	release()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	if got := len(readURLs(t, dsn)); got != n {
		t.Fatalf("%d rows written, want all %d", got, n)
	}
	if drops := recorder.Drops(""); drops != (Drops{}) {
		t.Fatalf("Drops = %+v, want none", drops)
	}
	if count, _ := commits(spans); count > 2 {
		t.Errorf("the writer made %d commits, want at most 2: a held lock is not answered a row at a time", count)
	}
}

// A purge is a barrier in the batch: the client's rows queued before it are
// committed first, and so purged, however many were waiting together.
func TestRecorderCommitsWhatQueuedBeforeAPurgeFirst(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	recorder, err := Open(context.Background(), dsn, 64, true, Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	release := holdWriteLock(t, dsn)
	for i := range 10 {
		recorder.RecordHTTP(HTTPEvent{ClientID: "sbx_gone", Method: http.MethodGet, URL: fmt.Sprintf("https://example.com/gone/%d", i), Host: "example.com"})
		recorder.RecordHTTP(HTTPEvent{ClientID: "sbx_kept", Method: http.MethodGet, URL: fmt.Sprintf("https://example.com/kept/%d", i), Host: "example.com"})
	}
	purged := make(chan PurgeResult, 1)
	go func() {
		result, err := recorder.PurgeClient(context.Background(), "sbx_gone")
		if err != nil {
			t.Errorf("PurgeClient() error = %v", err)
		}
		purged <- result
	}()
	time.Sleep(100 * time.Millisecond)
	release()
	if result := <-purged; result.HTTPRows != 10 {
		t.Errorf("the purge removed %d rows, want the 10 queued before it", result.HTTPRows)
	}
	var gone, kept int64
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_gone").Count(&gone)
	recorder.db.Model(&HTTPExchange{}).Where("client_id = ?", "sbx_kept").Count(&kept)
	if gone != 0 || kept != 10 {
		t.Errorf("rows after the purge: purged client %d, other client %d; want 0 and 10", gone, kept)
	}
}

func readURLs(t *testing.T, dsn string) []string {
	t.Helper()
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer pools.Close()
	var urls []string
	if err := pools.Read.Model(&HTTPExchange{}).Order("id").Pluck("url", &urls).Error; err != nil {
		t.Fatal(err)
	}
	return urls
}
