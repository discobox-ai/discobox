package telemetry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ogen-go/ogen/otelogen"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/discobox-ai/discobox/pkg/telemetry/telemetrytest"
)

// testScope is one whose spans are exported.
const testScope = otelogen.Name

func target(c *telemetrytest.Collector, traces, metrics bool, token string) Target {
	return Target{
		Endpoint: c.URL + "/base/", Headers: map[string]string{"Authorization": token},
		Traces: traces, Metrics: metrics, SamplingRatio: 1,
		Client: &http.Client{Transport: &http.Transport{}},
	}
}

func newTestPool(t *testing.T, log io.Writer) *Pool {
	t.Helper()
	pool, err := NewPool(t.Context(), PoolOptions{
		Service: ServicePoolAgent, Version: "v1", PoolID: "pool-1", MetricInterval: time.Hour,
		Logger: slog.New(slog.NewTextHandler(log, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Shutdown(context.Background()) })
	return pool
}

func (p *Pool) flushForTest(t *testing.T) {
	t.Helper()
	if err := p.tracers.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.meters.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func record(t *testing.T, p *Pool, name string) {
	t.Helper()
	_, span := p.TracerProvider().Tracer(testScope).Start(t.Context(), name)
	span.End()
	counter, err := p.MeterProvider().Meter("test").Int64Counter("test.requests")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(t.Context(), 1)
}

func TestAPoolExportsOnlyTheSignalsThatAreOn(t *testing.T) {
	for _, tc := range []struct {
		name            string
		traces, metrics bool
	}{{"disabled", false, false}, {"traces", true, false}, {"metrics", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			// None of these reach a pool's process: it takes its settings from
			// the server alone.
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "secret=from-the-environment")
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "X-Env=from-the-environment")
			t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
			c := telemetrytest.NewCollector(t)
			p := newTestPool(t, io.Discard)
			if err := p.Apply(target(c, tc.traces, tc.metrics, "Bearer one")); err != nil {
				t.Fatal(err)
			}
			record(t, p, "op")
			if err := p.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := len(c.SpanNames()) > 0; got != tc.traces {
				t.Errorf("spans exported = %v, want %v", got, tc.traces)
			}
			if total, _ := c.Count("test.requests"); (total > 0) != tc.metrics {
				t.Errorf("counter = %d, want exported %v", total, tc.metrics)
			}
			if tc.traces || tc.metrics {
				for _, resource := range c.Resources() {
					if resource["service.name"] != ServicePoolAgent || resource["discobox.pool.id"] != "pool-1" || resource["service.instance.id"] == "" {
						t.Errorf("resource = %v", resource)
					}
				}
				if c.Contains("from-the-environment") {
					t.Error("the export carries what the environment set")
				}
			}
		})
	}
}

// A new target takes over without a counter starting again or an open span
// being lost, and the old one is sent nothing more.
func TestANewTargetReplacesOnlyTheExporters(t *testing.T) {
	first, second := telemetrytest.NewCollector(t), telemetrytest.NewCollector(t)
	p := newTestPool(t, io.Discard)
	if err := p.Apply(target(first, true, true, "Bearer one")); err != nil {
		t.Fatal(err)
	}
	record(t, p, "before")
	_, open := p.TracerProvider().Tracer(testScope).Start(t.Context(), "open")
	p.flushForTest(t)
	if err := p.Apply(target(second, true, true, "Bearer two")); err != nil {
		t.Fatal(err)
	}
	open.End()
	record(t, p, "after")
	p.flushForTest(t)
	if got := first.SpanNames(); !slices.Equal(got, []string{"before"}) {
		t.Errorf("the first collector got %v", got)
	}
	if got := second.SpanNames(); !slices.Equal(got, []string{"open", "after"}) {
		t.Errorf("the second collector got %v", got)
	}
	if total, _ := second.Count("test.requests"); total != 2 {
		t.Errorf("counter after the change = %d, want 2", total)
	}
	for _, token := range second.Header("Authorization") {
		if token != "Bearer two" {
			t.Errorf("the second collector was sent %q", token)
		}
	}
	// Turned off, what is still queued is discarded.
	record(t, p, "queued")
	if err := p.Apply(Target{}); err != nil {
		t.Fatal(err)
	}
	record(t, p, "off")
	p.flushForTest(t)
	if got := second.SpanNames(); len(got) != 2 {
		t.Errorf("after turning traces off the collector got %v", got)
	}
}

func TestExportsCarryOnlyListedAttributesAndNoErrorText(t *testing.T) {
	const secret = "s3cr3t"
	c := telemetrytest.NewCollector(t)
	p := newTestPool(t, io.Discard)
	if err := p.Apply(target(c, true, true, "")); err != nil {
		t.Fatal(err)
	}
	_, span := p.TracerProvider().Tracer(testScope).Start(t.Context(), "op", trace.WithAttributes(
		attribute.String("url.full", secret), attribute.String("oas.operation", "list")))
	span.RecordError(errors.New(secret))
	span.SetStatus(codes.Error, secret)
	span.End()
	counter, err := p.MeterProvider().Meter("test").Int64Counter("test.requests")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{secret + "1", secret + "2"} {
		counter.Add(t.Context(), 1, metric.WithAttributes(attribute.String("url.full", value), attribute.String("oas.operation", "list")))
	}
	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.Contains(secret) {
		t.Error("the export carries the secret")
	}
	if spans := c.Spans(); len(spans) != 1 || spans[0].GetStatus().GetCode() != tracev1.Status_STATUS_CODE_ERROR || len(spans[0].GetAttributes()) != 1 {
		t.Errorf("spans = %v", spans)
	}
	if total, series := c.Count("test.requests"); total != 2 || series != 1 {
		t.Errorf("counter = %d over %d series, want 2 over 1", total, series)
	}
}

// A library's span, made with the provider it finds in its context, is not
// exported: the Docker client names one after a request's path.
func TestSpansOfALibraryAreNotExported(t *testing.T) {
	c := telemetrytest.NewCollector(t)
	p := newTestPool(t, io.Discard)
	if err := p.Apply(target(c, true, false, "")); err != nil {
		t.Fatal(err)
	}
	ctx, span := p.TracerProvider().Tracer(testScope).Start(t.Context(), "op")
	_, library := trace.SpanFromContext(ctx).TracerProvider().Tracer("library").Start(ctx, "GET /containers/private/json")
	library.End()
	span.End()
	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := c.SpanNames(); !slices.Equal(got, []string{"op"}) {
		t.Errorf("exported spans = %v, want only the process's own", got)
	}
}

// A collector that never answers holds neither a change nor a stop past its
// bound.
func TestAnUnavailableCollectorDoesNotHoldTheProcess(t *testing.T) {
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hang.Close()
	defer close(release)
	p := newTestPool(t, io.Discard)
	target := Target{Endpoint: hang.URL, Traces: true, Metrics: true, SamplingRatio: 1, Client: &http.Client{Transport: &http.Transport{}}}
	if err := p.Apply(target); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for range spanQueueSize * 2 {
		_, span := p.TracerProvider().Tracer(testScope).Start(t.Context(), "op")
		span.End()
	}
	if err := p.Apply(target); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("recording and changing the target took %s", took)
	}
	start = time.Now()
	if err := p.Shutdown(context.Background()); err == nil {
		t.Error("a stop that dropped its telemetry reported nothing")
	}
	if took := time.Since(start); took > ShutdownTimeout+2*time.Second {
		t.Errorf("the stop took %s, want at most %s", took, ShutdownTimeout)
	}
}

// A failed export is logged once, without what the collector answered or the
// credential, and a redirect is not followed.
func TestAFailedExportIsLoggedWithoutItsAnswer(t *testing.T) {
	c := telemetrytest.NewCollector(t)
	c.Answer(func(w http.ResponseWriter) {
		w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = io.WriteString(w, "you sent Bearer one")
	})
	var logged bytes.Buffer
	p := newTestPool(t, &logged)
	if err := p.Apply(target(c, true, false, "Bearer one")); err != nil {
		t.Fatal(err)
	}
	record(t, p, "one")
	p.flushForTest(t)
	record(t, p, "two")
	p.flushForTest(t)
	out := logged.String()
	if strings.Count(out, "telemetry export failed") != 1 || !strings.Contains(out, "answered 307") {
		t.Errorf("logged %q", out)
	}
	if strings.Contains(out, "Bearer") {
		t.Errorf("the log repeats the collector's answer: %q", out)
	}
}

// A target that cannot be used stops exports to the one before it.
func TestAnUnusableTargetTurnsExportsOff(t *testing.T) {
	c := telemetrytest.NewCollector(t)
	p := newTestPool(t, io.Discard)
	if err := p.Apply(target(c, true, true, "Bearer one")); err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(Target{Endpoint: "ftp://collector", Traces: true, Client: http.DefaultClient}); err == nil {
		t.Fatal("an ftp endpoint was accepted")
	}
	record(t, p, "op")
	p.flushForTest(t)
	if got := c.SpanNames(); len(got) != 0 {
		t.Errorf("the previous collector got %v", got)
	}
}
