package server

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/discobox-ai/discobox/pkg/telemetry"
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
	var stops telemetry.Stops
	if !opts.MetricsEnabled && !opts.TracesEnabled && !opts.LogsEnabled {
		return stops.Shutdown, nil
	}

	res, err := telemetryResource(ctx)
	if err != nil {
		return nil, err
	}
	if opts.MetricsEnabled {
		exporter, err := otlpmetrichttp.New(ctx)
		if err != nil {
			return nil, fmt.Errorf("initialize OTLP metric exporter: %w", err)
		}
		provider := telemetry.NewMeterProvider(res, exporter, opts.MetricExportInterval, nil)
		otel.SetMeterProvider(provider)
		stops = append(stops, provider.Shutdown)
	}
	if opts.TracesEnabled {
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			_ = stops.Shutdown(ctx)
			return nil, fmt.Errorf("initialize OTLP trace exporter: %w", err)
		}
		// The SDK reads OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG
		// itself, and the batcher its OTEL_BSP_* settings, when no option
		// here overrides them.
		provider := telemetry.NewTracerProvider(res, exporter, nil)
		otel.SetTracerProvider(provider)
		// W3C trace context only. Baggage is left out: it is whatever the
		// caller chose to send, and nothing here reads it.
		otel.SetTextMapPropagator(propagation.TraceContext{})
		stops = append(stops, provider.Shutdown)
	}
	if opts.LogsEnabled {
		exporter, err := otlploghttp.New(ctx)
		if err != nil {
			_ = stops.Shutdown(ctx)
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
		stops = append(stops, func(ctx context.Context) error {
			restore()
			return provider.Shutdown(ctx)
		})
	}
	return stops.Shutdown, nil
}

// telemetryResource describes this process to the telemetry backend.
// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES override the server's own
// service.name and service.version, and add attributes such as
// deployment.environment.
func telemetryResource(ctx context.Context) (*resource.Resource, error) {
	return telemetry.NewResource(ctx, "discobox-server", Version, resource.WithFromEnv())
}
