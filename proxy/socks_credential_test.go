package proxy

import (
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"
)

// A client's SOCKS credential is its own, the same each time the bundle is
// loaded (the pool agent issues it, the proxy checks it), sendable as an RFC
// 1929 password, and taken for no other client.
func TestSOCKSCredentialIsEachClientsOwn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs")
	certs, err := PrepareCertificates(PrepareOptions{Dir: dir, ProxyURL: "https://127.0.0.1:0", ServerHosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	one, err := SOCKSCredential(certs.Bundle, "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	two, err := SOCKSCredential(certs.Bundle, "sandbox-2")
	if err != nil {
		t.Fatal(err)
	}
	if one == two || !sandboxconfig.ValidSOCKSCredential(one) {
		t.Fatalf("credentials %q and %q", one, two)
	}
	loaded, err := LoadCertificateBundle(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, err := SOCKSCredential(loaded, "sandbox-1")
	if err != nil || again != one {
		t.Fatalf("reloaded credential = %q, %v, want %q", again, err, one)
	}
	key := loaded.SOCKSCredentialKey
	if !validSOCKSCredential(key, "sandbox-1", one) || validSOCKSCredential(key, "sandbox-1", two) ||
		validSOCKSCredential(key, "", one) || validSOCKSCredential(nil, "sandbox-1", one) {
		t.Fatal("a credential was taken for a client it is not")
	}
	if _, err := SOCKSCredential(certs.Bundle, ""); err == nil {
		t.Fatal("a credential for no client")
	}
}

// A connect is proven only for the client whose credential it presented, by
// username/password: a key is spent for the client the connect is served as,
// so the proof is checked against that very client, never taken from the
// method negotiated alone.
func TestSOCKSProofNamesTheClientTheKeyIsSpentFor(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	s := &socksProxy{credentialKey: key}
	credential := socksCredential(key, "sandbox-1")
	presented := func(method uint8, password string) *socks5.Request {
		return &socks5.Request{AuthContext: &socks5.AuthContext{Method: method, Payload: map[string]string{"username": sandboxconfig.SOCKSCredentialUser, "password": password}}}
	}
	if !s.proven(presented(statute.MethodUserPassAuth, credential), "sandbox-1") {
		t.Fatal("the client's own credential did not prove its connect")
	}
	for name, proof := range map[string]struct {
		req    *socks5.Request
		client string
	}{
		"another client's":     {presented(statute.MethodUserPassAuth, credential), "sandbox-2"},
		"no client":            {presented(statute.MethodUserPassAuth, credential), ""},
		"not by user/password": {presented(statute.MethodNoAuth, credential), "sandbox-1"},
		"no auth context":      {&socks5.Request{}, "sandbox-1"},
	} {
		if s.proven(proof.req, proof.client) {
			t.Fatalf("%s connect was proven", name)
		}
	}
}
