package audit

import (
	"context"
	"strings"
	"unicode/utf8"
)

// RequestLineBytes is the most a request's method and URL may be together,
// measured as its row keeps them (RequestLineFits).
const RequestLineBytes = 16 << 10

// The most a row keeps of the other text a client or an origin can choose. An
// HTTP row then has a largest size, which is what an admission reserves. The
// request's URL is the exception: it is never cut on a request that was sent.
const (
	// hostTextBytes is a host's. A DNS name is at most 255 bytes on the wire,
	// but a lookup's row writes a space, and each one outside printable ASCII, as
	// four (\DDD). A
	// name is never cut, because the sandbox could then choose which part of a
	// lookup that is sent goes unrecorded. An HTTP row's URL holds a longer
	// host whole.
	hostTextBytes = 4 * 256
	// reasonTextBytes is a refusal's reason, which can quote an origin's
	// certificate or a control plane's answer.
	reasonTextBytes = 1 << 10
	// errorTextBytes is an error's.
	errorTextBytes = 512
	// nameTextBytes is a short name's: a TLS server name, the protocols and
	// versions a ClientHello offers, an upgrade's protocol, a model, and a
	// model response's ID.
	nameTextBytes = 256
	// answersTextBytes is the answers of one DNS lookup.
	answersTextBytes = 1 << 10
	// idsTextBytes is room for the secrets and raw bindings a request is
	// found to carry after it was admitted.
	idsTextBytes = 512
)

// filler is the text a reservation stands in for a row's unknown text with.
var filler = strings.Repeat("x", 2*RequestLineBytes)

func fill(n int) string {
	if n > len(filler) {
		return strings.Repeat("x", n)
	}
	return filler[:n]
}

// cutText is text's first limit bytes, cut at a character.
func cutText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

// joinWithin joins items with commas, leaving out whole items past limit bytes.
func joinWithin(items []string, limit int) string {
	total := 0
	for i, item := range items {
		if total += len(item) + 1; total-1 > limit {
			return strings.Join(items[:i], ",")
		}
	}
	return strings.Join(items, ",")
}

// auditRow is one HTTP, SOCKS or DNS row on its way to the writer, with the
// room reserved for it in its client's bound.
type auditRow struct {
	ctx      context.Context
	clientID string
	table    countedTable
	kind     rowKind
	// model is the row: an *HTTPExchange, *SOCKSConnect or *DNSQuery. The
	// writer inserts a copy, so a batch tried again starts from the same row.
	model any
	size  footprint
	// reserved is given back once the row's charge is counted, or the row is
	// dropped.
	reserved int64
	// notice is the notice the row is, noNotice for every other row.
	notice noticeKind
}

// discard gives back what is reserved for a row that will not be written. A
// notice that was not written may be tried again.
func (r *Recorder) discard(row *auditRow) {
	r.ledger.release(row.clientID, row.kind, row.reserved)
	row.reserved = 0
	if row.notice != noNotice {
		r.ledger.mu.Lock()
		r.ledger.account(row.clientID).noticed[row.notice] = false
		r.ledger.mu.Unlock()
	}
}

// shapeHTTP is event as its row keeps it: redacted, its headers cut to the
// recorder's limit and its other text to its own. A request's headers and
// request line are cut only on a blocked row, which went nowhere: a request
// that is sent is first held to both limits whole (RequestHeadersFit,
// RequestLineFits), so the client never chooses what of what it sent goes
// unrecorded.
func (r *Recorder) shapeHTTP(event HTTPEvent) HTTPEvent {
	event = redactHTTP(event, r.redactorFor(event.ClientID))
	event.RequestHeaders = redactHeaderNames(event.RequestHeaders, event.RedactRequestHeaders)
	event.ResponseHeaders = redactHeaderNames(event.ResponseHeaders, nil)
	if event.Blocked {
		event.RequestHeaders, event.RequestHeadersTruncated = capHeaders(event.RequestHeaders, r.headerLimit)
		if !lineFits(event.Method, event.URL) || !lineFits(event.Method, event.ForwardedURL) {
			event.RequestLineTruncated = true
			event.Method = cutText(event.Method, RequestLineBytes)
			event.URL = cutText(event.URL, RequestLineBytes-len(event.Method))
			event.ForwardedURL = cutText(event.ForwardedURL, RequestLineBytes-len(event.Method))
		}
	}
	event.ResponseHeaders, event.ResponseHeadersTruncated = capHeaders(event.ResponseHeaders, r.headerLimit)
	event.Host = cutText(event.Host, hostTextBytes)
	event.BlockedReason = cutText(event.BlockedReason, reasonTextBytes)
	event.CacheError = cutText(event.CacheError, errorTextBytes)
	event.RequestBodyError = cutText(event.RequestBodyError, errorTextBytes)
	event.ResponseBodyError = cutText(event.ResponseBodyError, errorTextBytes)
	event.UpgradeType = cutText(event.UpgradeType, nameTextBytes)
	event.Tunnel.ServerName = cutText(event.Tunnel.ServerName, nameTextBytes)
	event.Tunnel.ALPN = cutText(event.Tunnel.ALPN, nameTextBytes)
	event.Tunnel.TLSVersions = cutText(event.Tunnel.TLSVersions, nameTextBytes)
	event.Tunnel.Error = cutText(event.Tunnel.Error, errorTextBytes)
	return event
}

func lineFits(method, url string) bool { return len(method)+len(url) <= RequestLineBytes }

// RequestLineFits reports whether a request clientID sends to url fits what its
// row keeps of a method and a URL, measured redacted. One that does not is
// refused rather than sent, for the reason RequestHeadersFit gives: cut, its
// row would leave out what the client chose to have left out. A client the
// recorder keeps nothing of fits whatever it sends.
func (r *Recorder) RequestLineFits(clientID, method, url string) bool {
	if !r.records(clientID) {
		return true
	}
	if redactor := r.redactorFor(clientID); redactor != nil {
		url = redactor.Redact(url)
	}
	return lineFits(method, url)
}

func shapeUsage(u Usage) Usage {
	u.Reason = cutText(u.Reason, errorTextBytes)
	u.Model = cutText(u.Model, nameTextBytes)
	u.ResponseID = cutText(u.ResponseID, nameTextBytes)
	return u
}

// largestUsage is u with the most the extractor can later write in it.
func largestUsage(u Usage) Usage {
	u.State = UsageStateUnavailable
	u.Version = 1 << 30
	u.Reason = fill(errorTextBytes)
	u.Model = fill(nameTextBytes)
	u.ResponseID = fill(nameTextBytes)
	u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens = 1<<62, 1<<62, 1<<62
	u.OutputTokens, u.ReasoningTokens = 1<<62, 1<<62
	return u
}

// httpFootprint measures an HTTP row, with room for the usage of a response the
// extractor has not read yet.
func httpFootprint(row *HTTPExchange) footprint {
	if row.Usage.State != UsageStatePending {
		return footprintOf(row)
	}
	read := *row
	read.Usage = largestUsage(read.Usage)
	return footprintOf(&read)
}

// largestHTTP is the largest row an admitted exchange can leave: the request's
// text as it is, and everything not known until it ends at the most a row keeps
// of it. event is shaped (shapeHTTP).
func (r *Recorder) largestHTTP(event HTTPEvent) *HTTPExchange {
	row := httpRow(event)
	const number = 1 << 62
	row.Status = 1 << 14
	row.DurationMillis, row.DurationMicros = number, number
	row.BlockedReason = fill(reasonTextBytes)
	if row.CacheKey == "" {
		// The key is the URL's host and path, or a digest.
		row.CacheKey = fill(max(len(row.URL), 128))
	}
	row.CacheError = fill(errorTextBytes)
	row.SwappedSecretIDs += fill(idsTextBytes)
	row.RawBindingIDs += fill(idsTextBytes)
	row.ResponseHeaders = fill(r.headerLimit + 2)
	row.ResponseBytes = number
	// A spool file is named by its client, a directory, and an ID.
	file := fill(len(event.ClientID) + 128)
	row.RequestBodyFile, row.ResponseBodyFile, row.StreamFile = file, file, file
	format := fill(64)
	row.RequestBodyFormat, row.ResponseBodyFormat, row.StreamFormat = format, format, format
	row.RequestBodyBytes, row.ResponseBodyBytes = number, number
	row.RequestBodyError, row.ResponseBodyError = fill(errorTextBytes), fill(errorTextBytes)
	row.UpgradeType = fill(nameTextBytes)
	row.UpgradeC2SBytes, row.UpgradeS2CBytes, row.UpgradeC2SSentBytes = number, number, number
	row.StreamSessionID = fill(64)
	row.StreamDroppedChunks, row.StreamDroppedBytes = number, number
	if event.UsageFormat != "" {
		row.Usage = largestUsage(Usage{Format: event.UsageFormat})
	}
	if event.Tunnel.ID != "" {
		row.Tunnel.Phase, row.Tunnel.ClosedBy = fill(16), fill(16)
		row.Tunnel.DialedAddress = fill(128)
		row.Tunnel.ServerName, row.Tunnel.ALPN, row.Tunnel.TLSVersions = fill(nameTextBytes), fill(nameTextBytes), fill(nameTextBytes)
		row.Tunnel.C2SBytes, row.Tunnel.S2CBytes = number, number
		row.Tunnel.Error = fill(errorTextBytes)
	}
	return row
}

// AdmitHTTP reserves room for the rows an exchange can write, before its request
// is sent, answered from the cache, or handed to a host the pool answers itself
// (ADR 26-12-21-741 §2). event is the request, with its headers at their
// longest. It reports false when the rows would not fit the client's bound: the
// request is counted as refused, and must not be sent.
//
// A client the recorder keeps nothing of is admitted with a nil Admission.
func (r *Recorder) AdmitHTTP(event HTTPEvent, rows int) (*Admission, bool) {
	if !r.records(event.ClientID) {
		return nil, true
	}
	size := footprintOf(r.largestHTTP(r.shapeHTTP(event)))
	admission, ok := r.admit(event.ClientID, rowSent, int64(rows)*size.ceiling())
	if !ok {
		r.countRefusedRequest(event.ClientID)
		r.writeNotice(event.ClientID, event.ClientSubject, event.ClientSerial, noticeRequests)
	}
	return admission, ok
}

// AdmitSOCKS is AdmitHTTP for a SOCKS connect, or for an SSH operation on one
// whose SSH the proxy terminates: a host key check, a key offered to the remote,
// or a command. Each leaves one row. event holds the text the row will keep, but
// for its reason, which may not be known yet.
func (r *Recorder) AdmitSOCKS(event SOCKSEvent) (*Admission, bool) {
	if !r.records(event.ClientID) {
		return nil, true
	}
	event.Allowed = true
	row := socksRow(redactSOCKS(event, r.redactorFor(event.ClientID)))
	row.BlockedReason = fill(reasonTextBytes)
	admission, ok := r.admit(event.ClientID, rowSent, footprintOf(row).ceiling())
	if !ok {
		r.countRefusedRequest(event.ClientID)
		r.writeNotice(event.ClientID, event.ClientSubject, event.ClientSerial, noticeRequests)
	}
	return admission, ok
}

// AdmitDNS reserves room for a lookup's row in the DNS share, before the lookup
// is sent upstream. It reports false when the row would not fit: the lookup is
// counted as refused, and must not be sent.
func (r *Recorder) AdmitDNS(event DNSEvent) (*Admission, bool) {
	if !r.records(event.ClientID) {
		return nil, true
	}
	row := dnsRow(event)
	row.RCode, row.Answers, row.Error = fill(16), fill(answersTextBytes), fill(errorTextBytes)
	row.DurationMillis, row.DurationMicros = 1<<62, 1<<62
	admission, ok := r.admit(event.ClientID, rowDNS, footprintOf(row).ceiling())
	if !ok {
		r.refusedLookups.Add(1)
		r.client(event.ClientID).refusedLookups.Add(1)
		r.writeNotice(event.ClientID, event.ClientSubject, event.ClientSerial, noticeLookups)
	}
	return admission, ok
}

func (r *Recorder) admit(clientID string, kind rowKind, bytes int64) (*Admission, bool) {
	if !r.ledger.reserve(clientID, kind, bytes) {
		return nil, false
	}
	return &Admission{ledger: &r.ledger, clientID: clientID, kind: kind, left: bytes}, true
}

func (r *Recorder) countRefusedRequest(clientID string) {
	r.refusedRequests.Add(1)
	r.client(clientID).refusedRequests.Add(1)
}

// noticeKind is what a notice says has stopped.
type noticeKind int

const (
	noNotice noticeKind = iota
	noticeRequests
	noticeLookups
	noticeRefusedRows
	noticeWebSocketRows
	noticeKinds
)

// AuditLimitReason leads the reason of every row that is there because its
// client reached its bound.
const AuditLimitReason = "audit limit reached"

var noticeReasons = [noticeKinds]string{
	noticeRequests:      AuditLimitReason + ": requests are refused until older records expire",
	noticeLookups:       AuditLimitReason + ": DNS lookups are refused until older records expire",
	noticeRefusedRows:   AuditLimitReason + ": refused requests are not recorded until older records expire",
	noticeWebSocketRows: AuditLimitReason + ": model responses on WebSocket connections, and their tokens, are not recorded until older records expire",
}

// writeNotice records that the client's trail stops being complete: one blocked
// row that names what is refused or dropped, once for each kind between two
// sweeps (ADR 26-12-21-741 §5). It is written from the room kept free for it.
//
// It must not be called on the writer, which can wait here for a Close that is
// itself waiting for the queue to drain.
func (r *Recorder) writeNotice(clientID, subject, serial string, kind noticeKind) {
	model := httpRow(HTTPEvent{ClientID: clientID, ClientSubject: subject, ClientSerial: serial, Blocked: true, BlockedReason: noticeReasons[kind]})
	row := &auditRow{ctx: context.Background(), clientID: clientID, table: httpTable, kind: rowRefused, model: model, size: footprintOf(model), notice: kind}
	row.reserved = row.size.ceiling()
	r.ledger.mu.Lock()
	a := r.ledger.account(clientID)
	if a.noticed[kind] || (r.ledger.bound > 0 && a.total()+row.reserved > r.ledger.bound) {
		r.ledger.mu.Unlock()
		return
	}
	a.noticed[kind] = true
	a.reserved[rowRefused] += row.reserved
	r.ledger.mu.Unlock()
	r.enqueue(row)
}
