package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// TelemetryOptions controls optional OpenTelemetry server instrumentation.
type TelemetryOptions struct {
	MetricsEnabled       bool
	MetricExportInterval time.Duration
	TracesEnabled        bool
	LogsEnabled          bool
	// LogOutput is config.LogOutput: where log records go while LogsEnabled.
	LogOutput string
}

// telemetryShutdownTimeout bounds the final flush of metrics, spans and log
// records when the
// server stops. The OTLP exporters retry an unreachable collector for up to a
// minute, and a collector that is down must not hold the server's exit that
// long.
const telemetryShutdownTimeout = 5 * time.Second

// initTelemetry installs the global meter, tracer and logger providers that
// are enabled, and returns what flushes and stops them. With logs enabled it
// also makes the default slog logger, and the log package's with it, write
// where opts.LogOutput says (installLogOutput); stopping puts the console back
// before the last records are flushed, so a line logged after that is not lost
// on a server that logs to OTLP alone. It runs before the
// router is built: otelhttp and the generated ogen server take the global
// providers when they are constructed, and with the tracer provider and the
// propagator set first, an incoming traceparent continues its trace and the
// operation spans nest under the request's span.
func initTelemetry(ctx context.Context, opts TelemetryOptions) (func(context.Context) error, error) {
	var shutdowns []func(context.Context) error
	shutdown := func(ctx context.Context) error {
		var errs []error
		for _, stop := range shutdowns {
			errs = append(errs, stop(ctx))
		}
		return errors.Join(errs...)
	}
	if !opts.MetricsEnabled && !opts.TracesEnabled && !opts.LogsEnabled {
		return shutdown, nil
	}

	res, err := telemetryResource(ctx)
	if err != nil {
		return nil, err
	}
	if opts.MetricsEnabled {
		if opts.MetricExportInterval <= 0 {
			opts.MetricExportInterval = time.Minute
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
		shutdowns = append(shutdowns, provider.Shutdown)
	}
	if opts.TracesEnabled {
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			_ = shutdown(ctx)
			return nil, fmt.Errorf("initialize OTLP trace exporter: %w", err)
		}
		// The SDK reads OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG
		// itself, and the batcher its OTEL_BSP_* settings, when no option
		// here overrides them.
		provider := sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithBatcher(exporter),
		)
		otel.SetTracerProvider(provider)
		// W3C trace context only. Baggage is left out: it is whatever the
		// caller chose to send, and nothing here reads it.
		otel.SetTextMapPropagator(propagation.TraceContext{})
		shutdowns = append(shutdowns, provider.Shutdown)
	}
	if opts.LogsEnabled {
		exporter, err := otlploghttp.New(ctx)
		if err != nil {
			_ = shutdown(ctx)
			return nil, fmt.Errorf("initialize OTLP log exporter: %w", err)
		}
		// The SDK reads the batcher's OTEL_BLRP_* settings itself. A record
		// takes the trace and span IDs of the span in the context it was
		// logged with.
		provider := sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)),
		)
		otel.SetLoggerProvider(provider)
		restore := installLogOutput(provider, opts.LogOutput)
		shutdowns = append(shutdowns, func(ctx context.Context) error {
			restore()
			return provider.Shutdown(ctx)
		})
	}
	return shutdown, nil
}

// telemetryResource describes this process to the telemetry backend. Later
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
