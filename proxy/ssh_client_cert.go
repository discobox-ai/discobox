package proxy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"golang.org/x/crypto/ssh"
)

// SSHClientMaterial is a client's SSH user certificate and its key: what the
// client proves it holds when the proxy terminates its SSH, before any key
// bound to it is spent (ADR 26-12-12-398 §5).
type SSHClientMaterial struct {
	// Key is the OpenSSH private key, PEM.
	Key string
	// Certificate is the user certificate the bundle's SSH CA signed for the
	// key, one authorized_keys line: principal the client ID.
	Certificate string
	ExpiresAt   time.Time
}

// EnsureSSHClientCertificate returns clientID's SSH user certificate and key,
// issuing them when there are none, they no longer match the bundle's SSH CA
// or each other, or the certificate expires within renewBefore. Its one
// principal is clientID, which the proxy holds to the client's mTLS identity.
func EnsureSSHClientCertificate(bundle *CertificateBundle, clientID string, validity, renewBefore time.Duration) (SSHClientMaterial, error) {
	if bundle == nil || bundle.SSHCA == nil {
		return SSHClientMaterial{}, fmt.Errorf("an SSH CA is required")
	}
	if clientID == "" {
		return SSHClientMaterial{}, fmt.Errorf("client id is required")
	}
	clientDir := filepath.Join(bundle.Dir, "clients", filepath.Clean(clientID))
	if err := os.MkdirAll(clientDir, 0o700); err != nil {
		return SSHClientMaterial{}, fmt.Errorf("create client cert dir: %w", err)
	}
	keyPath := filepath.Join(clientDir, "ssh_client")
	certPath := keyPath + "-cert.pub"
	if material, ok := loadSSHClientCertificate(bundle.SSHCA.PublicKey(), clientID, keyPath, certPath, renewBefore); ok {
		return material, nil
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return SSHClientMaterial{}, fmt.Errorf("generate SSH client key: %w", err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return SSHClientMaterial{}, err
	}
	serial := make([]byte, 8)
	if _, err := rand.Read(serial); err != nil {
		return SSHClientMaterial{}, err
	}
	now := time.Now()
	cert := &ssh.Certificate{
		Key:             signer.PublicKey(),
		Serial:          binary.BigEndian.Uint64(serial),
		CertType:        ssh.UserCert,
		KeyId:           clientID,
		ValidPrincipals: []string{clientID},
		ValidAfter:      uint64(now.Add(-sshCertificateSkew).Unix()),
		ValidBefore:     uint64(now.Add(validity).Unix()),
	}
	if err := cert.SignCert(rand.Reader, bundle.SSHCA); err != nil {
		return SSHClientMaterial{}, fmt.Errorf("sign SSH client certificate: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(key, clientID)
	if err != nil {
		return SSHClientMaterial{}, fmt.Errorf("encode SSH client key: %w", err)
	}
	material := SSHClientMaterial{
		Key:         string(pem.EncodeToMemory(block)),
		Certificate: string(ssh.MarshalAuthorizedKey(cert)),
		ExpiresAt:   time.Unix(int64(cert.ValidBefore), 0).UTC(),
	}
	// The key first: a certificate on disk always names a key there, and a
	// pair torn by a concurrent issue fails the check above and is issued
	// again. What is returned is this call's own pair, never re-read.
	if err := fsdurable.WriteFile(keyPath, []byte(material.Key), 0o600); err != nil {
		return SSHClientMaterial{}, fmt.Errorf("write SSH client key: %w", err)
	}
	if err := fsdurable.WriteFile(certPath, []byte(material.Certificate), 0o644); err != nil {
		return SSHClientMaterial{}, fmt.Errorf("write SSH client certificate: %w", err)
	}
	return material, nil
}

// loadSSHClientCertificate reads the pair at keyPath and certPath, and
// reports it usable when the certificate is a user certificate for clientID
// alone, signed by ca, for the key beside it, and valid past renewBefore.
func loadSSHClientCertificate(ca ssh.PublicKey, clientID, keyPath, certPath string, renewBefore time.Duration) (SSHClientMaterial, bool) {
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		return SSHClientMaterial{}, false
	}
	certData, err := os.ReadFile(certPath)
	if err != nil {
		return SSHClientMaterial{}, false
	}
	signer, err := ssh.ParsePrivateKey(keyData)
	if err != nil {
		return SSHClientMaterial{}, false
	}
	public, _, _, _, err := ssh.ParseAuthorizedKey(certData)
	if err != nil {
		return SSHClientMaterial{}, false
	}
	cert, ok := public.(*ssh.Certificate)
	if !ok || cert.CertType != ssh.UserCert || len(cert.ValidPrincipals) != 1 || cert.ValidPrincipals[0] != clientID ||
		!bytes.Equal(cert.SignatureKey.Marshal(), ca.Marshal()) || !bytes.Equal(cert.Key.Marshal(), signer.PublicKey().Marshal()) {
		return SSHClientMaterial{}, false
	}
	expires := time.Unix(int64(cert.ValidBefore), 0)
	if !time.Now().Add(renewBefore).Before(expires) {
		return SSHClientMaterial{}, false
	}
	return SSHClientMaterial{Key: string(keyData), Certificate: string(certData), ExpiresAt: expires.UTC()}, true
}
