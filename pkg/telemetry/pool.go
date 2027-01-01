package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	// ServicePoolAgent and ServicePoolProxy are the service names of a pool's
	// two processes.
	ServicePoolAgent = "discobox-pool-agent"
	ServicePoolProxy = "discobox-pool-proxy"

	// PoolIDKey names the pool a process belongs to, so that one collector can
	// tell several pools' processes apart.
	PoolIDKey = attribute.Key("discobox.pool.id")

	// exportTimeout bounds one export, its retries included.
	exportTimeout = 30 * time.Second
	// requestTimeout bounds one request of an export.
	requestTimeout = 10 * time.Second

	spanQueueSize    = 2048
	spanBatchSize    = 512
	spanBatchTimeout = 5 * time.Second
	attributeLimit   = 1024
)

// PoolOptions says which process a Pool is for.
type PoolOptions struct {
	// Service is ServicePoolAgent or ServicePoolProxy.
	Service string
	// Version is the process's release, left out of what it exports when empty.
	Version string
	PoolID  string
	Logger  *slog.Logger
	// MetricInterval is how often metrics are exported; zero is
	// DefaultMetricInterval.
	MetricInterval time.Duration
}

// Target is where a pool's process exports to, and what.
type Target struct {
	// Endpoint is the collector's OTLP/HTTP base URL. The signal's path,
	// /v1/traces or /v1/metrics, is added to it.
	Endpoint string
	// Headers are sent with every export. They can hold a credential, and are
	// never logged.
	Headers map[string]string
	Traces  bool
	Metrics bool
	// SamplingRatio is the share of traces recorded, between 0 and 1.
	SamplingRatio float64
	// Client sends the exports. It decides which addresses they may reach.
	Client *http.Client
}

// Pool is the telemetry of one process of a pool. Its providers are made once
// and last as long as the process, so a span open while the settings change is
// still exported, and a counter never restarts. Apply swaps only what the
// providers export through and the ratio they sample by.
//
// It never reads the OTEL_* environment and installs no global provider. A
// library can still find a provider through a span in its context, so what is
// exported is held to a list of instrumentation scopes (spanScopes).
type Pool struct {
	tracers *sdktrace.TracerProvider
	meters  *sdkmetric.MeterProvider
	sampler *sampler
	spans   *spanExporter
	metrics *metricExporter

	// ctx ends every export still running once Shutdown gives up on them.
	ctx  context.Context
	stop context.CancelFunc

	// mu serializes Apply and Shutdown; closed is set by the second.
	mu     sync.Mutex
	closed bool
}

// NewPool returns a Pool that exports nothing until Apply gives it a target.
func NewPool(ctx context.Context, opts PoolOptions) (*Pool, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	res, err := NewResource(ctx, opts.Service, opts.Version, resource.WithAttributes(
		// An old and a new process of one pool can run at once.
		semconv.ServiceInstanceID(uuid.NewString()),
		PoolIDKey.String(opts.PoolID),
	))
	if err != nil {
		return nil, err
	}
	base, stop := context.WithCancel(context.WithoutCancel(ctx))
	p := &Pool{
		sampler: newSampler(),
		// The SDK adds OTEL_RESOURCE_ATTRIBUTES to the resource it is given, so
		// the exporters put back this one.
		spans:   &spanExporter{resource: res, log: exportLog{logger: opts.Logger, signal: "traces"}},
		metrics: &metricExporter{resource: res, log: exportLog{logger: opts.Logger, signal: "metrics"}},
		ctx:     base,
		stop:    stop,
	}
	// Every setting the SDK would otherwise read from the environment is given
	// here.
	p.tracers = NewTracerProvider(res, p.spans,
		[]sdktrace.BatchSpanProcessorOption{
			sdktrace.WithMaxQueueSize(spanQueueSize),
			sdktrace.WithMaxExportBatchSize(spanBatchSize),
			sdktrace.WithBatchTimeout(spanBatchTimeout),
			sdktrace.WithExportTimeout(exportTimeout),
		},
		sdktrace.WithSampler(p.sampler),
		sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{
			AttributeValueLengthLimit:   attributeLimit,
			AttributeValueDepthLimit:    sdktrace.DefaultAttributeValueDepthLimit,
			AttributeCountLimit:         sdktrace.DefaultAttributeCountLimit,
			EventCountLimit:             sdktrace.DefaultEventCountLimit,
			LinkCountLimit:              sdktrace.DefaultLinkCountLimit,
			AttributePerEventCountLimit: sdktrace.DefaultAttributePerEventCountLimit,
			AttributePerLinkCountLimit:  sdktrace.DefaultAttributePerLinkCountLimit,
		}),
	)
	p.meters = NewMeterProvider(res, p.metrics, opts.MetricInterval,
		[]sdkmetric.PeriodicReaderOption{sdkmetric.WithTimeout(exportTimeout)},
		// An unlisted attribute is removed before the values are added up. In
		// the exporter it would be too late: it would leave several series
		// with the same attributes.
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Name: "*"},
			sdkmetric.Stream{AttributeFilter: metricAttribute},
		)),
		// An exemplar carries the attributes the view removed.
		sdkmetric.WithExemplarFilter(exemplar.AlwaysOffFilter),
	)
	return p, nil
}

// TracerProvider is what the process's own instrumentation makes spans with.
func (p *Pool) TracerProvider() trace.TracerProvider { return p.tracers }

// MeterProvider is what the process's own instrumentation makes metrics with.
func (p *Pool) MeterProvider() metric.MeterProvider { return p.meters }

// Apply exports to target from now on. A signal that is off is discarded. An
// export already under way to the previous target has up to ShutdownTimeout to
// finish, and Apply does not wait for it. A target Apply cannot use turns
// exports off rather than leave the previous one, whose credential may have
// been replaced for a reason, and is returned as an error.
func (p *Pool) Apply(target Target) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	spans, metrics, err := p.exporters(target)
	if err != nil {
		target.Traces, target.Metrics = false, false
	}
	p.sampler.set(target.Traces, target.SamplingRatio)
	p.spans.log.reset()
	p.metrics.log.reset()
	retired := []interface{ retire(time.Duration) }{p.spans.slot.swap(spans), p.metrics.slot.swap(metrics)}
	for _, old := range retired {
		go old.retire(ShutdownTimeout)
	}
	return err
}

// Shutdown sends what is queued to the current target and stops, within
// ShutdownTimeout or until ctx ends, whichever is first. Past that, whatever is
// not sent is dropped.
func (p *Pool) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	ctx, cancel := context.WithTimeout(ctx, ShutdownTimeout)
	defer cancel()
	// Beside each other, so that a trace export that hangs does not use up the
	// time the metrics have. Neither provider's own Shutdown is trusted to end
	// with ctx: an export under way can hold it.
	done := make(chan error, 2)
	for _, stop := range (Stops{p.tracers.Shutdown, p.meters.Shutdown}) {
		go func() { done <- stop(ctx) }()
	}
	var errs []error
	for range 2 {
		select {
		case err := <-done:
			errs = append(errs, err)
		case <-ctx.Done():
			errs = append(errs, ctx.Err())
		}
	}
	p.stop()
	return errors.Join(errs...)
}

// exporters makes the exporters target asks for; a signal that is off has none.
func (p *Pool) exporters(target Target) (*exporter[sdktrace.SpanExporter], *exporter[sdkmetric.Exporter], error) {
	if !target.Traces && !target.Metrics {
		return nil, nil, nil
	}
	if target.Client == nil {
		return nil, nil, errors.New("no HTTP client to export telemetry with")
	}
	endpoint, err := url.Parse(target.Endpoint)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return nil, nil, errors.New("the telemetry endpoint is not an http or https URL")
	}
	// An empty map rather than none: it replaces OTEL_EXPORTER_OTLP_HEADERS.
	headers := map[string]string{}
	maps.Copy(headers, target.Headers)
	traceClient, traceStatus := recordingClient(target.Client)
	var madeTraces sdktrace.SpanExporter
	if target.Traces {
		madeTraces, err = otlptracehttp.New(p.ctx,
			otlptracehttp.WithEndpointURL(signalURL(endpoint, "v1/traces")),
			otlptracehttp.WithTLSClientConfig(nil),
			otlptracehttp.WithHTTPClient(traceClient),
			otlptracehttp.WithHeaders(headers),
			otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
			otlptracehttp.WithCompression(otlptracehttp.GzipCompression),
			otlptracehttp.WithRetry(otlptracehttp.RetryConfig(retry)),
		)
		if err != nil {
			return nil, nil, fmt.Errorf("make the trace exporter: %w", err)
		}
	}
	metricClient, metricStatus := recordingClient(target.Client)
	var madeMetrics sdkmetric.Exporter
	if target.Metrics {
		madeMetrics, err = otlpmetrichttp.New(p.ctx,
			otlpmetrichttp.WithEndpointURL(signalURL(endpoint, "v1/metrics")),
			otlpmetrichttp.WithTLSClientConfig(nil),
			otlpmetrichttp.WithHTTPClient(metricClient),
			otlpmetrichttp.WithHeaders(headers),
			otlpmetrichttp.WithCompression(otlpmetrichttp.GzipCompression),
			otlpmetrichttp.WithRetry(otlpmetrichttp.RetryConfig(retry)),
			otlpmetrichttp.WithTemporalitySelector(sdkmetric.DefaultTemporalitySelector),
			otlpmetrichttp.WithAggregationSelector(sdkmetric.DefaultAggregationSelector),
		)
		if err != nil {
			return nil, nil, fmt.Errorf("make the metric exporter: %w", err)
		}
	}
	// Last, once nothing can fail: newExporter takes a context from p.ctx that
	// only retire gives back, and an exporter dropped here is never retired.
	var spans *exporter[sdktrace.SpanExporter]
	if target.Traces {
		spans = newExporter(p.ctx, madeTraces, traceClient, traceStatus)
	}
	var metrics *exporter[sdkmetric.Exporter]
	if target.Metrics {
		metrics = newExporter(p.ctx, madeMetrics, metricClient, metricStatus)
	}
	return spans, metrics, nil
}

func signalURL(endpoint *url.URL, path string) string {
	return endpoint.Scheme + "://" + endpoint.Host + strings.TrimRight(endpoint.EscapedPath(), "/") + "/" + path
}

// retry is the exporters' retry policy, which exportTimeout also bounds.
var retry = struct {
	Enabled         bool
	InitialInterval time.Duration
	MaxInterval     time.Duration
	MaxElapsedTime  time.Duration
}{Enabled: true, InitialInterval: time.Second, MaxInterval: 10 * time.Second, MaxElapsedTime: exportTimeout}
