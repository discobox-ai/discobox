package proxy

import (
	"crypto/x509"
	"testing"
)

// A client that asks for a fully qualified name (CONNECT host.:443) gets a
// leaf for the name without its trailing dot: a dNSName SAN never carries one
// (RFC 5280), and a strict verifier refuses a leaf that does.
func TestMITMCertificateForTrailingDotHostOmitsTheDot(t *testing.T) {
	prepared, err := PrepareCertificates(PrepareOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	h := newHTTPProxy(prepared.Bundle, nil, nil, nil, nil, nil, nil, testInstruments(t))

	cfg, err := h.mitmConnect.TLSConfig("Example.Test.:443", nil)
	if err != nil {
		t.Fatalf("TLSConfig() error = %v", err)
	}
	leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatalf("ParseCertificate() error = %v", err)
	}
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "example.test" {
		t.Fatalf("leaf DNSNames = %q, want [\"example.test\"]", leaf.DNSNames)
	}
	ca, err := x509.ParseCertificate(prepared.Bundle.MITMCA.Certificate[0])
	if err != nil {
		t.Fatalf("ParseCertificate(CA) error = %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "example.test.", Roots: roots}); err != nil {
		t.Fatalf("leaf does not verify for example.test.: %v", err)
	}
}

// The leaf names the host the client asked for, which it verifies the leaf
// against, not the address policy reads it as: a NAT64 address is not equal
// to the IPv4 address it embeds, and a client that takes 3221225985 for a
// name verifies a name. An IP SAN carries no zone (#2021).
func TestMITMCertificateNamesTheHostAsAsked(t *testing.T) {
	prepared, err := PrepareCertificates(PrepareOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	h := newHTTPProxy(prepared.Bundle, nil, nil, nil, nil, nil, nil, testInstruments(t))
	ca, err := x509.ParseCertificate(prepared.Bundle.MITMCA.Certificate[0])
	if err != nil {
		t.Fatalf("ParseCertificate(CA) error = %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for connect, verify := range map[string]string{
		"[64:ff9b::c000:201]:443": "64:ff9b::c000:201",
		"[::ffff:192.0.2.1]:443":  "192.0.2.1",
		"3221225985:443":          "3221225985",
		"[2001:db8::1%eth0]:443":  "2001:db8::1",
		"[fe80::1%eth0]:443":      "fe80::1",
	} {
		cfg, err := h.mitmConnect.TLSConfig(connect, nil)
		if err != nil {
			t.Errorf("TLSConfig(%s) error = %v", connect, err)
			continue
		}
		leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
		if err != nil {
			t.Fatalf("ParseCertificate() error = %v", err)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: verify, Roots: roots}); err != nil {
			t.Errorf("leaf for CONNECT %s does not verify for %s: %v", connect, verify, err)
		}
	}
}
