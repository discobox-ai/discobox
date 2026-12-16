package audit

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
)

// DefaultHeaderBytes is how many bytes of each header set, the request's and
// the response's, an HTTP row keeps when the recorder is given no other
// bound (ConfigureHeaderLimit). Ordinary headers are a few kilobytes; the
// bound keeps a client sending, or an origin it controls returning, large
// headers from growing each row, and each queued event, past it (#2567).
const DefaultHeaderBytes = 16 << 10

// ConfigureHeaderLimit sets how many bytes of each header set an HTTP row
// keeps; zero or less keeps DefaultHeaderBytes. Set before the proxy serves
// and only read after.
func (r *Recorder) ConfigureHeaderLimit(limit int) {
	if r == nil {
		return
	}
	if limit <= 0 {
		limit = DefaultHeaderBytes
	}
	r.headerLimit = limit
}

// capHeaders returns what of headers fits in limit bytes, each value counting
// valueCost, and whether it left any value out. The values
// kept are the smallest, so one oversized header costs only itself, and keep
// their order within their name. A value is kept whole or not at all: a cut
// one could be read as the whole. headers is never changed; within the
// limit it is returned as it is.
func capHeaders(headers http.Header, limit int) (http.Header, bool) {
	if headerBytes(headers) <= limit {
		return headers, false
	}
	type value struct {
		name  string
		index int
		cost  int
	}
	var values []value
	for name, list := range headers {
		for i, v := range list {
			values = append(values, value{name: name, index: i, cost: valueCost(name, v)})
		}
	}
	slices.SortFunc(values, func(a, b value) int {
		return cmp.Or(cmp.Compare(a.cost, b.cost), cmp.Compare(a.name, b.name), cmp.Compare(a.index, b.index))
	})
	kept := make(map[string][]bool, len(headers))
	used := 0
	for _, v := range values {
		if used+v.cost > limit {
			break
		}
		used += v.cost
		if kept[v.name] == nil {
			kept[v.name] = make([]bool, len(headers[v.name]))
		}
		kept[v.name][v.index] = true
	}
	out := make(http.Header, len(kept))
	for name, keep := range kept {
		for i, ok := range keep {
			if ok {
				out[name] = append(out[name], headers[name][i])
			}
		}
	}
	return out, true
}

// headerValueOverhead is what each header value costs beyond its text, as
// HTTP/2 counts a header field's size (RFC 9113 §6.5.2). Without it an empty
// value cost only its name: 16 KiB held thousands of them, each a string the
// queue and the row keep, several times the limit in memory (#2570 review).
const headerValueOverhead = 32

// valueCost is what one header value counts against the limit: its name and
// value as the row stores them, JSON-escaped, and headerValueOverhead. Escaped,
// a value of control bytes costs the six bytes each the row spends on it.
func valueCost(name, value string) int {
	return jsonStringLen(name) + jsonStringLen(value) + headerValueOverhead
}

// jsonStringLen is the length of s as a JSON string, quotes included: what
// marshalHeaders writes for it.
func jsonStringLen(s string) int {
	data, err := json.Marshal(s)
	if err != nil {
		return len(s)
	}
	return len(data)
}

// headerBytes is what capHeaders counts of headers: each value's valueCost.
func headerBytes(headers http.Header) int {
	total := 0
	for name, list := range headers {
		for _, v := range list {
			total += valueCost(name, v)
		}
	}
	return total
}

// RequestHeadersFit reports whether the headers of a request clientID sends
// fit what its row keeps, measured as the row keeps them: redacted, each
// sensitive header's value one redactedValue. A request whose headers do not
// is refused rather than sent. Its row would have to leave values out, and the
// client, choosing how many and how large, would choose which: padding with
// small headers would keep one it wanted unrecorded out of the trail while
// the request still went out (#2567). A client the recorder keeps nothing of
// fits whatever it sends.
func (r *Recorder) RequestHeadersFit(clientID string, headers http.Header) bool {
	if !r.records(clientID) {
		return true
	}
	if redactor := r.redactorFor(clientID); redactor != nil {
		headers = redactHeaders(headers, redactor)
	}
	return headerBytes(redactHeaderNames(headers, nil)) <= r.headerLimit
}
