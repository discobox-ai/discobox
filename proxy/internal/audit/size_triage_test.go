package audit

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// One sandbox sending requests no faster than the writer commits them loses
// none to the queue, and still cannot grow the audit database past a bound.
// The bound is set to 64 MiB, so the test reaches it in a few seconds.
func TestRecorderBoundsWhatOneSandboxAddsToTheDatabase(t *testing.T) {
	const (
		rows     = 2048
		batch    = 32
		urlBytes = 64 << 10
		bound    = 64 << 20
	)
	dir := t.TempDir()
	recorder, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 256, true)
	if err != nil {
		t.Fatal(err)
	}
	recorder.ConfigureBound(bound)
	t.Cleanup(func() { _ = recorder.Close() })
	size := func() int64 {
		var total int64
		for _, name := range []string{"audit.db", "audit.db-wal"} {
			if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
				total += info.Size()
			}
		}
		return total
	}
	path := strings.Repeat("a", urlBytes)
	for i := range rows {
		recorder.RecordHTTP(HTTPEvent{ClientID: "flooder", Method: http.MethodGet, URL: "https://denied.example/" + strconv.Itoa(i) + "/" + path, Host: "denied.example", Blocked: true})
		if (i+1)%batch != 0 {
			continue
		}
		// Let the writer catch up, so the queue never fills.
		for deadline := time.Now().Add(30 * time.Second); ; {
			var written int64
			if err := recorder.db.Model(&HTTPExchange{}).Count(&written).Error; err != nil {
				t.Fatal(err)
			}
			if written+int64(recorder.Drops("flooder").Dropped) >= int64(i+1) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("writer stalled at %d of %d rows", written, i+1)
			}
			time.Sleep(time.Millisecond)
		}
	}
	var written int64
	if err := recorder.db.Model(&HTTPExchange{}).Count(&written).Error; err != nil {
		t.Fatal(err)
	}
	grown := size()
	if grown > bound {
		t.Errorf("one sandbox grew the database to %d MiB with %d rows, %d dropped; want at most %d MiB", grown>>20, written, recorder.Drops("flooder").Dropped, bound>>20)
	}
	// The age sweep removes every row and the file keeps its size.
	if _, err := recorder.Sweep(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	t.Logf("after sweeping every row: %d MiB", size()>>20)
}
