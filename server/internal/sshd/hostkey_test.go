package sshd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/envelope/pkg/envelopetest"
	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func newTestKeyring(t *testing.T) *encryption.Keyring {
	t.Helper()
	key, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := encryption.New(context.Background(), config.EncryptionSettings{
		Provider: config.EncryptionLocal,
		Local:    config.LocalEncryptionSettings{Key: key},
	}, &envelopetest.MemoryStore{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(keyring.Close)
	return keyring
}

func loadHostKey(t *testing.T, states HostKeyStore, keyring *encryption.Keyring, dir string) ssh.Signer {
	t.Helper()
	signer, err := LoadOrCreateHostKey(context.Background(), states, keyring, dir)
	if err != nil {
		t.Fatalf("LoadOrCreateHostKey: %v", err)
	}
	return signer
}

func storedHostKey(t *testing.T, states HostKeyStore) hostKeyState {
	t.Helper()
	state, err := states.GetServerState(context.Background(), HostKeyStateKey)
	if err != nil {
		t.Fatalf("read the host key row: %v", err)
	}
	var stored hostKeyState
	if err := json.Unmarshal(state.Value, &stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

func writeLegacyHostKey(t *testing.T, dir string) ssh.Signer {
	t.Helper()
	pemBytes, err := generateHostKeyPEM()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, legacyHostKeyFileName), pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := parseHostKey(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func sameKey(a, b ssh.Signer) bool {
	return string(a.PublicKey().Marshal()) == string(b.PublicKey().Marshal())
}

func assertNoLegacyFile(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, legacyHostKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("the host key file is still there (stat: %v)", err)
	}
}

// A fresh server makes its key once, in the database, and writes no file.
func TestLoadOrCreateHostKeyGeneratesOnce(t *testing.T) {
	states, dir := newRouteTestStore(t), t.TempDir()

	first := loadHostKey(t, states, nil, dir)
	second := loadHostKey(t, states, nil, dir)
	if !sameKey(first, second) {
		t.Fatal("expected the same key across loads")
	}
	assertNoLegacyFile(t, dir)
	if got, want := storedHostKey(t, states).PublicKey, authorizedKey(first.PublicKey()); got != want {
		t.Fatalf("stored public key = %q, want %q", got, want)
	}
}

// With a provider configured the private half is sealed, and opens again.
func TestLoadOrCreateHostKeySealsWithAProvider(t *testing.T) {
	states, dir, keyring := newRouteTestStore(t), t.TempDir(), newTestKeyring(t)

	first := loadHostKey(t, states, keyring, dir)
	stored := storedHostKey(t, states)
	if !encryption.Sealed(stored.SealedPrivateKey) {
		t.Fatalf("the host key is stored unsealed: %q", stored.SealedPrivateKey[:12])
	}
	if !sameKey(first, loadHostKey(t, states, keyring, dir)) {
		t.Fatal("the sealed key opened as another key")
	}
}

// A key stored unsealed is sealed once a provider is configured, keeping the
// key; a sealed key with no provider fails, naming encryption.provider.
func TestLoadOrCreateHostKeyResealsUnderAProvider(t *testing.T) {
	states, dir, keyring := newRouteTestStore(t), t.TempDir(), newTestKeyring(t)

	before := loadHostKey(t, states, nil, dir)
	if encryption.Sealed(storedHostKey(t, states).SealedPrivateKey) {
		t.Fatal("stored sealed with no provider")
	}
	after := loadHostKey(t, states, keyring, dir)
	if !sameKey(before, after) {
		t.Fatal("re-sealing changed the key")
	}
	if !encryption.Sealed(storedHostKey(t, states).SealedPrivateKey) {
		t.Fatal("the host key was not re-sealed")
	}

	_, err := LoadOrCreateHostKey(context.Background(), states, nil, dir)
	if err == nil || !strings.Contains(err.Error(), "encryption.provider") {
		t.Fatalf("load of a sealed key with no provider = %v, want an error naming encryption.provider", err)
	}
}

// An upgrade imports the key file an earlier release wrote, so the key clients
// pin does not change, and deletes the file.
func TestLoadOrCreateHostKeyImportsTheKeyFile(t *testing.T) {
	states, dir, keyring := newRouteTestStore(t), t.TempDir(), newTestKeyring(t)
	legacy := writeLegacyHostKey(t, dir)

	if !sameKey(legacy, loadHostKey(t, states, keyring, dir)) {
		t.Fatal("the imported key is not the file's")
	}
	assertNoLegacyFile(t, dir)
	if !encryption.Sealed(storedHostKey(t, states).SealedPrivateKey) {
		t.Fatal("the imported key is stored unsealed")
	}
	if !sameKey(legacy, loadHostKey(t, states, keyring, dir)) {
		t.Fatal("the next start changed the key")
	}
}

// A start interrupted between the row's create and the file's deletion leaves
// the same key in both: the next start deletes the file.
func TestLoadOrCreateHostKeyFinishesAnInterruptedImport(t *testing.T) {
	states, dir := newRouteTestStore(t), t.TempDir()
	legacy := writeLegacyHostKey(t, dir)
	pemBytes, err := os.ReadFile(filepath.Join(dir, legacyHostKeyFileName))
	if err != nil {
		t.Fatal(err)
	}
	loadHostKey(t, states, nil, dir)
	if err := os.WriteFile(filepath.Join(dir, legacyHostKeyFileName), pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	if !sameKey(legacy, loadHostKey(t, states, nil, dir)) {
		t.Fatal("the key changed")
	}
	assertNoLegacyFile(t, dir)
}

// A file holding another key than the database's refuses to start, naming
// both fingerprints, and deletes nothing.
func TestLoadOrCreateHostKeyRefusesAFileWithAnotherKey(t *testing.T) {
	states, dir := newRouteTestStore(t), t.TempDir()
	stored := loadHostKey(t, states, nil, dir)
	other := writeLegacyHostKey(t, dir)

	_, err := LoadOrCreateHostKey(context.Background(), states, nil, dir)
	if err == nil {
		t.Fatal("a file with another key was accepted")
	}
	for _, want := range []string{ssh.FingerprintSHA256(stored.PublicKey()), ssh.FingerprintSHA256(other.PublicKey()), legacyHostKeyFileName} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, legacyHostKeyFileName)); err != nil {
		t.Fatalf("the file was touched: %v", err)
	}
}

func TestLoadOrCreateHostKeyRefusesAnUnparseableFile(t *testing.T) {
	states, dir := newRouteTestStore(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, legacyHostKeyFileName), []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateHostKey(context.Background(), states, nil, dir); err == nil {
		t.Fatal("an unparseable key file was accepted")
	}
	if _, err := states.GetServerState(context.Background(), HostKeyStateKey); err == nil {
		t.Fatal("a row was created from an unparseable key file")
	}
}

// racingStates loses the create to another process: just before its own
// create, another writer stores a row.
type racingStates struct {
	HostKeyStore
	winner func()
}

func (r *racingStates) CreateServerState(ctx context.Context, state *model.ServerState) error {
	r.winner()
	if err := r.HostKeyStore.CreateServerState(ctx, state); err != nil {
		return err
	}
	return errors.New("expected the create to conflict")
}

// The loser of a race to create the row uses the winner's key.
func TestLoadOrCreateHostKeyRaceUsesTheWinnersKey(t *testing.T) {
	states, dir := newRouteTestStore(t), t.TempDir()
	var winner ssh.Signer
	racing := &racingStates{HostKeyStore: states, winner: func() {
		winner = loadHostKey(t, states, nil, t.TempDir())
	}}

	if got := loadHostKey(t, racing, nil, dir); !sameKey(got, winner) {
		t.Fatal("the loser kept its own key")
	}
}

func TestLoadOrCreateHostKeyRequiresDataDir(t *testing.T) {
	if _, err := LoadOrCreateHostKey(context.Background(), newRouteTestStore(t), nil, ""); err == nil {
		t.Fatalf("expected an error for an empty data directory")
	}
}

// A key file that cannot be removed once its key is in the database (a
// read-only data directory or bind mount) is logged, and the server starts
// with the database's key; the next start checks it against the row again.
func TestLoadOrCreateHostKeyStartsWhenTheImportedFileCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only directory attribute does not stop a delete on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	states, dir := newRouteTestStore(t), t.TempDir()
	legacy := writeLegacyHostKey(t, dir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	for start := range 2 {
		signer, err := LoadOrCreateHostKey(context.Background(), states, nil, dir)
		if err != nil {
			t.Fatalf("start %d: LoadOrCreateHostKey: %v", start, err)
		}
		if !sameKey(legacy, signer) {
			t.Fatalf("start %d: the key is not the file's", start)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, legacyHostKeyFileName)); err != nil {
		t.Fatalf("the file is gone: %v", err)
	}
}
