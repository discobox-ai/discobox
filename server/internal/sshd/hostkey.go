package sshd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// HostKeyStateKey is the server_state row the SSH host key is kept in, its
// private half sealed in the server scope (ADR 26-12-01-961 §1). It is written
// once and never regenerated implicitly: a changed key is a host-key mismatch
// for every tool on an ssh_config the CLI has not written again since.
const HostKeyStateKey = "ssh_host_key"

// legacyHostKeyFileName is where a release before ADR 26-12-01-961 kept the
// key, in the server's data directory. It is read only to import it (§4).
const legacyHostKeyFileName = "ssh_host_ed25519_key"

// HostKeyStore is the part of the store the host key is kept in.
type HostKeyStore interface {
	GetServerState(ctx context.Context, key string) (*model.ServerState, error)
	CreateServerState(ctx context.Context, state *model.ServerState) error
	UpdateServerState(ctx context.Context, state *model.ServerState) error
}

// hostKeyState is the row's value. SealedPrivateKey is the key as PKCS#8 PEM,
// sealed by encryption.SSHHostKey, or unsealed on a server with no provider.
// PublicKey is what GET /api/ssh serves, unsealed.
type hostKeyState struct {
	PublicKey        string `json:"publicKey"`
	SealedPrivateKey []byte `json:"sealedPrivateKey"`
}

// LoadOrCreateHostKey returns the server's SSH host key from its server_state
// row, creating the row once if there is none: from
// <dataDir>/ssh_host_ed25519_key when an earlier release left one, which is
// then deleted (or, if it cannot be, logged and left), and otherwise from a
// new key. A key stored unsealed is sealed
// again once keyring is set. keyring nil stores it unsealed.
func LoadOrCreateHostKey(ctx context.Context, states HostKeyStore, keyring *encryption.Keyring, dataDir string) (ssh.Signer, error) {
	if dataDir == "" {
		return nil, errors.New("data directory is required for the SSH host key")
	}
	legacyPath := filepath.Join(dataDir, legacyHostKeyFileName)
	legacyPEM, legacy, err := readLegacyHostKey(legacyPath)
	if err != nil {
		return nil, err
	}

	state, err := states.GetServerState(ctx, HostKeyStateKey)
	if errors.Is(err, store.ErrNotFound) {
		state, err = createHostKeyState(ctx, states, keyring, legacyPEM)
	}
	if err != nil {
		return nil, fmt.Errorf("read the SSH host key: %w", err)
	}

	signer, err := openHostKeyState(ctx, states, keyring, state)
	if err != nil {
		return nil, err
	}

	if legacy != nil {
		// The row is committed by now, so a crash before the file is gone
		// leaves the same key in both places, and the next start lands here
		// again and finishes. A file holding another key means this data
		// directory and this database are not one server's: refuse, and
		// delete nothing, rather than pick one.
		if got, want := ssh.FingerprintSHA256(legacy.PublicKey()), ssh.FingerprintSHA256(signer.PublicKey()); got != want {
			return nil, fmt.Errorf("%s holds SSH host key %s, but the database holds %s: the data directory and the database are not the same server's; remove the file to keep the database's key", legacyPath, got, want)
		}
		// One that cannot be removed (a key file bind-mounted read-only) does
		// not stop the server: the row is the key, and the file is checked
		// against it again on every start. It is logged, because it is an
		// unsealed copy of the key an operator should delete (ADR 26-12-01-961
		// §4).
		if err := os.Remove(legacyPath); err != nil && !os.IsNotExist(err) {
			slog.Error("could not remove the SSH host key file after importing it into the database; it is an unsealed copy of this server's host key, so delete it",
				"path", legacyPath, "error", err)
		}
	}
	return signer, nil
}

// readLegacyHostKey reads the key file an earlier release kept, or nothing if
// there is none. A file that is there and not an ed25519 key fails startup, as
// it always has.
func readLegacyHostKey(path string) ([]byte, ssh.Signer, error) {
	pemBytes, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read SSH host key file: %w", err)
	}
	signer, err := parseHostKey(pemBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return pemBytes, signer, nil
}

// createHostKeyState stores the key legacyPEM holds, or a new one if it is
// nil. The first writer wins: if another process created the row first, its
// row is what is returned.
func createHostKeyState(ctx context.Context, states HostKeyStore, keyring *encryption.Keyring, legacyPEM []byte) (*model.ServerState, error) {
	pemBytes := legacyPEM
	if pemBytes == nil {
		var err error
		if pemBytes, err = generateHostKeyPEM(); err != nil {
			return nil, err
		}
	}
	signer, err := parseHostKey(pemBytes)
	if err != nil {
		return nil, err
	}
	sealed, err := keyring.Seal(ctx, encryption.SSHHostKey(HostKeyStateKey), pemBytes)
	if err != nil {
		return nil, fmt.Errorf("seal the SSH host key: %w", err)
	}
	value, err := json.Marshal(hostKeyState{PublicKey: authorizedKey(signer.PublicKey()), SealedPrivateKey: sealed})
	if err != nil {
		return nil, err
	}
	state := &model.ServerState{Key: HostKeyStateKey, Value: value}
	if createErr := states.CreateServerState(ctx, state); createErr != nil {
		// Lost a race with another process starting on the same database:
		// use the winner's key, as poolagent's EnsureTrustKey does.
		winner, err := states.GetServerState(ctx, HostKeyStateKey)
		if err != nil {
			return nil, createErr
		}
		return winner, nil
	}
	return state, nil
}

// openHostKeyState opens the row's key, sealing it again in the current
// format first if it is stored unsealed and a provider is now configured
// (ADR 26-11-02-902 §4).
func openHostKeyState(ctx context.Context, states HostKeyStore, keyring *encryption.Keyring, state *model.ServerState) (ssh.Signer, error) {
	var hostKey hostKeyState
	if err := json.Unmarshal(state.Value, &hostKey); err != nil {
		return nil, fmt.Errorf("decode the SSH host key: %w", err)
	}
	if len(hostKey.SealedPrivateKey) == 0 {
		return nil, errors.New("the SSH host key in the database is incomplete")
	}
	field := encryption.SSHHostKey(HostKeyStateKey)
	if keyring != nil && !encryption.Sealed(hostKey.SealedPrivateKey) {
		sealed, err := keyring.SealForWrite(ctx, field, hostKey.SealedPrivateKey)
		if err != nil {
			return nil, fmt.Errorf("re-seal the SSH host key: %w", err)
		}
		hostKey.SealedPrivateKey = sealed
		value, err := json.Marshal(hostKey)
		if err != nil {
			return nil, err
		}
		if err := states.UpdateServerState(ctx, &model.ServerState{Key: state.Key, Value: value}); err != nil {
			return nil, fmt.Errorf("re-seal the SSH host key: %w", err)
		}
	}
	return openHostKey(ctx, keyring, hostKey)
}

// CheckHostKey opens the stored host key with keyring and checks it against
// its public half, writing nothing. found is false when there is none, which
// a server's start makes or imports; sealed says whether it is stored sealed.
// Moving the database to PostgreSQL runs it on the copy (ADR 26-12-09-704 §4).
func CheckHostKey(ctx context.Context, states HostKeyStore, keyring *encryption.Keyring) (found, sealed bool, err error) {
	state, err := states.GetServerState(ctx, HostKeyStateKey)
	if errors.Is(err, store.ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read the SSH host key: %w", err)
	}
	var hostKey hostKeyState
	if err := json.Unmarshal(state.Value, &hostKey); err != nil {
		return true, false, fmt.Errorf("decode the SSH host key: %w", err)
	}
	if _, err := openHostKey(ctx, keyring, hostKey); err != nil {
		return true, false, err
	}
	return true, encryption.Sealed(hostKey.SealedPrivateKey) || encryption.Legacy(hostKey.SealedPrivateKey), nil
}

// openHostKey opens hostKey's private half and checks it against its public
// half.
func openHostKey(ctx context.Context, keyring *encryption.Keyring, hostKey hostKeyState) (ssh.Signer, error) {
	if len(hostKey.SealedPrivateKey) == 0 {
		return nil, errors.New("the SSH host key in the database is incomplete")
	}
	pemBytes, err := keyring.Open(ctx, encryption.SSHHostKey(HostKeyStateKey), hostKey.SealedPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("open the SSH host key (is encryption.provider the one it was sealed with?): %w", err)
	}
	signer, err := parseHostKey(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("the SSH host key in the database: %w", err)
	}
	if got := authorizedKey(signer.PublicKey()); got != hostKey.PublicKey {
		return nil, fmt.Errorf("the SSH host key in the database does not match its public half %q", hostKey.PublicKey)
	}
	return signer, nil
}

func parseHostKey(pemBytes []byte) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("parse SSH host key: %w", err)
	}
	if typ := signer.PublicKey().Type(); typ != ssh.KeyAlgoED25519 {
		return nil, fmt.Errorf("SSH host key is %s, not ed25519", typ)
	}
	return signer, nil
}

func generateHostKeyPEM() ([]byte, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate SSH host key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal SSH host key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// authorizedKey is key in authorized_keys form, as GET /api/ssh serves it.
func authorizedKey(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}
