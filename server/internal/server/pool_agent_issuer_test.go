package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// The app reads the pool-agent issuer key on a handle that sees every commit.
// Whether the key exists decides whether a server makes one, and a server
// whose reads go to a replica that has not caught up would otherwise skip the
// key another server made: leave it unsealed at startup, as here, or fail the
// create it lost rather than use the winner's key (#1977).
func TestNewAppReadsThePoolAgentIssuerKeyWhereItSeesEveryCommit(t *testing.T) {
	ctx := context.Background()
	primary := newAppTestDB(ctx, t)
	// The replica is a separate, empty database: one lagging every write. A
	// Postgres deployment with a read DSN reads current state on the primary.
	replica := newAppTestDB(ctx, t)

	states := store.New(primary.Write, primary.Read)
	want, err := poolagentauth.NewManager(states, nil).IssuerKey(ctx)
	if err != nil {
		t.Fatalf("make the issuer key unsealed: %v", err)
	}
	key, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := encryption.New(ctx, config.EncryptionSettings{
		Provider: config.EncryptionLocal,
		Local:    config.LocalEncryptionSettings{Key: key},
	}, store.NewEncryptionKeys(primary.Write, primary.CurrentRead()))
	if err != nil {
		t.Fatal(err)
	}

	opts := DefaultAppOptions()
	opts.AssetDir = t.TempDir()
	opts.DataDir = t.TempDir()
	opts.Keyring = keyring
	_, _, _, stop, err := NewApp(ctx, primary.Write, replica.Read, primary.Write, opts)
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(stopCtx); err != nil {
			t.Errorf("stop services: %v", err)
		}
	})

	state, err := states.GetServerState(ctx, poolagentauth.StateKey)
	if err != nil {
		t.Fatal(err)
	}
	var issuer struct {
		EncryptedPrivateKey []byte `json:"encryptedPrivateKey"`
	}
	if err := json.Unmarshal(state.Value, &issuer); err != nil {
		t.Fatal(err)
	}
	if !encryption.Sealed(issuer.EncryptedPrivateKey) {
		t.Fatal("startup left the primary's issuer key unsealed: it read the key on the replica")
	}
	got, err := poolagentauth.NewManager(states, keyring).IssuerKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) {
		t.Fatal("the sealed issuer key is another key")
	}
}
