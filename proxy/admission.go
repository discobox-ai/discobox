package proxy

import (
	"net/http"

	"go.opentelemetry.io/otel/attribute"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

// auditLimitMessage is what a request refused because its sandbox reached its
// audit limit is answered with.
const auditLimitMessage = "blocked by proxy: " + auditLimitText

const auditLimitText = "this sandbox has reached its audit limit, the most its request records may hold on this pool. " +
	"Room returns as its older records expire; retrying sooner does not help"

// auditLimitReason is what the audit row of such a request says.
const auditLimitReason = audit.AuditLimitReason + ": the request's records would not fit"

const (
	requestLineTooLongReason  = "request line too long"
	requestLineTooLongMessage = "blocked by proxy: the request's method and URL are together longer than 16 KiB, the most this proxy records, so the request was not sent"
)

// admit reserves room for every audit row req can write, before it is sent,
// answered from the cache, or handed to a host the pool answers itself (ADR
// 26-12-21-741 §2). It returns the 507 the request is answered with when they do
// not fit its client's bound.
//
// The status is not a 403, which a harness can read as its login refused, nor a
// 429 or 503, which a client retries as an outage that ends soon.
func (h *httpProxy) admit(req *http.Request, meta *requestMeta) *http.Response {
	event := h.auditEvent(req, nil, meta, 0, false)
	if meta.preSwapHeader != nil {
		// A row can hold the headers as the sandbox sent them, whose
		// placeholders are longer than what redacts a swapped value.
		event.RequestHeaders, event.RedactRequestHeaders = meta.preSwapHeader, nil
	}
	event.UsageFormat = usageFormatOf(h.audit, req, meta, websocketUpgrade(req))
	rows := 1
	if meta.retryable || meta.bodyWatched {
		// A refused credential's first answer has a row beside the retry's
		// (retryRejectedSwap), and a body refused partway one beside the
		// answer that came before it (watchRaw).
		rows = 2
	}
	admission, ok := h.audit.AdmitHTTP(event, rows)
	if ok {
		meta.admission = admission
		return nil
	}
	resp := refusalResponse(req, http.StatusInsufficientStorage, auditLimitMessage)
	resp.Header.Set("X-Should-Retry", "false")
	h.refuseUnsent(req, meta, resp, auditLimitReason)
	return resp
}

// refuseUnsent records as blocked a request that is answered with resp and never
// sent.
func (h *httpProxy) refuseUnsent(req *http.Request, meta *requestMeta, resp *http.Response, reason string) {
	meta.answered = true
	meta.span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
	event := h.auditEvent(req, nil, meta, 0, false)
	event.Status = resp.StatusCode
	event.Blocked = true
	event.BlockedReason = reason
	h.audit.RecordHTTP(event)
	meta.span.End()
}
