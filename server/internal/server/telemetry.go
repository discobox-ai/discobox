package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// TelemetryOptions controls optional OpenTelemetry server instrumentation.
type TelemetryOptions struct {
	MetricsEnabled       bool
	MetricExportInterval time.Duration
}

func initTelemetry(ctx context.Context, opts TelemetryOptions) (func(context.Context) error, error) {
	if !opts.MetricsEnabled {
		return func(context.Context) error { return nil }, nil
	}
	if opts.MetricExportInterval <= 0 {
		opts.MetricExportInterval = time.Minute
	}

	res, err := telemetryResource(ctx)
	if err != nil {
		return nil, err
	}
	exporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("initialize OTLP metric exporter: %w", err)
	}
	provider := metric.NewMeterProvider(
		metric.WithResource(res),
		metric.WithReader(metric.NewPeriodicReader(exporter, metric.WithInterval(opts.MetricExportInterval))),
	)
	otel.SetMeterProvider(provider)

	return provider.Shutdown, nil
}

// telemetryResource describes this process to the metrics backend. Later
// options win, so OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES override the
// server's own service.name and service.version, and add attributes such as
// deployment.environment. The semconv version matches the SDK's own detectors:
// resource.New refuses to merge resources with different schema URLs.
//
// A malformed OTEL_RESOURCE_ATTRIBUTES entry is logged and skipped, not fatal:
// telemetry stays optional, so a typo in it must not stop the server.
func telemetryResource(ctx context.Context) (*resource.Resource, error) {
	res, err := resource.New(ctx,
		resource.WithSchemaURL(semconv.SchemaURL),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(
			semconv.ServiceName("discobox-server"),
			semconv.ServiceVersion(Version),
		),
		resource.WithFromEnv(),
	)
	if errors.Is(err, resource.ErrPartialResource) {
		log.Printf("OpenTelemetry resource: %v; exporting the attributes that parsed", err)
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("build OpenTelemetry resource: %w", err)
	}
	return res, nil
}
