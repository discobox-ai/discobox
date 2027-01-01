package telemetry

import (
	"slices"

	"github.com/ogen-go/ogen/otelogen"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// spanScopes are the instrumentation scopes whose spans leave a pool: the
// proxy's own, and the generated API handlers'. A library that finds a span in
// its context makes its spans with that span's provider: the Docker client's,
// for one, are named after the path of each request it sends.
var spanScopes = []string{
	"github.com/discobox-ai/discobox/proxy",
	otelogen.Name,
}

// spanAttributes is every attribute a pool's process exports on a span. Any
// other is removed before the span leaves (exportedSpan).
//
// A value here must not hold a URL's path or query, a header, a body, or an
// error's text, whatever a sandbox or an upstream sends. An attribute that
// holds a sandbox's own text, such as server.address, is cleaned where it is
// recorded.
var spanAttributes = keys(
	"oas.operation",
	"http.request.method",
	"http.route",
	"http.response.status_code",
	"server.address",
	"server.port",

	"proxy.client.id",
	"proxy.protocol",
	"proxy.allowed",
	"proxy.blocked",
	"proxy.gateway",
	"proxy.cache.hit",
	"proxy.cache.size",
	"proxy.cache.stored",
	"proxy.cache.store.aborted",
	"proxy.http.passthrough",
	"proxy.http.passthrough_entry",
	"proxy.http.tunnel_id",
	"proxy.http.tunnel_phase",
	"proxy.http.tunnel_tls",
	"proxy.http.tunnel_server_name_mismatch",
	"proxy.http.tunnel_c2s_bytes",
	"proxy.http.tunnel_s2c_bytes",
	"proxy.http.tunnel_upgraded",
	"proxy.http.upgrade",
	"proxy.http.upgrade.c2s_bytes",
	"proxy.http.upgrade.s2c_bytes",
	"proxy.secret_swap.authorized",
	"proxy.secret_swap.swapped",
	"proxy.secret_swap.errors",
	"proxy.secret_swap.headers",
	"proxy.secret_swap.query_params",
	"proxy.secret_swap.body_places",
	"proxy.secret_swap.encoded",
	"proxy.secret_swap.retry.authorized",
	"proxy.secret_swap.retry.attempted",
	"proxy.secret_swap.retry.credential",
	"proxy.secret_swap.retry.status",
	"proxy.audit.type",
	"proxy.audit.enqueued",
	"proxy.audit.rows",
	"proxy.audit.attempts",
	"proxy.audit.unwritten",
	"proxy.audit.rows_one_by_one",
	"proxy.audit.handover.repurged",
	"proxy.audit.usage.kind",
	"proxy.audit.retention.http_rows",
	"proxy.audit.retention.socks_rows",
	"proxy.audit.retention.dns_rows",
	"proxy.audit.retention.files",
	"proxy.audit.retention.bytes",
	"proxy.audit.budget.limit",
	"proxy.audit.budget.bytes",
	"proxy.audit.budget.remaining",
	"proxy.audit.budget.truncated",
	"proxy.audit.budget.deleted",
)

// metricAttributes is every attribute a pool's process exports on a metric.
// Each has few values, because every combination is a time series of its own. No
// sandbox, host or project is named here.
var metricAttributes = keys(
	"oas.operation",
	"http.request.method",
	"http.route",
	"http.response.status_code",
	"proxy.blocked",
	"proxy.cache.hit",
	"proxy.audit.queue",
	"proxy.audit.store",
)

func keys(names ...attribute.Key) map[attribute.Key]bool {
	set := make(map[attribute.Key]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

func metricAttribute(kv attribute.KeyValue) bool { return metricAttributes[kv.Key] }

// exportedSpan is a span as it leaves the process: only its listed attributes,
// no events or links, and an error status without its text. The generated API
// handlers record an error's full text as an event, which can quote what a
// request asked for.
type exportedSpan struct {
	sdktrace.ReadOnlySpan
	attributes []attribute.KeyValue
	resource   *resource.Resource
}

func exportedSpans(spans []sdktrace.ReadOnlySpan, res *resource.Resource) []sdktrace.ReadOnlySpan {
	out := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, span := range spans {
		if !slices.Contains(spanScopes, span.InstrumentationScope().Name) {
			continue
		}
		// Attributes is the SDK's own slice, so it is cloned before it is cut.
		out = append(out, exportedSpan{
			ReadOnlySpan: span,
			attributes: slices.DeleteFunc(slices.Clone(span.Attributes()), func(kv attribute.KeyValue) bool {
				return !spanAttributes[kv.Key]
			}),
			resource: res,
		})
	}
	return out
}

func (s exportedSpan) Attributes() []attribute.KeyValue { return s.attributes }
func (s exportedSpan) Events() []sdktrace.Event         { return nil }
func (s exportedSpan) Links() []sdktrace.Link           { return nil }
func (s exportedSpan) DroppedEvents() int               { return 0 }
func (s exportedSpan) DroppedLinks() int                { return 0 }
func (s exportedSpan) Resource() *resource.Resource     { return s.resource }

func (s exportedSpan) Status() sdktrace.Status {
	return sdktrace.Status{Code: s.ReadOnlySpan.Status().Code}
}
