package audit

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/wsrecord"
	"gorm.io/gorm"
)

func request(client string, urlBytes int) HTTPEvent {
	return HTTPEvent{ClientID: client, Method: http.MethodGet, URL: "https://origin.example/" + strings.Repeat("u", urlBytes), Host: "origin.example", Status: 200}
}

// sendUntilRefused admits and records exchanges until one is refused.
func sendUntilRefused(t *testing.T, recorder *Recorder, client string) int {
	t.Helper()
	for sent := range 100000 {
		event := request(client, 2000)
		admission, ok := recorder.AdmitHTTP(event, 1)
		if !ok {
			return sent
		}
		event.Admission = admission
		recorder.RecordHTTP(event)
		admission.Release()
		if sent%16 == 0 {
			written(t, recorder)
		}
	}
	t.Fatal("nothing was refused")
	return 0
}

func reasons(t *testing.T, recorder *Recorder, client string) map[string]int {
	t.Helper()
	written(t, recorder)
	var rows []HTTPExchange
	if err := recorder.db.Where("client_id = ? AND blocked", client).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, row := range rows {
		out[row.BlockedReason]++
	}
	return out
}

// A client past its bound has its requests refused and counted, its rows stay
// within the bound, its trail says so once, and no other client is touched.
// Room returns as its rows are swept.
func TestRequestsPastTheBoundAreRefused(t *testing.T) {
	const bound = 1 << 20
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), bound)
	sent := sendUntilRefused(t, recorder, "flooder")
	for range 5 {
		if _, ok := recorder.AdmitHTTP(request("flooder", 2000), 1); ok {
			t.Fatal("a request past the bound was admitted")
		}
	}
	if _, ok := recorder.AdmitSOCKS(SOCKSEvent{ClientID: "flooder", Destination: strings.Repeat("d", 500), Port: 1}); !ok {
		t.Log("the bound had no room for a SOCKS connect either")
	}
	written(t, recorder)
	status := recorder.Bound("flooder")
	if sent < 100 || status.RefusedRequests < 6 || status.MaxBytes != bound || status.Bytes.Total() > bound {
		t.Fatalf("sent %d, status %+v", sent, status)
	}
	if got := reasons(t, recorder, "flooder"); got[noticeReasons[noticeRequests]] != 1 {
		t.Fatalf("notices %v, want one that requests are refused", got)
	}
	if other := recorder.Bound("neighbor"); other.RefusedRequests != 0 || other.Bytes.Total() != 0 {
		t.Fatalf("the neighbor's status %+v", other)
	}
	if _, ok := recorder.AdmitHTTP(request("neighbor", 2000), 1); !ok {
		t.Fatal("the neighbor's request was refused")
	}
	if drops := recorder.Drops("flooder"); drops != (Drops{}) {
		t.Fatalf("rows of admitted requests were dropped: %+v", drops)
	}
	if _, err := recorder.Sweep(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if held := recorder.Bound("flooder").Bytes.Total(); held != 0 {
		t.Fatalf("%d bytes held after every row was swept", held)
	}
	sendUntilRefused(t, recorder, "flooder")
	if got := reasons(t, recorder, "flooder"); got[noticeReasons[noticeRequests]] != 1 {
		t.Fatalf("notices after a sweep %v, want one again", got)
	}
}

// Requests refused by policy fill only their own share, so a program retrying a
// denied host does not take its sandbox's network access.
func TestRefusedRowsKeepToTheirShare(t *testing.T) {
	const bound = 1 << 20
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), bound)
	for i := range 2000 {
		recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, URL: "https://denied.example/", Host: "denied.example", Status: 403, Blocked: true, BlockedReason: "host denied"})
		if i%200 == 0 {
			written(t, recorder)
		}
	}
	written(t, recorder)
	status, drops := recorder.Bound("sandbox-1"), recorder.Drops("sandbox-1")
	if status.Bytes.Refused > bound/4 || status.Bytes.Refused < bound/8 || drops.Dropped == 0 || status.RefusedRequests != 0 {
		t.Fatalf("status %+v, drops %+v", status, drops)
	}
	if got := reasons(t, recorder, "sandbox-1"); got[noticeReasons[noticeRefusedRows]] != 1 {
		t.Fatalf("reasons %v, want one notice", got)
	}
	if sent := sendUntilRefused(t, recorder, "sandbox-1"); sent < 100 {
		t.Fatalf("only %d requests fit beside the refused ones", sent)
	}
}

func TestLookupsPastTheirShareAreRefused(t *testing.T) {
	const bound = 1 << 20
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), bound)
	event := DNSEvent{ClientID: "sandbox-1", Name: strings.Repeat("n", 250), Type: "A"}
	admitted := 0
	var open []*Admission
	for {
		admission, ok := recorder.AdmitDNS(event)
		if !ok {
			break
		}
		admitted++
		open = append(open, admission)
	}
	if admitted < 10 || recorder.Bound("sandbox-1").RefusedLookups != 1 {
		t.Fatalf("admitted %d, status %+v", admitted, recorder.Bound("sandbox-1"))
	}
	// A lookup past the rate limit goes unrecorded and gives its room back.
	for _, admission := range open {
		event.Admission = admission
		recorder.RecordDNS(event)
		admission.Release()
	}
	written(t, recorder)
	if _, ok := recorder.AdmitDNS(event); !ok {
		t.Fatal("no lookup fits once the rows are written at their size")
	}
	if _, ok := recorder.AdmitHTTP(request("sandbox-1", 100), 1); !ok {
		t.Fatal("lookups took the room sent requests need")
	}
	if got := reasons(t, recorder, "sandbox-1"); got[noticeReasons[noticeLookups]] != 1 {
		t.Fatalf("reasons %v, want one notice", got)
	}
}

// A response past the share leaves no row and no tokens, so the rollup is still
// the sum of the rows.
func TestWebSocketResponsesPastTheirShareAreDroppedWithTheirTokens(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 1<<17)
	payload := `{"type":"response.completed","response":{"id":"resp_1","model":"model-a","usage":{"input_tokens":10,"output_tokens":5}}}`
	for position := range int64(60) {
		message := usageMessage{clientID: "sandbox-1", sessionID: "session-1", format: modelusage.FormatOpenAIResponses, position: position, recorded: position%2 == 0,
			record: wsrecord.Record{Time: time.Now(), Direction: wsrecord.ServerToClient, Opcode: wsrecord.Text, Payload: []byte(payload)}}
		if err := recorder.recordMessage(context.Background(), message); err != nil {
			t.Fatal(err)
		}
	}
	written(t, recorder)
	rows, err := recorder.ListWebSocketResponses(context.Background(), "sandbox-1", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	usage, err := recorder.Usage(context.Background(), "sandbox-1", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 || len(rows) == 60 || len(usage.Models) != 1 || usage.Models[0].Requests != int64(len(rows)) {
		t.Fatalf("%d rows, usage %+v", len(rows), usage)
	}
	if held := recorder.Bound("sandbox-1").Bytes.WebSocketResponses; held > 1<<14 {
		t.Fatalf("responses hold %d bytes, want at most their share", held)
	}
	if dropped, want := recorder.Drops("sandbox-1").Dropped, uint64((60-len(rows))/2); dropped != want {
		t.Fatalf("dropped %d, want %d: a response is counted when its recording is read", dropped, want)
	}
	if got := reasons(t, recorder, "sandbox-1"); got[noticeReasons[noticeWebSocketRows]] != 1 {
		t.Fatalf("reasons %v, want one notice", got)
	}
}

// Every row of an admitted exchange is written, blocked ones too, even with the
// bound full and past what was reserved.
func TestRowsOfAnAdmittedExchangeAreNeverDropped(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 1<<20)
	event := request("sandbox-1", 2000)
	admission, ok := recorder.AdmitHTTP(event, 2)
	if !ok {
		t.Fatal("the first request was refused")
	}
	sendUntilRefused(t, recorder, "sandbox-1")
	event.Admission, event.Blocked, event.BlockedReason = admission, true, "ended on a refused message"
	for range 5 {
		recorder.RecordHTTP(event)
	}
	admission.Release()
	admission.Release()
	recorder.RecordHTTP(event)
	if got := reasons(t, recorder, "sandbox-1")[event.BlockedReason]; got != 6 {
		t.Fatalf("%d of 6 rows written", got)
	}
	var refused int64
	if err := recorder.db.Model(&HTTPExchange{}).Where("blocked_reason = ? AND NOT admitted", event.BlockedReason).Count(&refused).Error; err != nil || refused != 0 {
		t.Fatalf("%d rows not marked admitted, err %v", refused, err)
	}
}

// What an admission reserves covers the largest row the exchange can leave.
func TestAdmissionReservesTheLargestRow(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
	largest := largestSent("sandbox-1")
	before := HTTPEvent{ClientID: largest.ClientID, Method: largest.Method, URL: largest.URL, ForwardedURL: largest.ForwardedURL, Host: largest.Host,
		RequestHeaders: largest.RequestHeaders, Tunnel: Tunnel{ID: "tun_1"}}
	admission, ok := recorder.AdmitHTTP(before, 1)
	if !ok {
		t.Fatal("refused with no bound")
	}
	largest.Admission, largest.Tunnel.ID = admission, "tun_1"
	model := httpRow(recorder.shapeHTTP(largest))
	if need := httpFootprint(model).ceiling(); need > admission.left {
		t.Fatalf("the row needs %d, %d reserved", need, admission.left)
	}
	if text := len(model.URL) + len(model.ForwardedURL) + len(model.RequestHeaders) + len(model.ResponseHeaders) + len(model.CacheKey); text > 5*(16<<10) {
		t.Fatalf("a row holds %d bytes of text", text)
	}
}

// An SSH operation reserves its row's largest size, with the text it sends the
// remote whole. The text of a refused one is cut.
func TestSSHAdmissionReservesTheLargestRow(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
	event := SOCKSEvent{ClientID: "sandbox-1", Destination: strings.Repeat("d", 255), Port: 22, Allowed: true, Operation: "ssh-exec",
		HostKeyFingerprint: strings.Repeat("f", 50), SecretID: "secret-1", BindingID: "sbd-1", ConnectionID: strings.Repeat("c", 26), Detail: strings.Repeat("x", 200<<10)}
	admission, ok := recorder.AdmitSOCKS(event)
	if !ok {
		t.Fatal("refused with no bound")
	}
	event.Admission, event.Allowed, event.BlockedReason = admission, false, strings.Repeat("r", 4096)
	model := socksRow(event)
	if len(model.Detail) != len(event.Detail) {
		t.Fatalf("the row keeps %d bytes of the text sent, want %d", len(model.Detail), len(event.Detail))
	}
	if need := footprintOf(model).ceiling(); need > admission.left {
		t.Fatalf("the row needs %d, %d reserved", need, admission.left)
	}
	event.Admission = nil
	if got := len(socksRow(event).Detail); got != reasonTextBytes {
		t.Fatalf("a refused row keeps %d bytes of its text, want %d", got, reasonTextBytes)
	}
}

// The totals come from the rows, so a restart, and another proxy's rows during
// a handover, are counted. Rows of an earlier release charge nothing.
func TestTotalsSurviveARestartAndCountAnotherProxysRows(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	first := openBounded(t, dsn, 0)
	for i := range 1200 {
		first.RecordHTTP(request("sandbox-1", i))
		first.RecordHTTP(HTTPEvent{ClientID: "sandbox-2", Host: "denied.example", Blocked: true})
		first.RecordSOCKS(SOCKSEvent{ClientID: "sandbox-1", Destination: "origin.example", Allowed: true})
		if i%200 == 0 {
			written(t, first)
		}
	}
	written(t, first)
	if err := first.db.Exec("INSERT INTO http_exchanges (created_at, client_id, url) VALUES (?, 'sandbox-1', 'https://old.example/')", time.Now().UTC()).Error; err != nil {
		t.Fatalf("an earlier release cannot write a row: %v", err)
	}

	second := openBounded(t, dsn, 0)
	for _, client := range []string{"sandbox-1", "sandbox-2", ""} {
		want := first.Bound(client).Bytes
		for deadline := time.Now().Add(10 * time.Second); second.Bound(client).Bytes != want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%q holds %+v after a restart, want %+v", client, second.Bound(client).Bytes, want)
			}
		}
	}
	// Both write, and each counts what the other committed as it next writes.
	first.RecordHTTP(request("sandbox-3", 5000))
	written(t, first)
	second.RecordDNS(DNSEvent{ClientID: "sandbox-3", Name: "origin.example"})
	written(t, second)
	first.RecordHTTP(request("sandbox-1", 1))
	written(t, first)
	if a, b := first.Bound("sandbox-3").Bytes, second.Bound("sandbox-3").Bytes; a != b || a.Sent == 0 || a.DNS == 0 {
		t.Fatalf("the two proxies count %+v and %+v", a, b)
	}
	if _, err := second.PurgeClient(context.Background(), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	if held := second.Bound("sandbox-1").Bytes.Total(); held != 0 {
		t.Fatalf("%d bytes held after a purge", held)
	}
	if got, want := second.Bound("").Bytes.Total(), chargedBytes(t, second); got != want {
		t.Fatalf("the ledger holds %d, the rows %d", got, want)
	}
}

// Once the other proxy has exited, the totals no longer hold the rows it deleted
// and hold the charges it changed. What is reserved stays reserved.
func TestTheTotalsAreCountedAgainAfterAHandover(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	old := openBounded(t, dsn, 0)
	for range 700 {
		old.RecordHTTP(request("sandbox-1", 100))
		old.RecordHTTP(request("sandbox-2", 100))
		written(t, old)
	}
	next := openBounded(t, dsn, 0)
	next.BeginHandover()
	settled := func() bool { return next.Bound("").Bytes.Total() == chargedBytes(t, next) }
	waitFor(t, settled)

	if err := old.db.Exec("UPDATE http_exchanges SET charge = charge + 1000 WHERE client_id = 'sandbox-2'").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := old.deleteBatches(context.Background(), httpTable, "client_id = ?", "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	next.RecordHTTP(request("sandbox-2", 100))
	written(t, next)
	if settled() {
		t.Fatal("the totals already follow the other proxy, so this test shows nothing")
	}
	admission, ok := next.AdmitHTTP(request("sandbox-1", 100), 1)
	if !ok {
		t.Fatal("refused with no bound")
	}
	if _, err := next.FinishHandover(context.Background()); err != nil {
		t.Fatal(err)
	}
	next.RecordHTTP(request("sandbox-2", 100))
	written(t, next)
	waitFor(t, func() bool { return next.Bound("sandbox-2").Bytes.Total() == chargedBytes(t, next) })
	next.ledger.mu.Lock()
	reserved := next.ledger.account("sandbox-1").reserved[rowSent]
	next.ledger.mu.Unlock()
	if reserved == 0 || reserved != admission.left {
		t.Fatalf("%d reserved, the admission holds %d", reserved, admission.left)
	}
	admission.Release()
	if held := next.Bound("sandbox-1").Bytes.Total(); held != 0 {
		t.Fatalf("%d bytes held for rows the other proxy deleted", held)
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not reached in 10 seconds")
		}
	}
}

// What every write transaction runs seeks by row ID, whatever the size of the
// table. A scan would hold the write lock longer as the trail grows.
func TestCatchingUpSeeksByRowID(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
	for table := range countedTables {
		name := countedModels[table].name
		for query, want := range map[string]string{
			"SELECT MAX(id) FROM " + name: "SEARCH " + name,
			recorder.db.ToSQL(func(tx *gorm.DB) *gorm.DB {
				return chargeSums(tx, table, 10, 20).Scan(&[]chargeSum{})
			}): "SEARCH " + name + " USING INTEGER PRIMARY KEY",
		} {
			var steps []struct{ Detail string }
			if err := recorder.db.Raw("EXPLAIN QUERY PLAN " + query).Scan(&steps).Error; err != nil {
				t.Fatal(err)
			}
			if len(steps) == 0 || !strings.HasPrefix(steps[0].Detail, want) {
				t.Errorf("%s\nruns as %+v, want %s", query, steps, want)
			}
		}
	}
}

// The longest name a lookup can carry is recorded whole. Each byte that is not
// UTF-8 is three once the name is lowercased.
func TestALookupsNameIsNeverCut(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
	label := strings.Repeat("\xff", 63)
	name := strings.ToLower(strings.Join([]string{label, label, label, "stolen-data.evil.example"}, "."))
	event := DNSEvent{ClientID: "sandbox-1", Name: name, Type: "TXT"}
	admission, ok := recorder.AdmitDNS(event)
	if !ok {
		t.Fatal("refused with no bound")
	}
	if need := footprintOf(dnsRow(event)).ceiling(); need > admission.left {
		t.Fatalf("the row needs %d, %d reserved", need, admission.left)
	}
	event.Admission = admission
	recorder.RecordDNS(event)
	recorder.RecordSOCKS(SOCKSEvent{ClientID: "sandbox-1", Destination: name, Allowed: true})
	written(t, recorder)
	var lookup DNSQuery
	var connect SOCKSConnect
	if err := errors.Join(recorder.db.First(&lookup).Error, recorder.db.First(&connect).Error); err != nil {
		t.Fatal(err)
	}
	if lookup.Name != name || connect.Destination != name {
		t.Fatalf("recorded %q and %q, want %q", lookup.Name, connect.Destination, name)
	}
	if worst := strings.ToLower(strings.Repeat("\xff", 255)); cutText(worst, hostTextBytes) != worst {
		t.Fatalf("a name of %d bytes is cut", len(worst))
	}
}

// A row deleted before the totals have reached it is not taken off them.
func TestDeletesDuringTheLoadAreNotCountedTwice(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
	for range 50 {
		recorder.RecordHTTP(request("sandbox-1", 10))
	}
	written(t, recorder)
	total := recorder.Bound("sandbox-1").Bytes.Sent
	recorder.ledger.settling.Lock()
	recorder.ledger.mu.Lock()
	recorder.ledger.accounts = nil
	recorder.ledger.mu.Unlock()
	recorder.ledger.tables[httpTable] = tableCount{opened: 50, cursor: 50}
	recorder.ledger.settling.Unlock()
	if _, err := recorder.deleteBatches(context.Background(), httpTable, "id <= ?", 20); err != nil {
		t.Fatal(err)
	}
	if held := recorder.Bound("sandbox-1").Bytes.Sent; held != 0 {
		t.Fatalf("holds %d before anything was loaded", held)
	}
	for done := false; !done; {
		var err error
		if done, err = recorder.loadCharges(context.Background(), httpTable); err != nil {
			t.Fatal(err)
		}
	}
	if held, want := recorder.Bound("sandbox-1").Bytes.Sent, chargedBytes(t, recorder); held != want || held >= total {
		t.Fatalf("holds %d, the rows %d", held, want)
	}
}

// Every way a row can be lost gives back what was reserved for it.
func TestLostRowsGiveTheirRoomBack(t *testing.T) {
	recorder, err := Open(context.Background(), filepath.Join(t.TempDir(), "audit.db"), 4, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Close() })
	release := stallWriter(t, recorder)
	for range 50 {
		recorder.RecordHTTP(request("sandbox-1", 10))
	}
	release()
	if recorder.Drops("sandbox-1").Dropped == 0 {
		t.Fatal("the queue dropped nothing")
	}
	written(t, recorder)
	if _, err := recorder.PurgeClient(context.Background(), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	recorder.RecordHTTP(request("sandbox-1", 10))
	written(t, recorder)
	if held := recorder.Bound("sandbox-1").Bytes.Total(); held != 0 {
		t.Fatalf("a purged client holds %d bytes", held)
	}
}

func TestRequestLineLimit(t *testing.T) {
	recorder := openBounded(t, filepath.Join(t.TempDir(), "audit.db"), 0)
	fits, over := strings.Repeat("u", RequestLineBytes-3), strings.Repeat("u", RequestLineBytes-2)
	if !recorder.RequestLineFits("sandbox-1", "GET", fits) || recorder.RequestLineFits("sandbox-1", "GET", over) {
		t.Fatal("the limit is not the method and URL together")
	}
	recorder.ConfigureUnaudited([]string{"pool-engine"})
	if !recorder.RequestLineFits("pool-engine", "GET", over) {
		t.Fatal("an unaudited client was held to the limit")
	}
	recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: strings.Repeat("M", 20000), URL: over, Blocked: true})
	recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: "GET", URL: over, Blocked: true})
	recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", Method: "GET", URL: fits, Blocked: true})
	written(t, recorder)
	rows, err := recorder.ListHTTP(context.Background(), QueryOptions{ClientID: "sandbox-1", Ascending: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, truncated := range []bool{true, true, false} {
		if got := len(rows[i].Method) + len(rows[i].URL); got != RequestLineBytes || rows[i].RequestLineTruncated != truncated {
			t.Fatalf("row %d keeps %d bytes, truncated %v", i, got, rows[i].RequestLineTruncated)
		}
	}
}

func TestCutText(t *testing.T) {
	for _, tc := range []struct {
		text  string
		limit int
		want  string
	}{{"abc", 3, "abc"}, {"abcd", 3, "abc"}, {"aé", 2, "a"}, {"é", 1, ""}} {
		if got := cutText(tc.text, tc.limit); got != tc.want {
			t.Errorf("cutText(%q, %d) = %q, want %q", tc.text, tc.limit, got, tc.want)
		}
	}
	if got := joinWithin([]string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}, 20); got != "192.0.2.1,192.0.2.2" {
		t.Errorf("joinWithin = %q", got)
	}
}

func BenchmarkAdmitHTTP(b *testing.B) {
	recorder, err := Open(context.Background(), filepath.Join(b.TempDir(), "audit.db"), 16, true)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = recorder.Close() }()
	event := request("sandbox-1", 200)
	event.RequestHeaders = headersOf(16, 60)
	for b.Loop() {
		admission, _ := recorder.AdmitHTTP(event, 1)
		admission.Release()
	}
}
