package irohd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/envelope/pkg/envelopetest"

	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// The key is the server's address, so a restart must answer on the same one.
func TestLoadOrCreateEndpointKeyIsStableAcrossCalls(t *testing.T) {
	states, dir := newMemoryStore(), t.TempDir()
	first := loadKey(t, states, nil, dir)
	second := loadKey(t, states, nil, dir)
	if !first.Equal(second) {
		t.Fatal("second call returned a different key; the server's address would change on restart")
	}
	id, err := EndpointID(first)
	if err != nil {
		t.Fatal(err)
	}
	if id.IsZero() {
		t.Fatal("endpoint ID is zero")
	}
	if got := storedState(t, states).PeerID; got != id.String() {
		t.Fatalf("stored peer ID = %q, want %s", got, id)
	}
	if _, err := os.Stat(filepath.Join(dir, endpointKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("the key was written to the data directory: %v", err)
	}
}

// With a provider the private half is sealed in the server scope, and opens
// as the same key on the next start.
func TestLoadOrCreateEndpointKeySealsWithAProvider(t *testing.T) {
	states, dir, keyring := newMemoryStore(), t.TempDir(), newKeyring(t)
	first := loadKey(t, states, keyring, dir)
	if !encryption.Sealed(storedState(t, states).EncryptedPrivateKey) {
		t.Fatal("the private half is stored unsealed with a provider configured")
	}
	if !first.Equal(loadKey(t, states, keyring, dir)) {
		t.Fatal("the sealed key opened as another key")
	}
	if _, err := LoadOrCreateEndpointKey(t.Context(), states, nil, dir); err == nil || !strings.Contains(err.Error(), "encryption.provider") {
		t.Fatalf("a sealed key with no provider: error = %v, want one naming encryption.provider", err)
	}
}

// A key stored unsealed, before a provider was configured, is sealed at the
// first start with one, and is still the same key.
func TestLoadOrCreateEndpointKeyResealsAnUnsealedKey(t *testing.T) {
	states, dir := newMemoryStore(), t.TempDir()
	before := loadKey(t, states, nil, dir)
	if encryption.Sealed(storedState(t, states).EncryptedPrivateKey) {
		t.Fatal("sealed with no provider")
	}
	keyring := newKeyring(t)
	if !before.Equal(loadKey(t, states, keyring, dir)) {
		t.Fatal("the re-sealed key is another key")
	}
	if !encryption.Sealed(storedState(t, states).EncryptedPrivateKey) {
		t.Fatal("the key was not sealed again once a provider was configured")
	}
}

// An earlier release's key file is the server's identity: imported with the
// same peer ID, and removed.
func TestLoadOrCreateEndpointKeyImportsTheKeyFile(t *testing.T) {
	states, dir := newMemoryStore(), t.TempDir()
	fileKey := writeKeyFile(t, dir)
	if !fileKey.Equal(loadKey(t, states, newKeyring(t), dir)) {
		t.Fatal("the imported key is not the file's")
	}
	if _, err := os.Stat(filepath.Join(dir, endpointKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("the key file was not removed after import: %v", err)
	}
}

// A start interrupted between the row's create and the file's removal
// finishes the import.
func TestLoadOrCreateEndpointKeyRemovesAFileHoldingTheStoredKey(t *testing.T) {
	states, dir := newMemoryStore(), t.TempDir()
	fileKey := writeKeyFile(t, dir)
	if _, err := createEndpointKey(t.Context(), states, nil, fileKey); err != nil {
		t.Fatal(err)
	}
	if !fileKey.Equal(loadKey(t, states, nil, dir)) {
		t.Fatal("the stored key changed")
	}
	if _, err := os.Stat(filepath.Join(dir, endpointKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("the key file was not removed: %v", err)
	}
}

// A key file that cannot be removed after import (a read-only mount) does not
// stop the server: the row is the identity, and the file stays.
func TestLoadOrCreateEndpointKeyStartsWhenTheImportedFileCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this user cannot remove a file from")
	}
	states, dir := newMemoryStore(), t.TempDir()
	fileKey := writeKeyFile(t, dir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	for range 2 {
		if !fileKey.Equal(loadKey(t, states, nil, dir)) {
			t.Fatal("the imported key is not the file's")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, endpointKeyFileName)); err != nil {
		t.Fatalf("the key file should still be there: %v", err)
	}
}

// Two identities and no way to know which is this server's: it refuses to
// start, naming both, and leaves the file alone.
func TestLoadOrCreateEndpointKeyRefusesAFileHoldingAnotherKey(t *testing.T) {
	states, dir := newMemoryStore(), t.TempDir()
	stored := loadKey(t, states, nil, dir)
	fileKey := writeKeyFile(t, dir)
	_, err := LoadOrCreateEndpointKey(t.Context(), states, nil, dir)
	if err == nil {
		t.Fatal("started with another key in the data directory")
	}
	for _, key := range []ed25519.PrivateKey{stored, fileKey} {
		id, _ := EndpointID(key)
		if !strings.Contains(err.Error(), id.String()) {
			t.Fatalf("error %q does not name peer %s", err, id)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, endpointKeyFileName)); err != nil {
		t.Fatalf("the key file was removed: %v", err)
	}
}

// A process that loses the create to another uses the key that won.
func TestLoadOrCreateEndpointKeyFirstWriterWins(t *testing.T) {
	states := newMemoryStore()
	_, winner, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	states.beforeCreate = func() {
		states.beforeCreate = nil
		if _, err := createEndpointKey(t.Context(), states, nil, winner); err != nil {
			t.Fatal(err)
		}
	}
	if !winner.Equal(loadKey(t, states, nil, t.TempDir())) {
		t.Fatal("the key that lost the create became the identity")
	}
}

func TestLoadOrCreateEndpointKeyRequiresDataDir(t *testing.T) {
	if _, err := LoadOrCreateEndpointKey(t.Context(), newMemoryStore(), nil, ""); err == nil {
		t.Fatal("LoadOrCreateEndpointKey with no data directory succeeded, want error")
	}
}

func TestLoadOrCreateEndpointKeyRejectsCorruptFile(t *testing.T) {
	states, dir := newMemoryStore(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, endpointKeyFileName), []byte("not a key"), 0o600); err != nil {
		t.Fatalf("write endpoint key: %v", err)
	}
	if _, err := LoadOrCreateEndpointKey(t.Context(), states, nil, dir); err == nil {
		t.Fatal("LoadOrCreateEndpointKey() succeeded on a corrupt key, want error")
	}
	if _, err := states.GetServerState(t.Context(), EndpointKeyStateKey); err == nil {
		t.Fatal("a key was stored in place of the corrupt file's")
	}
}

func loadKey(t *testing.T, states KeyStore, keyring *encryption.Keyring, dir string) ed25519.PrivateKey {
	t.Helper()
	key, err := LoadOrCreateEndpointKey(t.Context(), states, keyring, dir)
	if err != nil {
		t.Fatalf("LoadOrCreateEndpointKey() error = %v", err)
	}
	return key
}

func storedState(t *testing.T, states KeyStore) endpointKeyState {
	t.Helper()
	row, err := states.GetServerState(t.Context(), EndpointKeyStateKey)
	if err != nil {
		t.Fatal(err)
	}
	var state endpointKeyState
	if err := json.Unmarshal(row.Value, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// writeKeyFile writes a key where a release before ADR 26-11-24-664 kept it.
func writeKeyFile(t *testing.T, dir string) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, endpointKeyFileName), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return key
}

func newKeyring(t *testing.T) *encryption.Keyring {
	t.Helper()
	key, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := encryption.New(t.Context(), config.EncryptionSettings{
		Provider: config.EncryptionLocal,
		Local:    config.LocalEncryptionSettings{Key: key},
	}, &envelopetest.MemoryStore{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(keyring.Close)
	return keyring
}

type memoryStore struct {
	state        map[string]model.RawJSON
	beforeCreate func()
}

func newMemoryStore() *memoryStore { return &memoryStore{state: map[string]model.RawJSON{}} }

func (s *memoryStore) GetServerState(_ context.Context, key string) (*model.ServerState, error) {
	value, ok := s.state[key]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &model.ServerState{Key: key, Value: append(model.RawJSON(nil), value...)}, nil
}

// CreateServerState fails on a key that exists, as the primary key does.
func (s *memoryStore) CreateServerState(_ context.Context, state *model.ServerState) error {
	if s.beforeCreate != nil {
		s.beforeCreate()
	}
	if _, ok := s.state[state.Key]; ok {
		return os.ErrExist
	}
	s.state[state.Key] = append(model.RawJSON(nil), state.Value...)
	return nil
}

func (s *memoryStore) UpdateServerState(_ context.Context, state *model.ServerState) error {
	if _, ok := s.state[state.Key]; !ok {
		return store.ErrNotFound
	}
	s.state[state.Key] = append(model.RawJSON(nil), state.Value...)
	return nil
}
