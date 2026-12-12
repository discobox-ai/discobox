package proxy

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// A client's SSH certificate names it alone, is a user certificate of the
// bundle's SSH CA for the key issued beside it, and is kept until it nears
// its expiry or stops matching the CA, then issued again.
func TestEnsureSSHClientCertificate(t *testing.T) {
	certs, err := PrepareCertificates(PrepareOptions{Dir: filepath.Join(t.TempDir(), "certs"), ProxyURL: "https://127.0.0.1:0", ServerHosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	bundle := certs.Bundle
	first, err := EnsureSSHClientCertificate(bundle, "sandbox-1", time.Hour, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := sshCertificateSigner(first)
	if err != nil {
		t.Fatal(err)
	}
	cert := signer.PublicKey().(*ssh.Certificate)
	checker := ssh.CertChecker{}
	if cert.CertType != ssh.UserCert || len(cert.ValidPrincipals) != 1 || checker.CheckCert("sandbox-1", cert) != nil ||
		string(cert.SignatureKey.Marshal()) != string(bundle.SSHCA.PublicKey().Marshal()) {
		t.Fatalf("certificate = %+v, want a user certificate of the CA for sandbox-1 alone", cert)
	}
	again, err := EnsureSSHClientCertificate(bundle, "sandbox-1", time.Hour, 10*time.Minute)
	if err != nil || again != first {
		t.Fatalf("a usable certificate was issued again: %v", err)
	}
	if renewed, err := EnsureSSHClientCertificate(bundle, "sandbox-1", time.Hour, 2*time.Hour); err != nil || renewed.Key == first.Key || renewed.Certificate == first.Certificate {
		t.Fatalf("a certificate within its renewal window was kept: %v", err)
	}
	other, err := EnsureSSHClientCertificate(bundle, "sandbox-2", time.Hour, 0)
	if err != nil || other.Key == first.Key {
		t.Fatalf("another client shares the key: %v", err)
	}
	// Under another CA, what the old one signed is issued again.
	moved := *bundle
	moved.SSHCA = newSSHTestSigner(t)
	reissued, err := EnsureSSHClientCertificate(&moved, "sandbox-2", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	signer, err = sshCertificateSigner(reissued)
	if err != nil {
		t.Fatal(err)
	}
	if string(signer.PublicKey().(*ssh.Certificate).SignatureKey.Marshal()) != string(moved.SSHCA.PublicKey().Marshal()) {
		t.Fatal("a certificate of the old CA was kept")
	}
}
