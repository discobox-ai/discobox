package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// CheckSealed opens every sealed value of the store's sealed columns with the
// keyring they were sealed by, counts the values stored in the clear apart,
// and fails with a keyring that did not seal them.
func TestCheckSealedOpensEverySealedValue(t *testing.T) {
	ctx := context.Background()
	populate := func(s *store.Store) {
		t.Helper()
		createTestPool(t, s, "project-1", "pool-1")
		if err := s.CreateSecret(ctx, &model.Secret{ID: "sec-1", ProjectID: "project-1", Name: "one", Type: model.SecretTypeToken, EncryptedValue: []byte(`{"token":"t"}`)}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "one", SecretState: []byte("state")}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutSandboxInventory(ctx, "project-1", "pool-1", "sandbox-1", "sha256:one", []byte(`{"screens":{}}`), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}

	unsealed, _ := newTestStoreWithDB(t, false)
	populate(unsealed)
	got, err := unsealed.CheckSealed(ctx)
	if err != nil || got != (store.SealedCheck{Unsealed: 3}) {
		t.Fatalf("CheckSealed with no provider = %+v, %v; want the secret, the state and the inventory unsealed", got, err)
	}

	_, db := newTestStoreWithDB(t, false)
	key := newLocalKey(t)
	sealed := store.New(db.Write, db.Read, store.WithKeyring(localKeyring(t, db, key)))
	populate(sealed)
	got, err = sealed.CheckSealed(ctx)
	if err != nil || got != (store.SealedCheck{Sealed: 3}) {
		t.Fatalf("CheckSealed = %+v, %v; want the secret, the state and the inventory sealed", got, err)
	}
	other := store.New(db.Write, db.Read, store.WithKeyring(localKeyring(t, db, newLocalKey(t))))
	if _, err := other.CheckSealed(ctx); err == nil {
		t.Fatal("CheckSealed opened the values with a keyring that did not seal them")
	}
	if _, err := store.New(db.Write, db.Read).CheckSealed(ctx); err == nil {
		t.Fatal("CheckSealed opened sealed values with no provider")
	}
}
