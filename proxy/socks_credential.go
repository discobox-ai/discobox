package proxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// socksCredentialKeyName is the file, in a bundle's directory, of the key a
// client's SOCKS credential is derived under.
const socksCredentialKeyName = "socks-credential.key" //nolint:gosec // G101: a file name, not a credential.

// socksCredentialLabel separates this use of the key from any other.
const socksCredentialLabel = "discobox socks credential\x00" //nolint:gosec // G101: a domain-separation label, not a credential.

// SOCKSCredential is clientID's SOCKS credential: what its SSH client
// presents (RFC 1929) on a SOCKS connect before the proxy spends an SSH key
// it holds for the client on that connect (ADR 26-12-12-398 §5). It is
// derived from clientID under the bundle's key, so the proxy checks it with
// nothing kept per client, and it is taken only from a connection whose
// mTLS names clientID.
func SOCKSCredential(bundle *CertificateBundle, clientID string) (string, error) {
	if bundle == nil || len(bundle.SOCKSCredentialKey) == 0 {
		return "", errors.New("a SOCKS credential key is required")
	}
	if clientID == "" {
		return "", errors.New("client id is required")
	}
	return socksCredential(bundle.SOCKSCredentialKey, clientID), nil
}

func socksCredential(key []byte, clientID string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(socksCredentialLabel + clientID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validSOCKSCredential reports whether credential is clientID's, in constant
// time.
func validSOCKSCredential(key []byte, clientID, credential string) bool {
	if len(key) == 0 || clientID == "" {
		return false
	}
	return hmac.Equal([]byte(credential), []byte(socksCredential(key, clientID)))
}

// ensureSOCKSCredentialKey creates or loads the key every client's SOCKS
// credential is derived under. Like the SSH CA it is never reissued: a new
// one would refuse every running sandbox's credential until its runtime
// config caught up.
func ensureSOCKSCredentialKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, socksCredentialKeyName)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate SOCKS credential key: %w", err)
		}
		if err := createKeyFileOnce(path, key); err != nil {
			return nil, fmt.Errorf("write SOCKS credential key: %w", err)
		}
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read SOCKS credential key: %w", err)
	}
	if len(data) < 32 {
		return nil, fmt.Errorf("SOCKS credential key %s is %d bytes, want 32", path, len(data))
	}
	return data, nil
}
