package server

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// The exported resource carries OTEL_RESOURCE_ATTRIBUTES beside the server's
// own service.name and service.version.
func TestTelemetryResourceHonorsResourceAttributesEnv(t *testing.T) {
	var (
		mu    sync.Mutex
		attrs map[string]string
	)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req collectormetrics.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Errorf("decode export: %v", err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, rm := range req.GetResourceMetrics() {
			attrs = map[string]string{}
			for _, kv := range rm.GetResource().GetAttributes() {
				attrs[kv.GetKey()] = kv.GetValue().GetStringValue()
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=staging")
	t.Setenv("OTEL_SERVICE_NAME", "discobox-staging")
	restoreGlobalTelemetry(t)

	shutdown, err := initTelemetry(context.Background(), TelemetryOptions{
		MetricsEnabled:       true,
		MetricExportInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	counter, err := otel.Meter("test").Int64Counter("test.requests")
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	counter.Add(context.Background(), 1)
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if attrs == nil {
		t.Fatal("no metrics exported")
	}
	t.Logf("exported resource: %v", attrs)
	if got := attrs["deployment.environment"]; got != "staging" {
		t.Errorf("deployment.environment = %q, want %q (resource %v)", got, "staging", attrs)
	}
	if got := attrs["service.name"]; got != "discobox-staging" {
		t.Errorf("service.name = %q, want OTEL_SERVICE_NAME's discobox-staging", got)
	}
}

// With no OpenTelemetry environment, the resource names the server, its
// version and the SDK, under the semantic conventions' schema URL.
func TestTelemetryResourceDefaults(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "")

	res, err := telemetryResource(context.Background())
	if err != nil {
		t.Fatalf("telemetryResource: %v", err)
	}
	if res.SchemaURL() != semconv.SchemaURL {
		t.Errorf("schema URL = %q, want %q", res.SchemaURL(), semconv.SchemaURL)
	}
	want := map[attribute.Key]string{
		semconv.ServiceNameKey:          "discobox-server",
		semconv.ServiceVersionKey:       Version,
		semconv.TelemetrySDKLanguageKey: "go",
		semconv.TelemetrySDKNameKey:     "opentelemetry",
	}
	set := res.Set()
	for key, value := range want {
		if got, ok := set.Value(key); !ok || got.AsString() != value {
			t.Errorf("%s = %q, want %q (resource %v)", key, got.AsString(), value, res)
		}
	}
}

// A malformed OTEL_RESOURCE_ATTRIBUTES entry is skipped: the attributes that
// parse are kept, and the server still starts.
func TestTelemetryResourceToleratesMalformedResourceAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=staging,oops,")
	t.Setenv("OTEL_SERVICE_NAME", "")

	res, err := telemetryResource(context.Background())
	if err != nil {
		t.Fatalf("telemetryResource: %v", err)
	}
	set := res.Set()
	if got, _ := set.Value("deployment.environment"); got.AsString() != "staging" {
		t.Errorf("deployment.environment = %q, want staging (resource %v)", got.AsString(), res)
	}
	if got, _ := set.Value(semconv.ServiceNameKey); got.AsString() != "discobox-server" {
		t.Errorf("service.name = %q, want discobox-server (resource %v)", got.AsString(), res)
	}
}

// otlpTraceReceiver is a test OTLP/HTTP collector that keeps every span it is
// sent, with its resource's attributes.
type otlpTraceReceiver struct {
	*httptest.Server

	mu       sync.Mutex
	exports  int
	spans    []*tracev1.Span
	resource map[string]string
}

func newOTLPTraceReceiver(t *testing.T) *otlpTraceReceiver {
	t.Helper()
	r := &otlpTraceReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/traces" {
			t.Errorf("export to %s, want /v1/traces", req.URL.Path)
		}
		body, _ := io.ReadAll(req.Body)
		var export collectortrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &export); err != nil {
			t.Errorf("decode export: %v", err)
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.exports++
		for _, rs := range export.GetResourceSpans() {
			r.resource = map[string]string{}
			for _, kv := range rs.GetResource().GetAttributes() {
				r.resource[kv.GetKey()] = kv.GetValue().GetStringValue()
			}
			for _, ss := range rs.GetScopeSpans() {
				r.spans = append(r.spans, ss.GetSpans()...)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.Close)
	return r
}

// restoreGlobalTelemetry puts back the global providers and propagator
// initTelemetry replaced, so one test's SDK does not outlive it. One left as
// it was is not set again: the SDK logs setting a global to itself.
func restoreGlobalTelemetry(t *testing.T) {
	t.Helper()
	tracer, meter, propagator := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		if otel.GetTracerProvider() != tracer {
			otel.SetTracerProvider(tracer)
		}
		if otel.GetMeterProvider() != meter {
			otel.SetMeterProvider(meter)
		}
		if otel.GetTextMapPropagator() != propagator {
			otel.SetTextMapPropagator(propagator)
		}
	})
}

// serveTracedRequest builds the router the way Run does, after telemetry is
// initialized, and serves one generated API route through it.
func serveTracedRequest(t *testing.T, traceparent string) {
	t.Helper()
	handler := otelhttp.NewHandler(newStubRouterForTest(), "discobox-server")
	req := jsonRequest(http.MethodGet, "/projects/"+testDefaultProjectID+"/sandboxes", "")
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sandboxes status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

// With OTEL_TRACES_EXPORTER=otlp, a request carrying traceparent is exported
// in that trace: the HTTP span is the caller's span's child, the generated
// operation's span nests under it, and both carry the configured resource.
func TestTelemetryExportsTracesContinuingTraceparent(t *testing.T) {
	receiver := newOTLPTraceReceiver(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=staging")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	restoreGlobalTelemetry(t)

	shutdown, err := initTelemetry(context.Background(), TelemetryOptions{TracesEnabled: true})
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	const (
		traceID      = "4bf92f3577b34da6a3ce929d0e0e4736"
		parentSpanID = "00f067aa0ba902b7"
	)
	serveTracedRequest(t, "00-"+traceID+"-"+parentSpanID+"-01")
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if len(receiver.spans) < 2 {
		t.Fatalf("exported %d spans, want the HTTP span and the operation span", len(receiver.spans))
	}
	if got := receiver.resource["deployment.environment"]; got != "staging" {
		t.Errorf("deployment.environment = %q, want staging (resource %v)", got, receiver.resource)
	}
	if got := receiver.resource["service.name"]; got != "discobox-server" {
		t.Errorf("service.name = %q, want discobox-server", got)
	}
	byID := map[string]*tracev1.Span{}
	for _, span := range receiver.spans {
		byID[hex.EncodeToString(span.GetSpanId())] = span
		if got := hex.EncodeToString(span.GetTraceId()); got != traceID {
			t.Errorf("span %q is in trace %s, want the traceparent's %s", span.GetName(), got, traceID)
		}
	}
	var httpSpan *tracev1.Span
	for _, span := range receiver.spans {
		if hex.EncodeToString(span.GetParentSpanId()) == parentSpanID {
			httpSpan = span
		}
	}
	if httpSpan == nil {
		t.Fatalf("no span is a child of the traceparent's span %s", parentSpanID)
	}
	var nested bool
	for _, span := range receiver.spans {
		if span != httpSpan && hex.EncodeToString(span.GetParentSpanId()) == hex.EncodeToString(httpSpan.GetSpanId()) {
			nested = true
			t.Logf("operation span %q under HTTP span %q", span.GetName(), httpSpan.GetName())
		}
	}
	if !nested {
		t.Errorf("no operation span nests under the HTTP span %q", httpSpan.GetName())
	}
}

// With OTEL_TRACES_EXPORTER unset, or with every trace sampled out, the
// collector is sent nothing.
func TestTelemetryExportsNoTracesUnlessEnabledAndSampled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opts    TelemetryOptions
		sampler string
	}{
		{name: "traces off", opts: TelemetryOptions{}},
		{name: "always_off sampler", opts: TelemetryOptions{TracesEnabled: true}, sampler: "always_off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiver := newOTLPTraceReceiver(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
			t.Setenv("OTEL_TRACES_SAMPLER", tc.sampler)
			restoreGlobalTelemetry(t)

			shutdown, err := initTelemetry(context.Background(), tc.opts)
			if err != nil {
				t.Fatalf("initTelemetry: %v", err)
			}
			serveTracedRequest(t, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
			if err := shutdown(context.Background()); err != nil {
				t.Fatalf("shutdown: %v", err)
			}
			receiver.mu.Lock()
			defer receiver.mu.Unlock()
			if receiver.exports != 0 || len(receiver.spans) != 0 {
				t.Fatalf("collector got %d exports, %d spans; want none", receiver.exports, len(receiver.spans))
			}
		})
	}
}

// A collector that never answers does not hold shutdown past its deadline,
// which is how Run bounds the final flush.
func TestTelemetryShutdownIsBoundedByItsContext(t *testing.T) {
	release := make(chan struct{})
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(collector.Close)
	t.Cleanup(func() { close(release) })
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	restoreGlobalTelemetry(t)

	shutdown, err := initTelemetry(context.Background(), TelemetryOptions{TracesEnabled: true})
	if err != nil {
		t.Fatalf("initTelemetry: %v", err)
	}
	serveTracedRequest(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = shutdown(ctx)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown took %s with a 200ms deadline", elapsed)
	}
	if err == nil {
		t.Fatal("shutdown reported success though the collector never answered")
	}
}
