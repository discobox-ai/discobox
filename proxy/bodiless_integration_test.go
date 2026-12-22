package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/proxy/internal/secrets"
)

// forwardingGateResolver answers the gate host by sending the request on to
// upstream, as the pool's gate does.
type forwardingGateResolver struct {
	gateResolver
	upstream string
}

func (r *forwardingGateResolver) Gate(ctx context.Context, req secrets.GateRequest) (secrets.GateAdmission, error) {
	out, err := http.NewRequestWithContext(ctx, req.Request.Method, r.upstream+req.Request.URL.Path, req.Request.Body)
	if err != nil {
		return secrets.GateAdmission{}, err
	}
	out.ContentLength = req.Request.ContentLength
	//nolint:bodyclose // Handed to the proxy, which writes it to the sandbox and closes it.
	resp, err := http.DefaultClient.Do(out)
	return secrets.GateAdmission{Response: resp}, err
}

// A request with no body to a host the proxy answers itself, the gate host or
// a pool host, is forwarded with no body. Over HTTP/2 it was forwarded as a
// chunked body, which the control plane refused for having no media type
// (#2763).
func TestHTTPProxyForwardsABodilessRequestToItsOwnHostsWithoutABody(t *testing.T) {
	for _, proto := range []struct {
		name string
		h2   bool
	}{{"h1", false}, {"h2", true}} {
		for _, host := range []string{testGateHost, testOriginsHost} {
			t.Run(proto.name+"/"+host, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				type framing struct {
					length   int64
					encoding []string
				}
				got := make(chan framing, 1)
				upstream := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
					got <- framing{r.ContentLength, r.TransferEncoding}
					w.WriteHeader(http.StatusNoContent)
				}))
				defer upstream.Close()

				dir := t.TempDir()
				prepared, err := PrepareCertificates(PrepareOptions{
					Dir:         filepath.Join(dir, "certs"),
					ProxyURL:    "https://127.0.0.1:0",
					ServerHosts: []string{"127.0.0.1", "localhost"},
					ClientIDs:   []string{"sandbox-1"},
				})
				if err != nil {
					t.Fatalf("PrepareCertificates() error = %v", err)
				}
				server, err := NewServer(ctx, Config{
					ListenAddress: "127.0.0.1:0",
					CertDir:       prepared.Bundle.Dir,
					DatabaseDSN:   filepath.Join(dir, "audit.db"),
					Secrets:       SecretsConfig{GateHost: testGateHost},
					PoolHosts:     []PoolHostConfig{{Host: testOriginsHost, Upstream: upstream.URL}},
				}, prepared.Bundle, &forwardingGateResolver{upstream: upstream.URL})
				if err != nil {
					t.Fatalf("NewServer() error = %v", err)
				}
				go func() { _ = server.ListenAndServe() }()
				t.Cleanup(func() { _ = server.Close() })
				client := gateClient(t, waitForAddr(t, server).String(), prepared.Clients["sandbox-1"])
				if proto.h2 {
					transport := client.Transport.(*http.Transport)
					transport.ForceAttemptHTTP2 = true
					transport.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
				}

				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/requests/sreq_1/deny", nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("client.Do() error = %v", err)
				}
				defer resp.Body.Close()
				if proto.h2 != (resp.ProtoMajor == 2) {
					t.Fatalf("response proto = %s, want h2 = %v", resp.Proto, proto.h2)
				}
				if resp.StatusCode != http.StatusNoContent {
					body, _ := io.ReadAll(resp.Body)
					t.Fatalf("status = %d %q, want the upstream's 204", resp.StatusCode, body)
				}
				if f := <-got; f.length != 0 || len(f.encoding) != 0 {
					t.Fatalf("upstream got Content-Length %d, Transfer-Encoding %q; want a request with no body", f.length, f.encoding)
				}
			})
		}
	}
}
