package credentials

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/wire"
	"github.com/discobox-ai/discobox/proxy/bridge"
	"github.com/discobox-ai/discobox/sandbox-agent/approvalwait"
)

const poolServerName = "discobox-pool-proxy"

// issue writes a certificate and key signed by parent (self-signed when parent
// is nil) and returns the certificate.
func issue(t *testing.T, dir, name string, template *x509.Certificate, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if parent == nil {
		parent, parentKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// A sandbox in a host-VM pool reaches the pool's credentials endpoint through a
// socket rather than a network (ADR 0144 §4). The relay must dial the unix URL
// bridge.json names and still present the sandbox's client certificate, since
// that certificate is the only identity the pool serves the request for.
func TestRelayDialsUnixURLWithMTLS(t *testing.T) {
	// Short on purpose: a socket path has a length limit t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	notAfter := time.Now().Add(time.Hour)
	ca, caKey := issue(t, dir, "mtls-ca", &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "pool mTLS CA"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}, nil, nil)
	issue(t, dir, "server", &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: poolServerName},
		DNSNames:     []string{poolServerName},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, ca, caKey)
	issue(t, dir, "client", &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "sandbox-1"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, ca, caKey)

	serverCert, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		t.Fatal(err)
	}
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(ca)
	socket := filepath.Join(dir, "pool.sock")
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	// The pool answers for whoever the client certificate names, so the
	// credential it lists here is the identity it saw.
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+agentcreds.PathCredentials, func(w http.ResponseWriter, r *http.Request) {
		seen := agentcreds.Credential{Name: r.TLS.PeerCertificates[0].Subject.CommonName, EnvVar: "SEEN_AS"}
		if r.URL.Query().Get("routes") == "true" {
			seen.RouteLists = []agentcreds.RouteList{{Source: agentcreds.RouteSourceSecret, Routes: []string{"api.github.com"}}}
		}
		_ = json.NewEncoder(w).Encode(agentcreds.ListResponse{Credentials: []agentcreds.Credential{seen}})
	})
	mux.HandleFunc("GET "+sandboxconfig.RawSecretsRoute, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(sandboxconfig.RawSecretsResponse{Secrets: []sandboxconfig.RawSecret{{
			Name:     "API_KEY",
			Delivery: sandboxconfig.RawDeliveryFile,
			Value:    "raw-for-" + r.TLS.PeerCertificates[0].Subject.CommonName,
		}}})
	})
	// A request is pending until its second read, and a trust stays pending.
	var requestReads atomic.Int32
	mux.HandleFunc("GET "+agentcreds.PathRequests+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		status := agentcreds.StatusPending
		if requestReads.Add(1) > 1 {
			status = agentcreds.StatusDenied
		}
		_ = json.NewEncoder(w).Encode(agentcreds.RequestStatus{RequestID: r.PathValue("id"), Status: status})
	})
	mux.HandleFunc("GET "+agentcreds.PathTrustRequests+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(agentcreds.TrustRequestStatus{RequestID: r.PathValue("id"), Status: agentcreds.StatusPending})
	})
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{serverCert},
			ClientCAs:    clientCAs,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			MinVersion:   tls.VersionTLS12,
		},
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })

	config, err := json.Marshal(bridge.File{
		CredentialsURL: wire.UnixURL(socket),
		ServerName:     poolServerName,
		MTLSCAPath:     filepath.Join(dir, "mtls-ca.crt"),
		ClientCertPath: filepath.Join(dir, "client.crt"),
		ClientKeyPath:  filepath.Join(dir, "client.key"),
	})
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "bridge.json")
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		t.Fatal(err)
	}

	waits := &approvalwait.Tracker{}
	relay, err := New(configPath, Box{}, waits)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	credentials, err := relay.List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(credentials) != 1 || credentials[0].Name != "sandbox-1" || credentials[0].RouteLists != nil {
		t.Fatalf("pool saw %+v, want one credential naming sandbox-1 and no routes", credentials)
	}
	credentials, err = relay.List(context.Background(), agentcreds.ListQuery{Routes: true})
	if err != nil || len(credentials) != 1 || len(credentials[0].RouteLists) != 1 {
		t.Fatalf("list with routes = %+v (%v), want the pool asked for them", credentials, err)
	}
	raw, err := relay.RawSecrets(context.Background())
	if err != nil {
		t.Fatalf("RawSecrets: %v", err)
	}
	if len(raw.Secrets) != 1 || raw.Secrets[0].Value != "raw-for-sandbox-1" {
		t.Fatalf("raw secrets = %+v, want the value the pool gave sandbox-1", raw.Secrets)
	}
	// The loopback endpoint every process in the sandbox reaches serves the
	// protocol alone: the raw values are the agent's own call.
	recorder := httptest.NewRecorder()
	agentcreds.NewHandler(relay).ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, sandboxconfig.RawSecretsRoute, nil))
	if recorder.Code == http.StatusOK || strings.Contains(recorder.Body.String(), "raw-for-") {
		t.Fatalf("loopback endpoint answered the raw secrets route: %d %s", recorder.Code, recorder.Body.String())
	}

	// A pending answer it relays is a wait in flight, and a settled one ends
	// it (ADR 26-12-02-054 §1).
	if _, err := relay.RequestStatus(t.Context(), "sr_1"); err != nil {
		t.Fatalf("RequestStatus: %v", err)
	}
	if _, err := relay.TrustRequestStatus(t.Context(), "tr_1"); err != nil {
		t.Fatalf("TrustRequestStatus: %v", err)
	}
	want := []approvalwait.Wait{{Kind: approvalwait.KindRequest, ID: "sr_1"}, {Kind: approvalwait.KindTrust, ID: "tr_1"}}
	if got := waits.InFlight(time.Now()); !slices.Equal(got, want) {
		t.Fatalf("waits in flight = %+v, want %+v", got, want)
	}
	if _, err := relay.RequestStatus(t.Context(), "sr_1"); err != nil {
		t.Fatalf("RequestStatus: %v", err)
	}
	want = want[1:]
	if got := waits.InFlight(time.Now()); !slices.Equal(got, want) {
		t.Fatalf("waits in flight after the answer = %+v, want %+v", got, want)
	}

	// The pool renews the sandbox's certificate while it runs, delivering new
	// material over the old (ADR 26-10-08-127 §5): the next call presents it.
	issue(t, dir, "client", &x509.Certificate{
		SerialNumber: big.NewInt(4),
		Subject:      pkix.Name{CommonName: "sandbox-1-renewed"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, ca, caKey)
	credentials, err = relay.List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("List after renewal: %v", err)
	}
	if len(credentials) != 1 || credentials[0].Name != "sandbox-1-renewed" {
		t.Fatalf("pool saw %+v after renewal, want the renewed certificate", credentials)
	}
}
