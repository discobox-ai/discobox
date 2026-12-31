package proxy

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/telemetry/telemetrytest"
	"github.com/discobox-ai/discobox/proxy/egress"
)

func exportTo(t *testing.T, route ExportRoute, address string) (int, error) {
	t.Helper()
	client, err := NewExportClient(route)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address, strings.NewReader("export"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer collector")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// An export reaches no address the pool's sandboxes may not, whether it is
// written as an address or a name.
func TestExportClientHoldsACollectorToTheSandboxesDestinations(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer collector.Close()
	named := strings.Replace(collector.URL, "127.0.0.1", "localhost", 1)
	direct := &pooloutbound.Resolved{}
	for name, test := range map[string]struct {
		route   ExportRoute
		address string
		refused bool
	}{
		"loopback":            {ExportRoute{Outbound: direct}, collector.URL, true},
		"loopback by name":    {ExportRoute{Outbound: direct}, named, true},
		"metadata":            {ExportRoute{Outbound: direct}, "http://169.254.169.254/v1/traces", true},
		"private when public": {ExportRoute{Outbound: direct, Destinations: egress.Destinations{PublicOnly: true}, AllowLoopbackDestinations: true}, collector.URL, true},
		"allowed":             {ExportRoute{Outbound: direct, Destinations: egress.Destinations{PublicOnly: true, Allowed: []string{collector.Listener.Addr().String()}}, AllowLoopbackDestinations: true}, collector.URL, false},
	} {
		t.Run(name, func(t *testing.T) {
			status, err := exportTo(t, test.route, test.address)
			if test.refused != (err != nil) {
				t.Fatalf("status = %d, error = %v; want refused %v", status, err, test.refused)
			}
		})
	}
}

// Behind an outbound proxy the export goes through it, trusts the CA the pool
// was given for it, and is held to the same destinations.
func TestExportClientUsesThePoolsOutboundProxyAndCA(t *testing.T) {
	collector := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer collector" || r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("the collector was sent %v", r.Header)
		}
	}))
	defer collector.Close()
	outbound := telemetrytest.NewOutbound(t, map[string]string{"example.com:4318": collector.Listener.Addr().String()})
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: collector.Certificate().Raw}))
	const address = "https://example.com:4318/v1/traces"

	if status, err := exportTo(t, ExportRoute{Outbound: &pooloutbound.Resolved{HTTPS: outbound.URL, CAPEM: ca}}, address); err != nil || status != http.StatusOK {
		t.Fatalf("status = %d, error = %v", status, err)
	}
	if asked := outbound.Asked(); len(asked) != 1 || asked[0] != "example.com:4318" {
		t.Fatalf("the outbound proxy was asked for %v", asked)
	}
	if _, err := exportTo(t, ExportRoute{Outbound: &pooloutbound.Resolved{HTTPS: outbound.URL}}, address); err == nil {
		t.Fatal("a collector whose CA the pool was not given was trusted")
	}
	if _, err := exportTo(t, ExportRoute{
		Outbound:     &pooloutbound.Resolved{HTTPS: outbound.URL, CAPEM: ca},
		Destinations: egress.Destinations{PublicOnly: true},
	}, "https://10.0.0.1:4318/v1/traces"); err == nil {
		t.Fatal("the outbound proxy was asked for a private address on a pool held to public ones")
	}
	if _, err := NewExportClient(ExportRoute{Outbound: &pooloutbound.Resolved{CAPEM: "not a certificate"}}); err == nil {
		t.Fatal("CA certificates that do not parse were taken")
	}
}

func TestExportClientFollowsNoRedirectAndKeepsTheProxysPassword(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://elsewhere.example/", http.StatusTemporaryRedirect)
	}))
	defer collector.Close()
	outbound := telemetrytest.NewOutbound(t, map[string]string{"collector.example:80": collector.Listener.Addr().String()})
	status, err := exportTo(t, ExportRoute{Outbound: &pooloutbound.Resolved{HTTP: outbound.URL}}, "http://collector.example/v1/traces")
	if err != nil || status != http.StatusTemporaryRedirect || len(outbound.Asked()) != 1 {
		t.Fatalf("status = %d, error = %v, asked for %v; want the redirect itself", status, err, outbound.Asked())
	}

	withPassword, err := url.Parse(outbound.URL)
	if err != nil {
		t.Fatal(err)
	}
	withPassword.User = url.UserPassword("user", "s3cr3t")
	outbound.Close()
	_, err = exportTo(t, ExportRoute{Outbound: &pooloutbound.Resolved{HTTP: withPassword.String()}}, "http://collector.example/v1/traces")
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("error = %v, want one without the proxy's password", err)
	}
}
