package proxy

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/elazarl/goproxy"
)

func leafBundle(t *testing.T) *CertificateBundle {
	t.Helper()
	bundle, err := LoadCertificateBundle(t.TempDir())
	if err != nil {
		t.Fatalf("LoadCertificateBundle() error = %v", err)
	}
	return bundle
}

func signedDER(t *testing.T, bundle *CertificateBundle, client, host string) []byte {
	t.Helper()
	cert, err := bundle.SignHost(client, host)
	if err != nil {
		t.Fatalf("SignHost(%q, %q) error = %v", client, host, err)
	}
	return cert.Certificate[0]
}

func TestSignHostReusesALeafForOneClientAndHost(t *testing.T) {
	bundle := leafBundle(t)
	first := signedDER(t, bundle, "sandbox-1", "api.example.com")
	if !bytes.Equal(first, signedDER(t, bundle, "sandbox-1", "api.example.com")) {
		t.Fatal("a second connection was signed a new leaf")
	}
	if bytes.Equal(first, signedDER(t, bundle, "sandbox-1", "other.example.com")) {
		t.Fatal("another host was served the same leaf")
	}
	if bytes.Equal(first, signedDER(t, bundle, "sandbox-2", "api.example.com")) {
		t.Fatal("another client was served the same leaf")
	}
}

// The CONNECT handler names the client in goproxy's UserData, which is where
// the MITM path reads whose leaf to serve.
func TestMITMLeafIsPerClient(t *testing.T) {
	bundle := leafBundle(t)
	h := newHTTPProxy(bundle, nil, nil, nil, nil, nil, nil, testInstruments(t))
	leaf := func(client string) []byte {
		cfg, err := h.mitmConnect.TLSConfig("api.example.com:443", &goproxy.ProxyCtx{
			UserData: &connectTunnel{client: clientIdentity{ID: client}},
		})
		if err != nil {
			t.Fatalf("TLSConfig() error = %v", err)
		}
		return cfg.Certificates[0].Certificate[0]
	}
	first := leaf("sandbox-1")
	if !bytes.Equal(first, signedDER(t, bundle, "sandbox-1", "api.example.com")) {
		t.Fatal("the client's leaf was not the one kept for it")
	}
	if bytes.Equal(first, leaf("sandbox-2")) {
		t.Fatal("another client was served the same leaf")
	}
}

func TestSignHostUsesAnECDSAP256Key(t *testing.T) {
	cert, err := leafBundle(t).SignHost("sandbox-1", "api.example.com")
	if err != nil {
		t.Fatalf("SignHost() error = %v", err)
	}
	key, ok := cert.PrivateKey.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		t.Fatalf("leaf key = %T, want ECDSA P-256", cert.PrivateKey)
	}
}

func TestSignHostReplacesACachedLeafOutsideItsValidity(t *testing.T) {
	bundle := leafBundle(t)
	key := leafKey{client: "sandbox-1", host: "api.example.com"}
	for name, validity := range map[string]struct{ notBefore, notAfter time.Duration }{
		"near expiry":   {-23 * time.Hour, leafRenewBefore - time.Minute},
		"not yet valid": {time.Minute, leafValidity},
	} {
		cert, err := bundle.signLeaf(key.host)
		if err != nil {
			t.Fatalf("signLeaf() error = %v", err)
		}
		cert.Leaf = &x509.Certificate{NotBefore: time.Now().Add(validity.notBefore), NotAfter: time.Now().Add(validity.notAfter)}
		bundle.leaves.Add(key, cert)
		if bytes.Equal(cert.Certificate[0], signedDER(t, bundle, key.client, key.host)) {
			t.Errorf("%s: the cached leaf was served again", name)
		}
	}
}

// The MITM path slices the host out of the CONNECT's request line, which a
// sandbox can pad. A kept slice would keep the whole line.
func TestSignHostKeepsACopyOfTheHost(t *testing.T) {
	bundle := leafBundle(t)
	line := "api.example.com:443" + strings.Repeat("x", 1<<20)
	host := line[:len("api.example.com")]
	signedDER(t, bundle, "sandbox-1", host)
	if unsafe.StringData(bundle.leaves.Keys()[0].host) == unsafe.StringData(host) {
		t.Fatal("the kept host is a slice of the request line")
	}
}

func TestSignHostBoundsWhatItKeeps(t *testing.T) {
	bundle := leafBundle(t)
	signedDER(t, bundle, "sandbox-1", strings.Repeat("a.", leafCacheMaxHost)+"example.com")
	if got := bundle.leaves.Len(); got != 0 {
		t.Fatalf("kept %d leaves for a host longer than a DNS name", got)
	}
	for i := range leafCacheSize + 10 {
		signedDER(t, bundle, "sandbox-1", strconv.Itoa(i)+".example.com")
	}
	if got := bundle.leaves.Len(); got != leafCacheSize {
		t.Fatalf("kept %d leaves, want %d", got, leafCacheSize)
	}
}
