package poolagent_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/pkg/telemetry/telemetrytest"
	"github.com/discobox-ai/discobox/pkg/wire"
	poolagent "github.com/discobox-ai/discobox/pool-agent"
	"github.com/discobox-ai/discobox/pool-agent/pooltelemetry"
	poolagentserver "github.com/discobox-ai/discobox/pool-agent/server"
)

// The agent serving its API as its unit does, with the pool's telemetry
// settings read from the server: what it exports for one call that succeeds
// and one that fails, and that the failure's own text is not in it.
func TestServeExportsWhatThePoolTurnedOn(t *testing.T) {
	for _, tc := range []struct {
		name            string
		traces, metrics bool
	}{{"disabled", false, false}, {"traces", true, false}, {"metrics", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			collector := telemetrytest.NewCollector(t)
			outbound := telemetrytest.NewOutbound(t, map[string]string{"collector.example:4318": collector.Listener.Addr().String()})
			agent := serveWithTelemetry(t, outbound.URL, telemetry.Settings{
				Endpoint: "http://collector.example:4318", Traces: tc.traces, Metrics: tc.metrics, SamplingRatio: 1,
			})
			agent.callTwice(t)
			agent.stop()

			spans := collector.Spans()
			if (len(spans) == 2) != tc.traces {
				t.Errorf("exported spans = %v, want one for each call: %v", collector.SpanNames(), tc.traces)
			}
			for _, span := range spans {
				if span.GetStatus().GetMessage() != "" || len(span.GetEvents()) != 0 {
					t.Errorf("span %s holds the error's text: %v", span.GetName(), span)
				}
			}
			for name, want := range map[string]int64{"ogen.server.request_count": 2, "ogen.server.errors_count": 1, "ogen.server.duration": 2} {
				if !tc.metrics {
					want = 0
				}
				if total, _ := collector.Count(name); total != want {
					t.Errorf("%s = %d, want %d (got %v)", name, total, want, collector.MetricNames())
				}
			}
			if !tc.traces && !tc.metrics && slices.Contains(outbound.Asked(), "collector.example:4318") {
				t.Error("with telemetry off the collector was reached")
			}
			for _, resource := range collector.Resources() {
				if resource["service.name"] != telemetry.ServicePoolAgent || resource["discobox.pool.id"] != "pool-1" {
					t.Errorf("resource = %v", resource)
				}
			}
			for _, text := range []string{"s3cr3t", "invalid", "decode", "/api/project/project-1"} {
				if collector.Contains(text) {
					t.Errorf("an export holds %q", text)
				}
			}
		})
	}
}

// A collector that never answers holds up neither the API nor, past the time
// the last export is given, the agent's stop.
func TestAnUnavailableCollectorDoesNotHoldTheAgent(t *testing.T) {
	collector := telemetrytest.NewCollector(t)
	hold := make(chan struct{})
	defer close(hold)
	collector.Answer(func(http.ResponseWriter) { <-hold })
	outbound := telemetrytest.NewOutbound(t, map[string]string{"collector.example:4318": collector.Listener.Addr().String()})
	agent := serveWithTelemetry(t, outbound.URL, telemetry.Settings{
		Endpoint: "http://collector.example:4318", Traces: true, Metrics: true, SamplingRatio: 1,
	})
	start := time.Now()
	agent.callTwice(t)
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("two calls took %s", took)
	}
	start = time.Now()
	agent.stop()
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("the agent took %s to stop", took)
	}
}

type telemetryAgent struct {
	stop      func()
	baseURL   string
	client    *http.Client
	signToken func(projectID, poolID, sandboxID string, scopes ...string) string
}

// callTwice lists the pool's sandboxes, and then sends a create the API cannot
// read.
func (a telemetryAgent) callTwice(t *testing.T) {
	t.Helper()
	token := a.signToken("project-1", "pool-1", "", poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	for _, call := range []struct {
		method, body string
		status       int
	}{{http.MethodGet, "", http.StatusOK}, {http.MethodPost, `{"sandboxId": s3cr3t`, http.StatusBadRequest}} {
		req, err := http.NewRequestWithContext(t.Context(), call.method, a.baseURL+"/api/project/project-1/pool/pool-1/sandboxes", strings.NewReader(call.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := a.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != call.status {
			t.Fatalf("%s answered %d, want %d", call.method, resp.StatusCode, call.status)
		}
	}
}

// serveWithTelemetry runs Serve with telemetry started as RunAgent starts it,
// and returns once the settings are in use and the API answers.
func serveWithTelemetry(t *testing.T, outbound string, settings telemetry.Settings) telemetryAgent {
	t.Helper()
	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pool-agent/pool-1/telemetry" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer v4.public.") {
			t.Errorf("the server was asked for %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetry.PoolSettings{Telemetry: &settings})
	}))
	t.Cleanup(controlPlane.Close)
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	route, err := json.Marshal(pooloutbound.Resolved{HTTP: outbound, HTTPS: outbound})
	if err != nil {
		t.Fatal(err)
	}
	outboundFile := filepath.Join(t.TempDir(), "runtime.json")
	if err := os.WriteFile(outboundFile, route, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	applied := make(chan struct{}, 1)
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "telemetry settings applied") || strings.Contains(string(p), "telemetry is off") {
			select {
			case applied <- struct{}{}:
			default:
			}
		}
		return len(p), nil
	}), nil))
	client := poolagent.NewHTTPClient(controlPlane.URL)
	measure, err := pooltelemetry.Start(ctx, pooltelemetry.Config{
		Service: telemetry.ServicePoolAgent, PoolID: "pool-1", OutboundFile: outboundFile, Logger: logger,
		Fetch: func(ctx context.Context) (telemetry.PoolSettings, error) {
			return client.TelemetrySettings(ctx, "project-1", "pool-1", privateKey)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-applied:
	case <-time.After(10 * time.Second):
		t.Fatal("the settings were not applied")
	}

	controlPlaneKey, signToken := workerAgentTestSigner(t)
	// Short of the socket path limit, which t.TempDir can pass.
	dir, err := os.MkdirTemp("", "pool-agent-telemetry")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listenURL := wire.UnixURL(filepath.Join(dir, "agent.sock"))
	listener, err := wire.Listen(listenURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	front, err := poolagentserver.NewFront(slog.New(slog.DiscardHandler), listener, poolagentserver.Identity{ProjectID: "project-1", PoolID: "pool-1"}, controlPlaneKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	front.Start()
	served := make(chan error, 1)
	go func() {
		served <- poolagent.Serve(ctx, slog.New(slog.DiscardHandler), layout.ContainerAt(t.TempDir()), poolagent.Bootstrap{
			ControlPlaneURL: controlPlane.URL, ProjectID: "project-1", PoolID: "pool-1",
			ControlPlaneKey: controlPlaneKey, AgentListenURL: listenURL,
		}, &poolagent.Identity{PrivateKey: privateKey}, poolagent.NewMemorySandboxRuntime(), nil, nil, front, nil, poolagent.Lifecycle{}, measure)
	}()
	agent := telemetryAgent{signToken: signToken}
	agent.stop = func() {
		cancel()
		<-served
		pooltelemetry.Stop(ctx, logger, measure)
	}
	if agent.baseURL, agent.client, err = wire.HTTPClient(listenURL, 0); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, agent.baseURL+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := agent.client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return agent
			}
		}
		select {
		case err := <-served:
			t.Fatalf("Serve() returned before serving: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("Serve() never answered /healthz: %v", err)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
