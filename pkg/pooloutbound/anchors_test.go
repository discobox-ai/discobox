package pooloutbound

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"strings"
	"testing"
	"time"
)

func testCAPEM(t *testing.T, name string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestAnchorsIgnoresTextOutsidePEMBlocks(t *testing.T) {
	a, b := testCAPEM(t, "a"), testCAPEM(t, "b")
	want, err := Anchors(a + b)
	if err != nil {
		t.Fatal(err)
	}
	bundles := map[string]string{
		"comment before":  "# system bundle\n" + a + b,
		"comment between": a + "# boxd-egress-ca BEGIN\n" + b,
		"comment after":   a + b + "# boxd-egress-ca BEGIN\n# boxd-egress-ca END\n",
	}
	for name, bundle := range bundles {
		t.Run(name, func(t *testing.T) {
			got, err := Anchors(bundle)
			if err != nil {
				t.Fatalf("Anchors: %v", err)
			}
			if !maps.Equal(got, want) {
				t.Fatalf("anchors = %d entries, want the %d of the bundle without comments", len(got), len(want))
			}
		})
	}
}

func TestAnchorsRefusesANonCertificateBlock(t *testing.T) {
	bundle := testCAPEM(t, "a") + string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}}))
	if _, err := Anchors(bundle); err == nil {
		t.Fatal("Anchors accepted a PRIVATE KEY block")
	}
}

func TestAnchorsRefusesTextWithNoCertificate(t *testing.T) {
	if _, err := Anchors("# only a comment\nnot a certificate\n"); err == nil {
		t.Fatal("Anchors accepted text holding no certificate")
	}
	got, err := Anchors(" \n\t")
	if err != nil || len(got) != 0 {
		t.Fatalf("Anchors(blank) = %d entries, %v; want none and no error", len(got), err)
	}
}

func TestAnchorsRefusesAMalformedBlock(t *testing.T) {
	a, b, c := testCAPEM(t, "a"), testCAPEM(t, "b"), testCAPEM(t, "c")
	truncated := b[:len(b)/2]
	headless := b[len(b)/2:]
	badKey := "-----BEGIN PRIVATE KEY-----\n!!not base64!!\n-----END PRIVATE KEY-----\n"
	bundles := map[string]string{
		"truncated last":   a + truncated,
		"truncated middle": a + truncated + "\n" + c,
		"truncated head":   a + headless,
		"headless middle":  a + headless + c,
		"mismatched end":   a + strings.Replace(b, "-----END CERTIFICATE-----", "-----END X509 CRL-----", 1) + c,
		"malformed key":    a + badKey,
	}
	for name, bundle := range bundles {
		t.Run(name, func(t *testing.T) {
			if got, err := Anchors(bundle); err == nil {
				t.Fatalf("Anchors accepted a malformed block, giving %d anchors", len(got))
			}
		})
	}
}
