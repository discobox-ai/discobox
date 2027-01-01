package audit

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/auditid"
)

func openBounded(t *testing.T, dsn string, bound int64) *Recorder {
	t.Helper()
	recorder, err := Open(context.Background(), dsn, 4096, true)
	if err != nil {
		t.Fatal(err)
	}
	recorder.ConfigureBound(bound)
	t.Cleanup(func() { _ = recorder.Close() })
	return recorder
}

// written waits until the writer has committed every row queued before it.
func written(t *testing.T, recorder *Recorder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Lookups are taken only when the other queue is empty.
	for len(recorder.dnsCh) > 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	// A usage change runs once the rows gathered before it are committed.
	if err := recorder.writeUsage(ctx, "", func(*gorm.DB, *settlement) error { return nil }); err != nil {
		t.Fatalf("wait for the writer: %v", err)
	}
}

// databaseBytes is the pages in use, freed ones left out.
func databaseBytes(t *testing.T, recorder *Recorder) int64 {
	t.Helper()
	var pages, free int64
	if err := recorder.db.Raw("PRAGMA page_count").Scan(&pages).Error; err != nil {
		t.Fatal(err)
	}
	if err := recorder.db.Raw("PRAGMA freelist_count").Scan(&free).Error; err != nil {
		t.Fatal(err)
	}
	return (pages - free) * pageBytes
}

// chargedBytes is the sum of every row's charge, read from the rows.
func chargedBytes(t *testing.T, recorder *Recorder) int64 {
	t.Helper()
	var total int64
	for table := range countedTables {
		var sum int64
		if err := recorder.db.Table(countedModels[table].name).Select("COALESCE(SUM(charge), 0)").Scan(&sum).Error; err != nil {
			t.Fatal(err)
		}
		total += sum
	}
	return total
}

func headersOf(n int, size int) http.Header {
	headers := http.Header{}
	for i := range n {
		headers.Set(fmt.Sprintf("X-Header-%02d", i), strings.Repeat("v", size))
	}
	return headers
}

// largestSent is a request at every limit a sent one is held to.
func largestSent(client string) HTTPEvent {
	full := headersOf(16, DefaultHeaderBytes/16-64)
	return HTTPEvent{
		ClientID: client, Method: http.MethodGet, URL: "https://origin.example/" + strings.Repeat("u", RequestLineBytes-26),
		ForwardedURL: strings.Repeat("f", RequestLineBytes-3), Host: strings.Repeat("h", 4096), Status: 200,
		RequestHeaders: full, ResponseHeaders: full, CacheKey: strings.Repeat("k", RequestLineBytes-26),
		CacheError: strings.Repeat("e", 4096), RequestBodyError: strings.Repeat("e", 4096), ResponseBodyError: strings.Repeat("e", 4096),
		UpgradeType: strings.Repeat("t", 4096),
		Tunnel:      Tunnel{ServerName: strings.Repeat("s", 4096), ALPN: strings.Repeat("a", 4096), TLSVersions: strings.Repeat("1", 4096), Error: strings.Repeat("e", 4096)},
	}
}

// What a client is charged is never less than what its rows add to the file,
// for every kind of row, at the largest one, and for rows of mixed sizes.
func TestChargeIsNeverLessThanWhatRowsAddToTheFile(t *testing.T) {
	// mixed is a number below n that varies with i and is the same in every run.
	mixed := func(i, n int) int {
		h := uint64(i+1) * 0x9e3779b97f4a7c15
		return int((h ^ h>>29) % uint64(n))
	}
	host := func(i int) string { return fmt.Sprintf("host-%d.example", (i*7919)%1000) }
	cases := []struct {
		name string
		rows int
		// tight is the most the charge may be, as a multiple of the growth.
		tight  float64
		record func(r *Recorder, i int)
	}{
		{"refused without headers", 6000, 1.6, func(r *Recorder, _ int) {
			r.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, URL: "https://denied.example/", Host: "denied.example", Status: 403, Blocked: true, BlockedReason: "host denied"})
		}},
		{"32 headers", 3000, 1.3, func(r *Recorder, i int) {
			r.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, URL: "https://" + host(i) + "/path", Host: host(i), Status: 200, RequestHeaders: headersOf(16, 60), ResponseHeaders: headersOf(16, 60)})
		}},
		{"largest", 300, 1.3, func(r *Recorder, _ int) { r.RecordHTTP(largestSent("sandbox-1")) }},
		{"mixed sizes and clients", 5000, 1.8, func(r *Recorder, i int) {
			r.RecordHTTP(HTTPEvent{ClientID: fmt.Sprintf("sandbox-%d", mixed(i, 8)), Method: http.MethodGet, Host: host(mixed(i, 1000)),
				URL: "https://origin.example/" + strings.Repeat("u", mixed(i, 9000)), Status: 200, Duration: time.Duration(mixed(i, 1<<40))})
		}},
		// Each large row leaves a page the small one before it could not fill.
		{"alternating small and page-sized", 4000, 1.8, func(r *Recorder, i int) {
			r.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, Host: host(i), URL: strings.Repeat("u", (i%2)*3500), Status: 200})
		}},
		{"socks", 6000, 1.8, func(r *Recorder, i int) {
			r.RecordSOCKS(SOCKSEvent{ClientID: "sandbox-1", Destination: host(i), Port: 443, Allowed: true})
		}},
		{"ssh commands", 4000, 1.8, func(r *Recorder, i int) {
			r.RecordSOCKS(SOCKSEvent{ClientID: "sandbox-1", Destination: host(i), Port: 22, Allowed: true, Operation: "ssh-exec",
				Detail: strings.Repeat("c", mixed(i, 9000)), ConnectionID: fmt.Sprintf("connection-%d", i/10)})
		}},
		{"model response read by the extractor", 3000, 3, func(r *Recorder, i int) {
			r.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodPost, URL: "https://api.example/v1/messages", Host: "api.example", Status: 200, UsageFormat: "anthropic-messages",
				RequestHeaders: headersOf(mixed(i, 12), 60)})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
			tc.record(recorder, 0)
			written(t, recorder)
			empty, charged := databaseBytes(t, recorder), chargedBytes(t, recorder)
			for i := 1; i <= tc.rows; i++ {
				tc.record(recorder, i)
				if i%1000 == 0 {
					written(t, recorder)
				}
			}
			written(t, recorder)
			if strings.HasPrefix(tc.name, "model") {
				// The extractor writes the longest text it can into each.
				var ids []int64
				if err := recorder.db.Model(&HTTPExchange{}).Pluck("id", &ids).Error; err != nil {
					t.Fatal(err)
				}
				for _, id := range ids {
					next := shapeUsage(largestUsage(Usage{Format: "anthropic-messages"}))
					if err := recorder.settle(context.Background(), func(tx *gorm.DB, s *settlement) error {
						return s.updateExchange(tx, auditid.ExchangeID(id), next)
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if drops := recorder.Drops(""); drops != (Drops{}) {
				t.Fatalf("dropped %+v", drops)
			}
			growth, charge := databaseBytes(t, recorder)-empty, chargedBytes(t, recorder)-charged
			t.Logf("%d rows: %d bytes a row, charged %d (%.2f)", tc.rows, growth/int64(tc.rows), charge/int64(tc.rows), float64(charge)/float64(growth))
			// The last page of the table was partly filled before it was counted.
			if charge+pageBytes < growth {
				t.Errorf("rows charged %d bytes added %d to the file", charge, growth)
			}
			if float64(charge) > tc.tight*float64(growth) {
				t.Errorf("rows charged %d bytes added only %d to the file, want at most %.1f times", charge, growth, tc.tight)
			}
			if got := recorder.Bound("").Bytes.Total(); got != chargedBytes(t, recorder) {
				t.Errorf("the ledger holds %d, the rows %d", got, chargedBytes(t, recorder))
			}
		})
	}
	t.Run("dns", func(t *testing.T) {
		t.Parallel()
		chargesCoverGrowth(t, 5000, func(i int) (any, footprint, countedTable) {
			row := dnsRow(DNSEvent{ClientID: "sandbox-1", Name: host(i), Type: "A", RCode: "NOERROR", Answers: []string{"192.0.2.1", "192.0.2.2"}, Duration: time.Millisecond})
			return row, footprintOf(row), dnsTable
		})
	})
	t.Run("websocket response", func(t *testing.T) {
		t.Parallel()
		chargesCoverGrowth(t, 5000, func(i int) (any, footprint, countedTable) {
			row := &WebSocketResponse{CreatedAt: time.Now(), ClientID: "sandbox-1", StreamSessionID: fmt.Sprintf("session-%d", i/50), Position: int64(i),
				Usage: Usage{State: UsageStateRecorded, Format: "openai-responses", Version: 1, Model: "model", ResponseID: fmt.Sprintf("resp_%032d", i), InputTokens: 100000}}
			return row, footprintOf(row), webSocketTable
		})
	})
}

// chargesCoverGrowth inserts rows straight into a table: DNS rows past their
// rate limit, and WebSocket responses, which the extractor writes.
func chargesCoverGrowth(t *testing.T, rows int, build func(i int) (any, footprint, countedTable)) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
	before := databaseBytes(t, recorder)
	var charge int64
	for start := 0; start < rows; start += 250 {
		if err := recorder.settle(context.Background(), func(tx *gorm.DB, s *settlement) error {
			for i := start; i < start+250; i++ {
				row, size, table := build(i)
				charge += s.charge(table, size, table == webSocketTable)
				if err := tx.Create(row).Error; err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	growth := databaseBytes(t, recorder) - before
	t.Logf("%d rows: %d bytes a row, charged %d (%.2f)", rows, growth/int64(rows), charge/int64(rows), float64(charge)/float64(growth))
	if charge < growth {
		t.Errorf("rows charged %d bytes added %d to the file", charge, growth)
	}
	if charge > 3*growth {
		t.Errorf("rows charged %d bytes added only %d to the file", charge, growth)
	}
}
