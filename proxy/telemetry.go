package proxy

import (
	"context"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/discobox-ai/discobox/pkg/hostport"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
)

const tracerName = "github.com/discobox-ai/discobox/proxy"

// instruments is what the proxy measures itself with.
type instruments struct {
	// swapper knows the raw secrets a client holds, which are kept out of the
	// host names it asks for.
	swapper         *secrets.Swapper
	tracer          trace.Tracer
	requestDuration metric.Float64Histogram
	cacheLookups    metric.Int64Counter
}

// telemetryProviders is cfg's providers, or the process's global ones for each
// it leaves nil.
func telemetryProviders(cfg Config) audit.Telemetry {
	providers := audit.Telemetry{TracerProvider: cfg.TracerProvider, MeterProvider: cfg.MeterProvider}
	if providers.TracerProvider == nil {
		providers.TracerProvider = otel.GetTracerProvider()
	}
	if providers.MeterProvider == nil {
		providers.MeterProvider = otel.GetMeterProvider()
	}
	return providers
}

func newInstruments(providers audit.Telemetry, swapper *secrets.Swapper) (*instruments, error) {
	meter := providers.MeterProvider.Meter(tracerName)
	duration, err := meter.Float64Histogram("proxy.request.duration",
		metric.WithDescription("How long HTTP requests through the proxy took, to the end of their response"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300))
	if err != nil {
		return nil, err
	}
	lookups, err := meter.Int64Counter("proxy.cache.lookups",
		metric.WithDescription("Response cache lookups, by whether they hit"),
		metric.WithUnit("{lookup}"))
	if err != nil {
		return nil, err
	}
	return &instruments{
		swapper:         swapper,
		tracer:          providers.TracerProvider.Tracer(tracerName),
		requestDuration: duration,
		cacheLookups:    lookups,
	}, nil
}

// recordSpanError marks a span failed. The error's text is left out: it can
// quote a URL or what an upstream sent, and a span leaves the pool.
func recordSpanError(span trace.Span, err error) {
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
}

// backgroundFailed reports a failure of work no request waits for, on its span
// and in the log, since a span is exported only while someone collects it. One
// that a close or a drain stopped is no failure.
func backgroundFailed(ctx context.Context, span trace.Span, what string, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	recordSpanError(span, err)
	log.Printf("proxy: %s: %v", what, err)
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func clientAttrs(client clientIdentity) []attribute.KeyValue {
	if client.ID == "" {
		return nil
	}
	return []attribute.KeyValue{attribute.String("proxy.client.id", client.ID)}
}

// serverAttrs name the host and port of an authority a client asked for. The
// client writes that text, so it is a host here only when it can be one: it is
// left out when it is not an address or a host name, or may hold a raw secret
// of the client's. A span starts before its request waits for the values the
// proxy does not hold yet, so a value not fetched counts as one it may hold.
func (i *instruments) serverAttrs(authority, clientID string) []attribute.KeyValue {
	if i.swapper.MayHoldRaw(clientID, authority) {
		return nil
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		host, port = authority, ""
	}
	name := hostscope.Normalize(host)
	if _, err := netip.ParseAddr(name); err != nil && !hostName(name) {
		return nil
	}
	attrs := []attribute.KeyValue{attribute.String("server.address", name)}
	if canonical, ok := hostport.Port(port); ok {
		if number, err := strconv.Atoi(canonical); err == nil {
			attrs = append(attrs, attribute.Int("server.port", number))
		}
	}
	return attrs
}

// methodAttr is a request's method, one of the known ones or "_OTHER": a client
// can send any text as a method.
func methodAttr(method string) attribute.KeyValue {
	switch method {
	case http.MethodConnect, http.MethodDelete, http.MethodGet, http.MethodHead, http.MethodOptions,
		http.MethodPatch, http.MethodPost, http.MethodPut, http.MethodTrace:
	default:
		method = "_OTHER"
	}
	return attribute.String("http.request.method", method)
}

// requestTrace is one HTTP request's span and the measure of how long it took,
// which end together.
type requestTrace struct {
	trace.Span
	instruments *instruments
	start       time.Time
	method      attribute.KeyValue

	mu      sync.Mutex
	status  int
	blocked bool
	ended   bool
}

// startRequest begins a request's span, in a trace of its own: a client's
// connection can stay open for days, and each of its requests is sampled apart.
func (i *instruments) startRequest(ctx context.Context, method string, attrs ...attribute.KeyValue) (context.Context, *requestTrace) {
	r := &requestTrace{instruments: i, start: time.Now(), method: methodAttr(method)}
	ctx, r.Span = i.tracer.Start(ctx, "proxy.http.request", trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(append(attrs, r.method)...))
	return ctx, r
}

// answered notes the status the client is answered with.
func (r *requestTrace) answered(status int) {
	r.mu.Lock()
	r.status = status
	r.mu.Unlock()
	r.SetAttributes(attribute.Int("http.response.status_code", status))
}

// refused notes a request the proxy answered itself, and the status it
// answered.
func (r *requestTrace) refused(status int) {
	r.mu.Lock()
	r.blocked = true
	r.mu.Unlock()
	r.SetAttributes(attribute.Bool("proxy.blocked", true))
	r.answered(status)
}

// End ends the span and records the request's duration, once.
func (r *requestTrace) End(options ...trace.SpanEndOption) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		return
	}
	r.ended = true
	r.Span.End(options...)
	attrs := []attribute.KeyValue{r.method, attribute.Bool("proxy.blocked", r.blocked)}
	if r.status != 0 {
		attrs = append(attrs, attribute.Int("http.response.status_code", r.status))
	}
	r.instruments.requestDuration.Record(context.Background(), time.Since(r.start).Seconds(), metric.WithAttributes(attrs...))
}

// lookedUp counts a response cache lookup.
func (i *instruments) lookedUp(hit bool) {
	i.cacheLookups.Add(context.Background(), 1, metric.WithAttributes(attribute.Bool("proxy.cache.hit", hit)))
}
