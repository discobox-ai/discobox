// Package irohd owns the server's iroh identity and the endpoint IDs it will
// accept connections from (ADR 0052 §5, ADR 0095, enrolled iroh IDs).
//
// The identity is an ed25519 key kept sealed in the database (ADR
// 26-11-24-664): an address that must survive restarts, so it is created once
// and never regenerated. The admission side is internal/sshd's
// authorized_keys counterpart, and for the same reason: the authorization
// layer must work before any API access exists.
//
// Admission is two layers, like sshd's. LoadAuthorizedIDs reads the file an
// operator edits, which is what works when the API is what they are trying to
// reach; Admission adds the managed layer that /api/peers serves, and holds the
// wait that exists because the listener binds before the store exists.
package irohd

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

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// EndpointKeyStateKey is the server_state row the server's iroh identity is
// kept in. The public half of the key *is* the server's address, so it is
// created once and never regenerated implicitly: rotating it invalidates
// every client's configured endpoint, the property the SSH host key has.
const EndpointKeyStateKey = "iroh_endpoint_key"

// endpointKeyFileName is where a release before ADR 26-11-24-664 kept the
// key, in the data directory. The server imports it once and removes it.
const endpointKeyFileName = "iroh_endpoint_key"

// KeyStore is the part of the store the identity is kept in.
type KeyStore interface {
	GetServerState(ctx context.Context, key string) (*model.ServerState, error)
	CreateServerState(ctx context.Context, state *model.ServerState) error
	UpdateServerState(ctx context.Context, state *model.ServerState) error
}

// endpointKeyState is the row's value. The public half is the peer ID, kept
// unsealed beside the private half, which keyring seals in the server scope.
type endpointKeyState struct {
	PeerID              string `json:"peerId"`
	EncryptedPrivateKey []byte `json:"encryptedPrivateKey"`
}

// LoadOrCreateEndpointKey returns the server's iroh secret key from st,
// sealed with keyring (unsealed when keyring is nil), creating it once if
// absent. A key a release before this one left in <dataDir>/iroh_endpoint_key
// is imported, keeping the server's peer ID, and the file removed once the
// row holds it (ADR 26-11-24-664 §4); a file that cannot be removed is logged
// and left.
func LoadOrCreateEndpointKey(ctx context.Context, st KeyStore, keyring *encryption.Keyring, dataDir string) (ed25519.PrivateKey, error) {
	if dataDir == "" {
		return nil, errors.New("data directory is required for the iroh endpoint key")
	}
	path := filepath.Join(dataDir, endpointKeyFileName)
	fileKey, err := readEndpointKeyFile(path)
	if err != nil {
		return nil, err
	}

	key, err := loadEndpointKey(ctx, st, keyring)
	if errors.Is(err, store.ErrNotFound) {
		candidate := fileKey
		if candidate == nil {
			if _, candidate, err = ed25519.GenerateKey(rand.Reader); err != nil {
				return nil, fmt.Errorf("generate iroh endpoint key: %w", err)
			}
		}
		key, err = createEndpointKey(ctx, st, keyring, candidate)
	}
	if err != nil {
		return nil, err
	}

	if fileKey == nil {
		return key, nil
	}
	if !fileKey.Equal(key) {
		// Each is some server's identity; picking one silently could hand
		// this server's address to the wrong one.
		fileID, _ := EndpointID(fileKey)
		storedID, _ := EndpointID(key)
		return nil, fmt.Errorf("%s holds the iroh endpoint key of peer %s, but the database holds that of peer %s; remove the file whose identity this server should not have, and start again", path, fileID, storedID)
	}
	// The row is committed, so a crash before this leaves the same key in
	// both places and the next start removes the file. One that cannot be
	// removed (a read-only mount) does not stop the server: the row is the
	// identity, and the file is checked against it again on every start. It
	// is logged, because it is an unsealed copy of the key an operator should
	// delete.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Error("could not remove the iroh endpoint key file after importing it into the database; it is an unsealed copy of this server's identity, so delete it",
			"path", path, "error", err)
	}
	return key, nil
}

// loadEndpointKey reads the stored key, sealing it again in the current
// format when a provider is configured and it is not (ADR 26-11-02-902 §4).
func loadEndpointKey(ctx context.Context, st KeyStore, keyring *encryption.Keyring) (ed25519.PrivateKey, error) {
	row, err := st.GetServerState(ctx, EndpointKeyStateKey)
	if err != nil {
		return nil, err
	}
	var state endpointKeyState
	if err := json.Unmarshal(row.Value, &state); err != nil {
		return nil, fmt.Errorf("decode the iroh endpoint key: %w", err)
	}
	sealed := state.EncryptedPrivateKey
	key, err := openEndpointKey(ctx, keyring, state)
	if err != nil {
		return nil, err
	}
	field := encryption.IrohEndpointKey(EndpointKeyStateKey)
	if keyring != nil && !encryption.Sealed(sealed) {
		if state.EncryptedPrivateKey, err = keyring.SealForWrite(ctx, field, sealed); err != nil {
			return nil, fmt.Errorf("re-seal the iroh endpoint key: %w", err)
		}
		if row.Value, err = json.Marshal(state); err != nil {
			return nil, err
		}
		if err := st.UpdateServerState(ctx, row); err != nil {
			return nil, fmt.Errorf("store the re-sealed iroh endpoint key: %w", err)
		}
	}
	return key, nil
}

// CheckEndpointKey opens the stored iroh endpoint key with keyring and checks
// it is the peer it is stored as, writing nothing. found is false when there
// is none, which a server's start makes or imports; sealed says whether it is
// stored sealed. Moving the database to PostgreSQL runs it on the copy (ADR
// 26-12-09-704 §4).
func CheckEndpointKey(ctx context.Context, st KeyStore, keyring *encryption.Keyring) (found, sealed bool, err error) {
	row, err := st.GetServerState(ctx, EndpointKeyStateKey)
	if errors.Is(err, store.ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var state endpointKeyState
	if err := json.Unmarshal(row.Value, &state); err != nil {
		return true, false, fmt.Errorf("decode the iroh endpoint key: %w", err)
	}
	if _, err := openEndpointKey(ctx, keyring, state); err != nil {
		return true, false, err
	}
	return true, encryption.Sealed(state.EncryptedPrivateKey) || encryption.Legacy(state.EncryptedPrivateKey), nil
}

// openEndpointKey opens state's key and checks it is the peer it is stored
// as.
func openEndpointKey(ctx context.Context, keyring *encryption.Keyring, state endpointKeyState) (ed25519.PrivateKey, error) {
	sealed := state.EncryptedPrivateKey
	if keyring == nil && (encryption.Sealed(sealed) || encryption.Legacy(sealed)) {
		// Never a new key in its place: that would change the server's
		// identity without anybody asking.
		return nil, errors.New("the iroh endpoint key is sealed, and encryption.provider is not set")
	}
	field := encryption.IrohEndpointKey(EndpointKeyStateKey)
	seed, err := keyring.Open(ctx, field, sealed)
	if err != nil {
		return nil, fmt.Errorf("open the iroh endpoint key: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("the iroh endpoint key is %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	key := ed25519.NewKeyFromSeed(seed)
	id, err := EndpointID(key)
	if err != nil {
		return nil, err
	}
	if id.String() != state.PeerID {
		return nil, fmt.Errorf("the iroh endpoint key is that of peer %s, but is stored as peer %s", id, state.PeerID)
	}
	return key, nil
}

// createEndpointKey stores key as the server's identity, unless another
// process stored one first: then that one is the identity, which is what
// the first writer winning means.
func createEndpointKey(ctx context.Context, st KeyStore, keyring *encryption.Keyring, key ed25519.PrivateKey) (ed25519.PrivateKey, error) {
	id, err := EndpointID(key)
	if err != nil {
		return nil, err
	}
	sealed, err := keyring.Seal(ctx, encryption.IrohEndpointKey(EndpointKeyStateKey), key.Seed())
	if err != nil {
		return nil, fmt.Errorf("seal the iroh endpoint key: %w", err)
	}
	value, err := json.Marshal(endpointKeyState{PeerID: id.String(), EncryptedPrivateKey: sealed})
	if err != nil {
		return nil, err
	}
	createErr := st.CreateServerState(ctx, &model.ServerState{Key: EndpointKeyStateKey, Value: value})
	if createErr == nil {
		return key, nil
	}
	stored, err := loadEndpointKey(ctx, st, keyring)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("store the iroh endpoint key: %w", createErr)
	}
	return stored, err
}

// readEndpointKeyFile returns the key an earlier release kept in path, or
// nil when there is none. A file that is not a key fails, as it always has.
func readEndpointKeyFile(path string) (ed25519.PrivateKey, error) {
	pemBytes, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the iroh endpoint key file: %w", err)
	}
	key, err := parseEndpointKey(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return key, nil
}

// EndpointID is the address the given secret key answers on.
func EndpointID(key ed25519.PrivateKey) (endpoint.IrohID, error) {
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return endpoint.IrohID{}, errors.New("iroh endpoint key is not ed25519")
	}
	return endpoint.IrohIDFromPublicKey(pub)
}

func parseEndpointKey(pemBytes []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("iroh endpoint key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse iroh endpoint key: %w", err)
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("iroh endpoint key is %T, want ed25519", parsed)
	}
	return key, nil
}
