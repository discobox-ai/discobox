package proxyagent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/pkg/telemetry/telemetrytest"
	poolbundle "github.com/discobox-ai/discobox/pool-agent/bundle"
	"github.com/discobox-ai/discobox/pool-agent/poolunits"
	"github.com/discobox-ai/discobox/proxy"
)

// envProxyProcess has this test binary run the proxy unit under the root it
// names, rather than its tests.
const envProxyProcess = "DISCOBOX_TEST_PROXY_PROCESS_ROOT"

func TestMain(m *testing.M) {
	root := os.Getenv(envProxyProcess)
	if root == "" {
		os.Exit(m.Run())
	}
	// systemd names the process it passes sockets to.
	_ = os.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	err := RunProxy(ctx, layout.ContainerAt(root), slog.New(slog.NewTextHandler(os.Stderr, nil)))
	stop()
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("the proxy failed", "error", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// The proxy unit as systemd starts it, with the pool's telemetry settings read
// from the server: what it exports for one request, through the pool's outbound
// proxy, and that none of the request's own text is in it.
func TestTheProxyUnitExportsWhatThePoolTurnedOn(t *testing.T) {
	for _, tc := range []struct {
		name            string
		traces, metrics bool
	}{{"disabled", false, false}, {"traces", true, false}, {"metrics", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const secret = "s3cr3t"
			collector := telemetrytest.NewTLSCollector(t)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Answer", secret)
				_, _ = w.Write([]byte(secret))
			}))
			defer origin.Close()
			outbound := telemetrytest.NewOutbound(t, map[string]string{
				"example.com:4318":  collector.Listener.Addr().String(),
				"origin.example:80": origin.Listener.Addr().String(),
			})
			settings := telemetry.PoolSettings{Telemetry: &telemetry.Settings{
				Endpoint: "https://example.com:4318/otlp", Headers: map[string]string{"Authorization": "Bearer pool-1"},
				Traces: tc.traces, Metrics: tc.metrics, SamplingRatio: 1,
			}}
			unit := startProxyUnit(t, settings, pooloutbound.Resolved{
				HTTP: outbound.URL, HTTPS: outbound.URL,
				CAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: collector.Certificate().Raw})),
			})

			// A blob's path, which the proxy looks up in its cache.
			address := "http://origin.example/v2/" + secret + "/blobs/sha256:" + strings.Repeat("a", 64) + "?token=" + secret
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, strings.NewReader(secret))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Asked", secret)
			resp, err := unit.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("the request answered %d", resp.StatusCode)
			}
			unit.stop(t)

			names := collector.SpanNames()
			for _, want := range []string{"proxy.http.request", "proxy.cache.lookup", "proxy.audit.enqueue"} {
				if slices.Contains(names, want) != tc.traces {
					t.Errorf("span %s exported = %v, want %v (got %v)", want, !tc.traces, tc.traces, names)
				}
			}
			traceOf := map[string]string{}
			for _, span := range collector.Spans() {
				if traceOf[span.GetName()] == "" {
					traceOf[span.GetName()] = string(span.GetTraceId())
				}
			}
			if traceOf["proxy.cache.lookup"] != traceOf["proxy.http.request"] || traceOf["proxy.audit.enqueue"] != traceOf["proxy.http.request"] {
				t.Error("the cache and audit work is not in the request's trace")
			}
			for _, want := range []string{"proxy.request.duration", "proxy.cache.lookups"} {
				if total, _ := collector.Count(want); (total == 1) != tc.metrics {
					t.Errorf("%s = %d, want it exported %v", want, total, tc.metrics)
				}
			}
			for _, want := range []string{"proxy.audit.queue.depth", "proxy.audit.dropped"} {
				if got := collector.MetricNames(); slices.Contains(got, want) != tc.metrics {
					t.Errorf("%s exported = %v, want %v (got %v)", want, !tc.metrics, tc.metrics, got)
				}
			}
			if !tc.traces && !tc.metrics && slices.Contains(outbound.Asked(), "example.com:4318") {
				t.Error("with telemetry off the collector was reached")
			}
			for _, resource := range collector.Resources() {
				if resource["service.name"] != telemetry.ServicePoolProxy || resource["discobox.pool.id"] != "pool-1" || resource["service.version"] != "v1.2.3" {
					t.Errorf("resource = %v", resource)
				}
			}
			for _, value := range collector.Header("Authorization") {
				if value != "Bearer pool-1" {
					t.Errorf("the collector was sent %q", value)
				}
			}
			for _, text := range []string{secret, "aaaaaaaa", "/v2/", "/blobs/"} {
				if collector.Contains(text) {
					t.Errorf("an export holds %q of the request", text)
				}
			}
			if strings.Contains(unit.log(), "Bearer pool-1") {
				t.Error("the unit's log holds the collector's credential")
			}
		})
	}
}

type proxyUnit struct {
	client  *http.Client
	command *exec.Cmd
	logFile string
}

func (u *proxyUnit) log() string {
	data, _ := os.ReadFile(u.logFile)
	return string(data)
}

func (u *proxyUnit) stop(t *testing.T) {
	t.Helper()
	u.client.CloseIdleConnections()
	if err := u.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := u.command.Wait(); err != nil {
		t.Fatalf("the unit ended with %v; log:\n%s", err, u.log())
	}
}

// startProxyUnit runs RunProxy in a process of its own, on sockets passed as
// systemd passes them, and returns once it has applied settings.
func startProxyUnit(t *testing.T, settings telemetry.PoolSettings, outbound pooloutbound.Resolved) *proxyUnit {
	t.Helper()
	dir := t.TempDir()
	root := layout.ContainerAt(dir)
	prepared, err := proxy.PrepareCertificates(proxy.PrepareOptions{
		Dir: root.ProxyCerts("project-1", "pool-1"), ProxyURL: PoolProxyURL,
		ServerHosts: []string{ServerName, "127.0.0.1", "localhost"}, ClientIDs: []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/pool-agent/pool-1/telemetry" {
			_, _ = w.Write([]byte("{}"))
			return
		}
		if r.Header.Get("Authorization") != "Bearer pool-token" {
			t.Errorf("the settings were asked for with %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(settings)
	}))
	t.Cleanup(controlPlane.Close)
	if err := WriteResolveContext(root, "project-1", "pool-1", controlPlane.URL, "pool-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareControlKey(root, "project-1", "pool-1"); err != nil {
		t.Fatal(err)
	}
	route, err := json.Marshal(outbound)
	if err != nil {
		t.Fatal(err)
	}
	routeFile := root.System(pooloutbound.RuntimeFile)
	if err := os.MkdirAll(filepath.Dir(routeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(routeFile, route, 0o600); err != nil {
		t.Fatal(err)
	}

	versionFile := root.System(poolbundle.VersionFile)
	if err := os.MkdirAll(filepath.Dir(versionFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(versionFile, []byte("v1.2.3"), 0o600); err != nil {
		t.Fatal(err)
	}

	names := []string{poolunits.ProxySocket, poolunits.CredentialsSocket, poolunits.DNSSocket, poolunits.ProxyControlSocket}
	var address string
	var files []*os.File
	for _, name := range names {
		var config net.ListenConfig
		listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		file, err := listener.(*net.TCPListener).File()
		if err != nil {
			t.Fatal(err)
		}
		if name == poolunits.ProxySocket {
			address = listener.Addr().String()
		}
		_ = listener.Close()
		files = append(files, file)
	}
	unit := &proxyUnit{logFile: filepath.Join(dir, "unit.log")}
	log, err := os.Create(unit.logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	unit.command = exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // This test binary.
	unit.command.Env = []string{
		envProxyProcess + "=" + dir, envProjectID + "=project-1", envPoolID + "=pool-1", "HOME=" + dir, "TMPDIR=" + dir,
		"LISTEN_FDS=" + strconv.Itoa(len(names)), "LISTEN_FDNAMES=" + strings.Join(names, ":"),
		// None of these reach the unit's telemetry.
		"OTEL_EXPORTER_OTLP_ENDPOINT=" + controlPlane.URL, "OTEL_SDK_DISABLED=true", "OTEL_TRACES_SAMPLER=always_off",
	}
	unit.command.ExtraFiles, unit.command.Stdout, unit.command.Stderr = files, log, log
	if err := unit.command.Start(); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		_ = file.Close()
	}
	material := prepared.Clients["sandbox-1"]
	unit.client = unitClient(t, address, material)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if log := unit.log(); strings.Contains(log, "pool proxy serving") && strings.Contains(log, "telemetry ") {
			return unit
		}
		if time.Now().After(deadline) {
			t.Fatalf("the unit did not start; log:\n%s", unit.log())
		}
	}
}

func unitClient(t *testing.T, address string, material proxy.ClientMaterial) *http.Client {
	t.Helper()
	certificate, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(material.MTLSCAPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	via := &url.URL{Scheme: "https", Host: address}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(via),
		TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{certificate}, RootCAs: roots, MinVersion: tls.VersionTLS12},
	}}
}
