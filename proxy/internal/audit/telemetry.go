package audit

import (
	"context"
	"log"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// Telemetry is what a recorder makes its spans and metrics with. A nil provider
// makes none.
type Telemetry struct {
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

// The stores a write can fail in, as proxy.audit.store names them.
const (
	storeDatabase = "database"
	storeBody     = "body"
	storeStream   = "stream"
)

// failureLogInterval is the least time between two log lines about a store's
// failed writes. On a full disk every write fails.
const failureLogInterval = time.Minute

// instruments is what the recorder measures itself with.
type instruments struct {
	tracer        trace.Tracer
	writeFailures metric.Int64Counter

	mu     sync.Mutex
	logged map[string]time.Time
}

func newInstruments(providers Telemetry, r *Recorder) (*instruments, error) {
	if providers.TracerProvider == nil {
		providers.TracerProvider = tracenoop.NewTracerProvider()
	}
	if providers.MeterProvider == nil {
		providers.MeterProvider = metricnoop.NewMeterProvider()
	}
	meter := providers.MeterProvider.Meter(tracerName)
	failures, err := meter.Int64Counter("proxy.audit.write_failures",
		metric.WithDescription("Audit writes that failed, by where they were going. A database write that is tried again counts each time"),
		metric.WithUnit("{failure}"))
	if err != nil {
		return nil, err
	}
	depth, err := meter.Int64ObservableGauge("proxy.audit.queue.depth",
		metric.WithDescription("Audit events waiting to be written"),
		metric.WithUnit("{event}"))
	if err != nil {
		return nil, err
	}
	dropped, err := meter.Int64ObservableCounter("proxy.audit.dropped",
		metric.WithDescription("Audit events that were never written"),
		metric.WithUnit("{event}"))
	if err != nil {
		return nil, err
	}
	// The DNS lookups have a queue of their own.
	events := metric.WithAttributes(attribute.String("proxy.audit.queue", "events"))
	dns := metric.WithAttributes(attribute.String("proxy.audit.queue", "dns"))
	if _, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(depth, int64(len(r.ch)), events)
		o.ObserveInt64(depth, int64(len(r.dnsCh)), dns)
		o.ObserveInt64(dropped, int64(r.dropped.Load()), events) //nolint:gosec // A count of events, far below the limit.
		o.ObserveInt64(dropped, int64(r.dnsDropped.Load()), dns) //nolint:gosec // As above.
		return nil
	}, depth, dropped); err != nil {
		return nil, err
	}
	return &instruments{tracer: providers.TracerProvider.Tracer(tracerName), writeFailures: failures, logged: map[string]time.Time{}}, nil
}

// writeFailed counts a failed write to store and logs it, at most once every
// failureLogInterval for each store.
func (i *instruments) writeFailed(store string, err error) {
	i.writeFailures.Add(context.Background(), 1, metric.WithAttributes(attribute.String("proxy.audit.store", store)))
	i.log(store, "write the audit "+store, err)
}

// log logs a background failure, at most once every failureLogInterval for each
// kind.
func (i *instruments) log(kind, what string, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if since := time.Since(i.logged[kind]); since < failureLogInterval {
		return
	}
	i.logged[kind] = time.Now()
	log.Printf("proxy: %s: %v", what, err)
}

// usageFailed reports a failed read of what a model response used: on its span,
// and in the log unless ctx ended, which is how a closing recorder stops one.
func (i *instruments) usageFailed(ctx context.Context, span trace.Span, err error) {
	recordError(span, err)
	if err != nil && ctx.Err() == nil {
		i.log("usage", "read the usage of a recorded response", err)
	}
}

// recordError marks a span failed. The error's text is left out: it can quote
// what a request or a response held, and a span leaves the pool.
func recordError(span trace.Span, err error) {
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
}
