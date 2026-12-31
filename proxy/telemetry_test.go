package proxy

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
	"github.com/discobox-ai/x/gormdb"
)

// telemetryProxy is a proxy recording to dsn, not yet serving.
func telemetryProxy(t *testing.T, dsn string) (*Server, ClientMaterial) {
	t.Helper()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(t.TempDir(), "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(t.Context(), Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   dsn,
		Recording:     RecordingConfig{Enabled: true},
		// The test upstream is on this machine.
		AllowLoopbackDestinations: true,
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server, prepared.Clients["sandbox-1"]
}

// A retention sweep that fails is logged, with no tracer provider installed.
func TestAFailedAuditSweepIsLogged(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "audit.db")
	server, _ := telemetryProxy(t, dsn)
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	if err := pools.Write.Migrator().DropTable(&audit.HTTPExchange{}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.audit.Sweep(t.Context(), time.Now()); err == nil {
		t.Fatal("the sweep succeeded with its table gone")
	}

	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })
	server.sweepAudit(t.Context(), time.Hour)
	if !strings.Contains(logged.String(), "delete expired http audit rows") {
		t.Fatalf("logged %q, want the sweep's error", logged.String())
	}
}

// No attribute, event or status of an exported span carries a request's path or query.
func TestSpansLeaveOutARequestsPathAndQuery(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(context.Background())
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	server, material := telemetryProxy(t, filepath.Join(t.TempDir(), "audit.db"))
	go func() { _ = server.ListenAndServe() }()
	client := mtlsHTTPClient(t, waitForAddr(t, server).String(), material)

	const path, signature = "private-object", "signature-of-a-presigned-url"
	leaks := func(s string) bool { return strings.Contains(s, path) || strings.Contains(s, signature) }
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, upstream.URL+"/"+path+"?X-Amz-Signature="+signature, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want the upstream's 204", resp.StatusCode)
	}
	client.CloseIdleConnections()
	_ = server.Close()

	requests := 0
	for _, span := range spans.Ended() {
		if span.Name() == "proxy.http.request" {
			requests++
		}
		for _, attr := range span.Attributes() {
			if leaks(attr.Value.String()) {
				t.Errorf("%s attribute %s = %q", span.Name(), attr.Key, attr.Value.String())
			}
		}
		for _, event := range span.Events() {
			for _, attr := range event.Attributes {
				if leaks(attr.Value.String()) {
					t.Errorf("%s event %s has it in %s", span.Name(), event.Name, attr.Key)
				}
			}
		}
		if leaks(span.Status().Description) {
			t.Errorf("%s status = %q", span.Name(), span.Status().Description)
		}
	}
	if requests == 0 {
		t.Fatal("no proxy.http.request span ended")
	}
}

// testInstruments measures into the process's global providers, as a proxy
// given none does.
func testInstruments(t *testing.T) *instruments {
	t.Helper()
	measure, err := newInstruments(telemetryProviders(Config{}), nil)
	if err != nil {
		t.Fatal(err)
	}
	return measure
}

// The host of a request is left off its spans when it may hold a raw secret of
// the client's: in any letter case, and while the proxy does not hold the value
// to look for.
func TestSpansLeaveOutAHostThatMayHoldARawSecret(t *testing.T) {
	const value = "RawSecretValue0123456789"
	for _, tc := range []struct {
		name, host string
		down, want bool
	}{
		{"another host", "plain.example", false, true},
		{"the value", value + ".example", false, false},
		{"the value in lower case", strings.ToLower(value) + ".example", false, false},
		{"a value not fetched", value + ".example", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := routedRawResolver{stubResolver: stubResolver{raw: map[string]secrets.RawResult{"RAW-SENTINEL": {Value: value}}}, rawDown: tc.down}
			swapper := secrets.New(resolver, secrets.Config{ResolveRetry: time.Second, Raw: map[string][]string{"sandbox-1": {"RAW-SENTINEL"}}})
			if !tc.down {
				if errs := swapper.AwaitRaw(t.Context(), "sandbox-1"); len(errs) != 0 {
					t.Fatal(errs)
				}
			}
			measure, err := newInstruments(audit.Telemetry{TracerProvider: tracenoop.NewTracerProvider(), MeterProvider: metricnoop.NewMeterProvider()}, swapper)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(measure.serverAttrs(tc.host+":443", "sandbox-1")) > 0; got != tc.want {
				t.Errorf("the span names the host = %v, want %v", got, tc.want)
			}
		})
	}
}
