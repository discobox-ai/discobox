package audit

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestCapHeaders(t *testing.T) {
	big := strings.Repeat("b", 100)
	headers := http.Header{
		"Set-Cookie": {"a=1", big, "c=3"},
		"X-Big":      {big},
		"Accept":     {"*/*"},
	}
	whole, cut := capHeaders(headers, 1000)
	if cut || !reflect.DeepEqual(whole, headers) {
		t.Fatalf("capHeaders within the limit = %v, %v; want it as it is", whole, cut)
	}
	got, cut := capHeaders(headers, 150)
	want := http.Header{"Set-Cookie": {"a=1", "c=3"}, "Accept": {"*/*"}}
	if !cut || !reflect.DeepEqual(got, want) {
		t.Fatalf("capHeaders(150) = %v, %v; want %v, the small values in their order, and cut", got, cut, want)
	}
	if len(headers["Set-Cookie"]) != 3 || len(headers["X-Big"]) != 1 {
		t.Fatalf("capHeaders changed the headers it was given: %v", headers)
	}
	if got, cut := capHeaders(http.Header{"X-Big": {big}}, 10); !cut || len(got) != 0 {
		t.Fatalf("capHeaders of one value past the limit = %v, %v; want nothing kept, and cut", got, cut)
	}
}

// Each client holds a slot only while it holds fewer than are free: alone it
// fills half the queue, each one after it a share of what is left, and a
// client holding none always finds one while any is free.
func TestClientHoldsFewerSlotsThanAreFree(t *testing.T) {
	queue := make(chan any, 8)
	fill := func(client *clientState) int {
		n := 0
		for client.hold(queue) {
			queue <- nil
			n++
		}
		return n
	}
	first, second, third := &clientState{}, &clientState{}, &clientState{}
	if got := fill(first); got != 4 {
		t.Fatalf("a lone client held %d of 8 slots, want 4", got)
	}
	if got := fill(second); got != 2 {
		t.Fatalf("a second client held %d of the 4 free, want 2", got)
	}
	if got := fill(third); got != 1 {
		t.Fatalf("a third client held %d of the 2 free, want 1", got)
	}
	if got := fill(&clientState{}); got != 1 {
		t.Fatalf("a client holding none held %d of the last free slot, want it", got)
	}
	if fill(&clientState{}) != 0 {
		t.Fatal("a client held a slot of a full queue")
	}
}

// A request's headers are measured as the row keeps them: a credential
// header, or one a secret was swapped into, is one [REDACTED] there.
func TestRequestHeadersFitMeasuresAsTheRowKeeps(t *testing.T) {
	recorder := &Recorder{enabled: true, headerLimit: 200}
	big := strings.Repeat("v", 200)
	if !recorder.RequestHeadersFit("sandbox-1", http.Header{"Authorization": {big}, "Cookie": {big}}) {
		t.Fatal("credential headers measured by their values, want each as one [REDACTED]")
	}
	if recorder.RequestHeadersFit("sandbox-1", http.Header{"X-Data": {big}}) {
		t.Fatal("a 200-byte header fit a 200-byte limit")
	}
	recorder.ConfigureUnaudited([]string{"pool-engine"})
	if !recorder.RequestHeadersFit("pool-engine", http.Header{"X-Data": {big}}) {
		t.Fatal("an unaudited client's headers were held to a row it never gets")
	}
}

// RecordHTTP redacts by name before it cuts, so a credential header is kept
// as [REDACTED], never left out for its size; and it cuts a request's headers
// only on a blocked row, the request that went nowhere.
func TestRecordHTTPRedactsThenCuts(t *testing.T) {
	recorder := &Recorder{enabled: true, headerLimit: 150, ch: make(chan any, 4)}
	big := strings.Repeat("v", 200)
	headers := http.Header{"Authorization": {big}, "X-Swapped": {big}, "X-Data": {big}, "X-Small": {"s"}}
	recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", RequestHeaders: headers, RedactRequestHeaders: []string{"X-Swapped"}, ResponseHeaders: headers})
	recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", RequestHeaders: headers, Blocked: true})
	type kept struct {
		*HTTPExchange
		request, response http.Header
	}
	next := func() kept {
		t.Helper()
		row := kept{HTTPExchange: release(<-recorder.ch).(*auditRow).model.(*HTTPExchange)}
		for text, headers := range map[string]*http.Header{row.RequestHeaders: &row.request, row.ResponseHeaders: &row.response} {
			if err := json.Unmarshal([]byte(text), headers); err != nil {
				t.Fatal(err)
			}
		}
		return row
	}
	sent := next()
	if sent.RequestHeadersTruncated || sent.request.Get("X-Data") != big {
		t.Fatalf("a sent request's headers were cut: %v", sent.request)
	}
	if !sent.ResponseHeadersTruncated || sent.response.Get("Authorization") != redactedValue ||
		sent.response.Get("X-Data") != "" || sent.response.Get("X-Small") != "s" {
		t.Fatalf("response headers %v, want Authorization redacted and kept, X-Data left out", sent.response)
	}
	if sent.request.Get("Authorization") != redactedValue || sent.request.Get("X-Swapped") != redactedValue {
		t.Fatalf("request headers %v, want the credential and the swapped header redacted before queueing", sent.request)
	}
	refused := next()
	if !refused.RequestHeadersTruncated || refused.request.Get("X-Data") != "" || refused.request.Get("Authorization") != redactedValue {
		t.Fatalf("a refused request's headers %v, want them cut to the limit as the row keeps them", refused.request)
	}
	if headers.Get("Authorization") != big {
		t.Fatal("RecordHTTP changed the caller's headers")
	}
}

// Each value costs a fixed overhead beyond its text, and is measured as the
// row stores it: empty values are not free, and control bytes cost what JSON
// escapes them to.
func TestValueCostCountsOverheadAndEscaping(t *testing.T) {
	empties := http.Header{}
	for i := range 1000 {
		empties[fmt.Sprintf("X-%d", i)] = []string{""}
	}
	if got := headerBytes(empties); got < 1000*headerValueOverhead {
		t.Fatalf("headerBytes of 1000 empty values = %d, want at least %d", got, 1000*headerValueOverhead)
	}
	kept, cut := capHeaders(empties, 16<<10)
	if !cut || len(kept)*headerValueOverhead > 16<<10 {
		t.Fatalf("16 KiB kept %d empty values, want at most %d", len(kept), (16<<10)/headerValueOverhead)
	}
	if got, want := valueCost("X", "\x01\x01"), jsonStringLen("X")+len(`"\u0001\u0001"`)+headerValueOverhead; got != want {
		t.Fatalf("valueCost of two control bytes = %d, want %d, as the row escapes them", got, want)
	}
}
