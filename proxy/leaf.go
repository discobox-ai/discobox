package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"time"
)

const (
	leafValidity = 24 * time.Hour
	// leafRenewBefore is how long a cached leaf must still be valid to be
	// served again.
	leafRenewBefore = time.Hour
	// leafCacheSize bounds the leaves kept. A sandbox chooses the hosts it
	// connects to, so the number of hosts asked for has no bound of its own.
	leafCacheSize = 2048
	// leafCacheMaxHost is the longest DNS name. A sandbox can ask for a
	// longer one, up to the size of a request head, so a leaf for one is
	// signed and not kept.
	leafCacheMaxHost = 253
)

// leafKey is one client's leaf for one host. A leaf is never served to another
// client: its NotBefore, and how fast the handshake is, would tell that client
// that another one had connected to the host.
type leafKey struct {
	client string
	host   string
}

// SignHost returns a short-lived MITM certificate for host, signed by the
// bundle's MITM CA, to serve to the client named client. It reuses the one it
// last signed for that pair until it nears expiry. A new MITM CA is a new
// bundle, which starts with no leaves. The certificate is shared between
// callers, which must not modify it.
func (b *CertificateBundle) SignHost(client, host string) (tls.Certificate, error) {
	key := leafKey{client: client, host: host}
	if cert, ok := b.leaves.Get(key); ok {
		now := time.Now()
		if !now.Before(cert.Leaf.NotBefore) && now.Add(leafRenewBefore).Before(cert.Leaf.NotAfter) {
			return cert, nil
		}
	}
	cert, err := b.signLeaf(host)
	if err != nil {
		return tls.Certificate{}, err
	}
	if len(host) <= leafCacheMaxHost {
		// host is a slice of the CONNECT's request line, which a sandbox can
		// pad to the size of a request head. Keeping the slice would keep the
		// whole line.
		key.host = strings.Clone(host)
		b.leaves.Add(key, cert)
	}
	return cert, nil
}

// signLeaf signs a new leaf for host. Its key is ECDSA P-256: the proxy signs
// one while a client waits, and an RSA key costs far more CPU to generate.
func (b *CertificateBundle) signLeaf(host string) (tls.Certificate, error) {
	caCert, err := parseLeaf(b.MITMCA)
	if err != nil {
		return tls.Certificate{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now().UTC()
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{"Discobox"}, CommonName: host},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(leafValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	// An IP SAN carries no zone: fe80::1%eth0 is fe80::1 to the client's
	// verifier, which compares addresses.
	//
	// A leaf for an address has no common name. GnuTLS, which Git uses on
	// Debian and Ubuntu, checks the common name of a leaf with no DNS SAN
	// against a CA's DNS name constraints. A ConstrainedMITMCA for an
	// address permits only the DNS name "invalid", so a common name holding
	// the address fails that check, and GnuTLS refuses the leaf.
	if addr, err := netip.ParseAddr(host); err == nil {
		tmpl.IPAddresses = []net.IP{addr.WithZone("").AsSlice()}
		tmpl.Subject.CommonName = ""
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, caCert, &key.PublicKey, b.MITMCA.PrivateKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}
