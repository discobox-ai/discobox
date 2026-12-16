package audit

import (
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
	got, cut := capHeaders(headers, 50)
	want := http.Header{"Set-Cookie": {"a=1", "c=3"}, "Accept": {"*/*"}}
	if !cut || !reflect.DeepEqual(got, want) {
		t.Fatalf("capHeaders(50) = %v, %v; want %v, the small values in their order, and cut", got, cut, want)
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
	recorder := &Recorder{enabled: true, headerLimit: 100}
	big := strings.Repeat("v", 200)
	if !recorder.RequestHeadersFit("sandbox-1", http.Header{"Authorization": {big}, "Cookie": {big}}) {
		t.Fatal("credential headers measured by their values, want each as one [REDACTED]")
	}
	if recorder.RequestHeadersFit("sandbox-1", http.Header{"X-Data": {big}}) {
		t.Fatal("a 200-byte header fit a 100-byte limit")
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
	recorder := &Recorder{enabled: true, headerLimit: 100, ch: make(chan any, 4)}
	big := strings.Repeat("v", 200)
	headers := http.Header{"Authorization": {big}, "X-Swapped": {big}, "X-Data": {big}, "X-Small": {"s"}}
	recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", RequestHeaders: headers, RedactRequestHeaders: []string{"X-Swapped"}, ResponseHeaders: headers})
	recorder.RecordHTTP(HTTPEvent{ClientID: "sandbox-1", RequestHeaders: headers, Blocked: true})
	sent := release(<-recorder.ch).(HTTPEvent)
	if sent.RequestHeadersTruncated || sent.RequestHeaders.Get("X-Data") != big {
		t.Fatalf("a sent request's headers were cut: %v", sent.RequestHeaders)
	}
	if !sent.ResponseHeadersTruncated || sent.ResponseHeaders.Get("Authorization") != redactedValue ||
		sent.ResponseHeaders.Get("X-Data") != "" || sent.ResponseHeaders.Get("X-Small") != "s" {
		t.Fatalf("response headers %v, want Authorization redacted and kept, X-Data left out", sent.ResponseHeaders)
	}
	if sent.RequestHeaders.Get("Authorization") != redactedValue || sent.RequestHeaders.Get("X-Swapped") != redactedValue {
		t.Fatalf("request headers %v, want the credential and the swapped header redacted before queueing", sent.RequestHeaders)
	}
	refused := release(<-recorder.ch).(HTTPEvent)
	if !refused.RequestHeadersTruncated || refused.RequestHeaders.Get("X-Data") != "" || refused.RequestHeaders.Get("Authorization") != redactedValue {
		t.Fatalf("a refused request's headers %v, want them cut to the limit as the row keeps them", refused.RequestHeaders)
	}
	if headers.Get("Authorization") != big {
		t.Fatal("RecordHTTP changed the caller's headers")
	}
}
