package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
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
	prev := otel.GetMeterProvider()
	t.Cleanup(func() { otel.SetMeterProvider(prev) })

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
