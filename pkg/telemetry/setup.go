// Package telemetry sets up OpenTelemetry for the server, the pool agent and
// the pool proxy.
//
// The server reads its settings from the OTEL_* environment when it starts,
// and uses the constructors in this file. A pool's processes take their
// settings from the server while they run, and use Pool, which swaps exporters
// under providers that last as long as the process.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// ShutdownTimeout bounds the last send of telemetry when a process stops. The
// OTLP exporters retry an unreachable collector for up to a minute, and a
// collector that is down must not hold a process's exit that long.
const ShutdownTimeout = 5 * time.Second

// DefaultMetricInterval is how often metrics are exported.
const DefaultMetricInterval = time.Minute

// NewResource describes a process to the telemetry backend: its service name
// and version, the SDK, and then opts, which win over both. An empty version is
// left out. The semconv version matches the SDK's own detectors, because
// resource.New does not merge resources with different schema URLs.
//
// Attributes that do not parse, such as a malformed OTEL_RESOURCE_ATTRIBUTES
// entry, are logged and skipped. Telemetry is optional, so a typo in it must
// not stop a process.
func NewResource(ctx context.Context, service, version string, opts ...resource.Option) (*resource.Resource, error) {
	attributes := []attribute.KeyValue{semconv.ServiceName(service)}
	if version != "" {
		attributes = append(attributes, semconv.ServiceVersion(version))
	}
	res, err := resource.New(ctx, append([]resource.Option{
		resource.WithSchemaURL(semconv.SchemaURL),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attributes...),
	}, opts...)...)
	if errors.Is(err, resource.ErrPartialResource) {
		log.Printf("OpenTelemetry resource: %v; exporting the attributes that parsed", err)
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("build OpenTelemetry resource: %w", err)
	}
	return res, nil
}

// NewMeterProvider returns a meter provider that exports through exporter
// every interval, or every DefaultMetricInterval when interval is not positive.
// What reader leaves unset the SDK reads from its OTEL_METRIC_EXPORT_*
// variables.
func NewMeterProvider(res *resource.Resource, exporter metric.Exporter, interval time.Duration, reader []metric.PeriodicReaderOption, opts ...metric.Option) *metric.MeterProvider {
	if interval <= 0 {
		interval = DefaultMetricInterval
	}
	return metric.NewMeterProvider(append([]metric.Option{
		metric.WithResource(res),
		metric.WithReader(metric.NewPeriodicReader(exporter, append([]metric.PeriodicReaderOption{metric.WithInterval(interval)}, reader...)...)),
	}, opts...)...)
}

// NewTracerProvider returns a tracer provider that exports through exporter in
// batches. What batch leaves unset, and the sampler when opts sets none, the
// SDK reads from its OTEL_BSP_* and OTEL_TRACES_SAMPLER variables.
func NewTracerProvider(res *resource.Resource, exporter sdktrace.SpanExporter, batch []sdktrace.BatchSpanProcessorOption, opts ...sdktrace.TracerProviderOption) *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(append([]sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(exporter, batch...),
	}, opts...)...)
}

// Stops is what stops a process's telemetry, in the order it was started.
type Stops []func(context.Context) error

// Shutdown flushes and stops each of them.
func (s Stops) Shutdown(ctx context.Context) error {
	var errs []error
	for _, stop := range s {
		errs = append(errs, stop(ctx))
	}
	return errors.Join(errs...)
}
